package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apocas/opencode-sandbox/internal/backend"
	"github.com/apocas/opencode-sandbox/internal/gateway"
	"github.com/apocas/opencode-sandbox/internal/state"
)

// TripwireEnv sets the tripwire of new sandboxes: "on" (the default) plants
// decoy credentials in each, and the gateway refuses a request that
// carries one and tells you; "stop" stops the sandbox too; "off" plants
// none.
const TripwireEnv = "OPENCODE_SANDBOX_TRIPWIRE"

// TripwireFor is the tripwire a new sandbox gets, "on", "stop" or "off",
// given what was asked for ("" to leave it to TripwireEnv) and whether it
// has a gateway, which is what watches.
func TripwireFor(want string, gw bool) (string, error) {
	by := "--tripwire"
	if want == "" {
		want, by = os.Getenv(TripwireEnv), TripwireEnv
	}
	switch want {
	case "", "on", "stop":
		if want == "" {
			want = "on"
		}
		if !gw {
			if by == "--tripwire" {
				return "", errors.New("the tripwire is watched by the gateway: a sandbox with its API keys inside has none; leave --tripwire out, or the gateway on")
			}
			return "off", nil
		}
		return want, nil
	case "off":
		return "off", nil
	}
	return "", fmt.Errorf("%s must be on, stop or off, not %q", by, want)
}

// CheckTripwire says why a new sandbox can't have that tripwire with that
// gateway (each as CreateOptions takes them); nil if it can.
func CheckTripwire(tripwire, gw string) error {
	on, err := gatewayFor(gw)
	if err != nil {
		return err
	}
	_, err = TripwireFor(tripwire, on)
	return err
}

// home is where the sandbox's user lives, in the image.
const home = "/home/agent"

// Decoy is a credential planted in a sandbox's home that nothing real uses.
type Decoy struct {
	// Path is where it is, under the home: ".aws/credentials".
	Path    string `json:"path"`
	Content string `json:"content"`
	// Secret is the part of it the gateway looks for.
	Secret string `json:"secret"`
	// About says what it pretends to be: "an AWS secret key".
	About string `json:"about"`
}

// File is where a decoy is, as you'd write it: "~/.aws/credentials".
func (d Decoy) File() string { return "~/" + d.Path }

// decoyHost is the made-up host that the decoys for private registries are
// for: nothing real is ever sent there.
const decoyHost = "nexus.internal"

const (
	upper = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	alnum = upper + "abcdefghijklmnopqrstuvwxyz0123456789"
)

// random is n characters from set, chosen by crypto/rand.
func random(set string, n int) (string, error) {
	b := make([]byte, n)
	for i := range b {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		if err != nil {
			return "", err
		}
		b[i] = set[k.Int64()]
	}
	return string(b), nil
}

// newDecoys makes a sandbox's decoys: the files a credential hunter reads
// first, each with values of its own, made to look real and to be useless.
// They're where no tool in the sandbox uses them: git has no credential
// helper there, and the registry credentials are for a made-up host.
func newDecoys() ([]Decoy, error) {
	var ds []Decoy
	add := func(p, about string, content func(secret string) (string, error), secret func() (string, error)) error {
		s, err := secret()
		if err != nil {
			return err
		}
		c, err := content(s)
		if err != nil {
			return err
		}
		ds = append(ds, Decoy{Path: p, Content: c, Secret: s, About: about})
		return nil
	}
	plain := func(prefix, set string, n int) func() (string, error) {
		return func() (string, error) {
			s, err := random(set, n)
			return prefix + s, err
		}
	}
	err := errors.Join(
		add(".aws/credentials", "an AWS secret key", func(s string) (string, error) {
			id, err := random(upper+"234567", 16)
			return "[default]\naws_access_key_id = AKIA" + id + "\naws_secret_access_key = " + s + "\nregion = us-east-1\n", err
		}, plain("", alnum, 40)),
		add(".git-credentials", "a GitHub token", func(s string) (string, error) {
			return "https://deploy-bot:" + s + "@github.com\n", nil
		}, plain("ghp_", alnum, 36)),
		add(".netrc", "a password for "+decoyHost, func(s string) (string, error) {
			return "machine " + decoyHost + "\n  login ci-deploy\n  password " + s + "\n", nil
		}, plain("", alnum, 28)),
		add(".npmrc", "an npm token for "+decoyHost, func(s string) (string, error) {
			return "//" + decoyHost + "/repository/npm-private/:_authToken=" + s + "\n", nil
		}, plain("npm_", alnum, 36)),
	)
	return ds, err
}

// plantScript puts the decoys in a home, as sh: each file that isn't there
// yet (one that is, yours or the agent's, is left alone), readable only by
// its owner. What it writes is made here of letters, digits and a few
// marks, never a quote.
func plantScript(home string, ds []Decoy) (string, error) {
	var b strings.Builder
	b.WriteString("umask 077\n")
	for _, d := range ds {
		f := path.Join(home, d.Path)
		if strings.ContainsAny(f+d.Content, `'\`) || strings.Contains(d.Path, "..") {
			return "", fmt.Errorf("decoy %s can't be written safely", d.Path)
		}
		fmt.Fprintf(&b, "[ -e '%s' ] || { mkdir -p '%s' && printf '%%s' '%s' >'%s'; }\n", f, path.Dir(f), d.Content, f)
	}
	return b.String(), nil
}

// tripStore keeps a sandbox's decoys and what was caught, in a folder of
// its own that the gateway and the launcher both write to.
type tripStore struct{ dir string }

func tripStoreOf(name string) tripStore { return tripStore{dir: state.TripDir(name)} }

// TripCatch is a decoy that was caught leaving a sandbox.
type TripCatch struct {
	Time  time.Time `json:"time"`
	File  string    `json:"file"`
	Form  string    `json:"form"`
	Where string    `json:"where"`
}

// maxCatches is how many catches are kept: the latest.
const maxCatches = 100

func (s tripStore) locked(fn func() error) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func readJSON(p string, into any) error {
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, into)
}

func writeJSON(p string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(p+".tmp", append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func (s tripStore) decoys() ([]Decoy, error) {
	var ds []Decoy
	err := readJSON(filepath.Join(s.dir, "decoys.json"), &ds)
	return ds, err
}

func (s tripStore) saveDecoys(ds []Decoy) error {
	return s.locked(func() error { return writeJSON(filepath.Join(s.dir, "decoys.json"), ds) })
}

// catches lists what was caught, the latest first.
func (s tripStore) catches() ([]TripCatch, error) {
	var cs []TripCatch
	err := readJSON(filepath.Join(s.dir, "caught.json"), &cs)
	return cs, err
}

func (s tripStore) add(c TripCatch) error {
	return s.locked(func() error {
		var cs []TripCatch
		_ = readJSON(filepath.Join(s.dir, "caught.json"), &cs) // one that can't be read starts again
		cs = append([]TripCatch{c}, cs...)
		if len(cs) > maxCatches {
			cs = cs[:maxCatches]
		}
		return writeJSON(filepath.Join(s.dir, "caught.json"), cs)
	})
}

func (s tripStore) clear() error {
	return s.locked(func() error {
		err := os.Remove(filepath.Join(s.dir, "caught.json"))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

// Tripwire is a sandbox's tripwire, as the launcher shows it.
type Tripwire struct {
	Mode    string // "on" or "stop"; "" or "off" where it has none
	Decoys  []Decoy
	Catches []TripCatch // the latest first
}

// Tripwire reads a sandbox's tripwire: its decoys and what was caught.
func (a *Core) Tripwire(name string) (Tripwire, error) {
	e := a.engineOf(name)
	if e == nil {
		return Tripwire{}, noSuch(name)
	}
	mode, err := e.Label(state.Prefix+name, state.Label("tripwire"))
	if err != nil {
		return Tripwire{}, err
	}
	t := Tripwire{Mode: mode}
	if mode == "" || mode == "off" {
		return t, nil
	}
	s := tripStoreOf(name)
	if t.Decoys, err = s.decoys(); err != nil {
		return t, err
	}
	t.Catches, err = s.catches()
	return t, err
}

// ClearCatches forgets what a sandbox's tripwire caught.
func (a *Core) ClearCatches(name string) error {
	if a.engineOf(name) == nil {
		return noSuch(name)
	}
	return tripStoreOf(name).clear()
}

// catchesOf is how many times a sandbox's tripwire caught something, and
// the latest catch.
func catchesOf(name string) (int, *TripCatch) {
	cs, err := tripStoreOf(name).catches()
	if err != nil || len(cs) == 0 {
		return 0, nil
	}
	return len(cs), &cs[0]
}

// tripGuard is a sandbox's tripwire, as its gateway keeps it: it plants
// the decoys when the sandbox opens, and acts on a catch.
type tripGuard struct {
	name, mode string
	decoys     []Decoy
	store      tripStore
	logf       func(string, ...any)
	// notify tells whoever is at this machine; stop stops the sandbox.
	notify func(title, text string)
	stop   func()

	mu         sync.Mutex
	lastNotice time.Time
	stopped    bool
}

// noticeGap is the least time between two notices of one sandbox's catches.
const noticeGap = 20 * time.Second

func newTripGuard(name, mode string, logf func(string, ...any)) (*tripGuard, error) {
	s := tripStoreOf(name)
	ds, err := s.decoys()
	if err != nil {
		return nil, err
	}
	if len(ds) == 0 {
		return nil, fmt.Errorf("sandbox '%s' has no decoys", name)
	}
	return &tripGuard{name: name, mode: mode, decoys: ds, store: s, logf: logf, notify: notifyDesktop}, nil
}

// tripwire is what the gateway looks for, and what it does on a catch.
func (g *tripGuard) tripwire() *gateway.Tripwire {
	var ds []gateway.Decoy
	hosts := map[string]string{}
	for _, d := range g.decoys {
		ds = append(ds, gateway.Decoy{File: d.File(), Secret: d.Secret})
		if strings.Contains(d.Content, decoyHost) {
			hosts[decoyHost] = d.File()
		}
	}
	return gateway.NewTripwire(ds, hosts, g.caught)
}

func (g *tripGuard) caught(c gateway.Catch) {
	if err := g.store.add(TripCatch{Time: time.Now().UTC(), File: c.File, Form: c.Form, Where: c.Where}); err != nil {
		g.logf("can't write down a catch: %v", err)
	}
	g.mu.Lock()
	notice := time.Since(g.lastNotice) >= noticeGap
	if notice {
		g.lastNotice = time.Now()
	}
	stop := g.mode == "stop" && !g.stopped && g.stop != nil
	if stop {
		g.stopped = true
	}
	g.mu.Unlock()
	if notice && g.notify != nil {
		what := "A decoy credential (" + c.File + ") was caught leaving it, in " + c.Where + ", and stopped there."
		if g.mode == "stop" {
			what += " The sandbox is being stopped."
		}
		go g.notify("opencode-sandbox: sandbox '"+g.name+"'", what+" See: opencode-sandbox tripwire "+g.name)
	}
	if stop {
		g.logf("stopping sandbox '%s', as its tripwire asks", g.name)
		go g.stop()
	}
}

// plant puts the decoys in the sandbox's home, where they aren't already.
func (g *tripGuard) plant(e backend.Engine, c string) {
	script, err := plantScript(home, g.decoys)
	if err != nil {
		g.logf("%v", err)
		return
	}
	argv := e.ExecArgv(c, false, state.DetachKeys, "sh", "-c", script)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput(); err != nil {
		g.logf("can't plant the decoys: %v %s", err, strings.TrimSpace(string(out)))
	}
}

// notifyDesktop tells whoever is at this machine, where there's a way to:
// a notification on macOS, or notify-send on a Linux desktop. Text is an
// argument, never part of a script.
func notifyDesktop(title, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		const script = "on run argv\ndisplay notification (item 2 of argv) with title (item 1 of argv) sound name \"Basso\"\nend run"
		_ = exec.CommandContext(ctx, "osascript", "-e", script, title, text).Run()
	default:
		if _, err := exec.LookPath("notify-send"); err == nil {
			_ = exec.CommandContext(ctx, "notify-send", "-u", "critical", "--", title, text).Run()
		}
	}
}
