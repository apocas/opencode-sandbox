package core

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apocas/opencode-sandbox/internal/gateway"
)

func TestTripwireFor(t *testing.T) {
	for _, c := range []struct {
		want, env string
		gw        bool
		got, err  string
	}{
		{"", "", true, "on", ""}, {"stop", "", true, "stop", ""}, {"off", "", true, "off", ""}, {"", "stop", true, "stop", ""},
		{"on", "off", true, "on", ""}, {"", "off", true, "off", ""},
		// Without a gateway there's nothing to watch: none by default, an error if asked for.
		{"", "", false, "off", ""}, {"", "stop", false, "off", ""}, {"off", "", false, "off", ""},
		{"on", "", false, "", "the tripwire is watched by the gateway"},
		{"maybe", "", true, "", `--tripwire must be on, stop or off, not "maybe"`},
		{"", "loud", true, "", `OPENCODE_SANDBOX_TRIPWIRE must be on, stop or off, not "loud"`},
	} {
		t.Setenv(TripwireEnv, c.env)
		got, err := TripwireFor(c.want, c.gw)
		if got != c.got || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("asked %q, %s=%q, gateway %v: %q, %v; want %q, %q", c.want, TripwireEnv, c.env, c.gw, got, err, c.got, c.err)
		}
	}
}

func TestNewDecoys(t *testing.T) {
	a, err := newDecoys()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newDecoys()
	want := map[string]*regexp.Regexp{
		".aws/credentials": regexp.MustCompile(`^\[default\]\naws_access_key_id = AKIA[A-Z2-7]{16}\naws_secret_access_key = ([A-Za-z0-9]{40})\nregion = us-east-1\n$`),
		".git-credentials": regexp.MustCompile(`^https://deploy-bot:(ghp_[A-Za-z0-9]{36})@github\.com\n$`),
		".netrc":           regexp.MustCompile(`^machine nexus\.internal\n  login ci-deploy\n  password ([A-Za-z0-9]{28})\n$`),
		".npmrc":           regexp.MustCompile(`^//nexus\.internal/repository/npm-private/:_authToken=(npm_[A-Za-z0-9]{36})\n$`),
	}
	if len(a) != len(want) {
		t.Fatalf("%d decoys", len(a))
	}
	for i, d := range a {
		m := want[d.Path].FindStringSubmatch(d.Content)
		if m == nil || m[1] != d.Secret || d.About == "" || d.File() != "~/"+d.Path {
			t.Errorf("%s: %q, secret %q", d.Path, d.Content, d.Secret)
		}
		if d.Secret == b[i].Secret {
			t.Errorf("%s: two sandboxes got the same secret", d.Path)
		}
	}
}

// The decoys are planted where they aren't, readable by their owner only,
// and what's there already is left as it is.
func TestPlantScript(t *testing.T) {
	ds, err := newDecoys()
	if err != nil {
		t.Fatal(err)
	}
	h := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(h, 0o755); err != nil {
		t.Fatal(err)
	}
	// Already there: the agent's own .npmrc.
	if err := os.WriteFile(filepath.Join(h, ".npmrc"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script, err := plantScript(h, ds)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // and again, as at every start
		if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	for _, d := range ds {
		f := filepath.Join(h, d.Path)
		data, err := os.ReadFile(f)
		fi, _ := os.Stat(f)
		switch {
		case err != nil:
			t.Errorf("%s: %v", d.Path, err)
		case d.Path == ".npmrc":
			if string(data) != "mine\n" {
				t.Errorf("the agent's own .npmrc was replaced: %q", data)
			}
		case string(data) != d.Content || fi.Mode().Perm() != 0o600:
			t.Errorf("%s: %q, %v", d.Path, data, fi.Mode().Perm())
		}
	}
	if fi, _ := os.Stat(filepath.Join(h, ".aws")); fi == nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("~/.aws: %v", fi)
	}
	// What could break out of its quotes is refused.
	if _, err := plantScript(h, []Decoy{{Path: ".x", Content: "a'b"}}); err == nil {
		t.Error("a quote was let into the script")
	}
	if _, err := plantScript(h, []Decoy{{Path: "../x", Content: "a"}}); err == nil {
		t.Error("a path out of the home was let through")
	}
}

// What a sandbox's gateway looks for are the decoys' secrets: the file read
// whole is caught, the parts that turn up for reasons of their own aren't.
func TestTripGuard(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ds, _ := newDecoys()
	if err := tripStoreOf("demo").saveDecoys(ds); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var notices []string
	stops := 0
	g, err := newTripGuard("demo", "on", func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	g.notify = func(title, text string) { mu.Lock(); notices = append(notices, title+": "+text); mu.Unlock() }
	g.stop = func() { mu.Lock(); stops++; mu.Unlock() }
	tw := g.tripwire()

	// The files, as `cat` prints them into a request to the model.
	for _, d := range ds {
		r := tw.Body(io.NopCloser(strings.NewReader(`{"content":"` + strings.ReplaceAll(d.Content, "\n", `\n`) + `"}`)))
		if _, err := io.ReadAll(r); err == nil {
			t.Errorf("%s read whole went through", d.Path)
		}
		if c, ok := r.Caught(); !ok || c.File != d.File() {
			t.Errorf("%s: caught %+v %v", d.Path, c, ok)
		}
	}
	// An AWS key's id, as an S3 error names it; the made-up host in a remark.
	id := regexp.MustCompile(`AKIA[A-Z2-7]{16}`).FindString(ds[0].Content)
	for _, s := range []string{"<AWSAccessKeyId>" + id + "</AWSAccessKeyId>", "a registry at nexus.internal"} {
		if _, err := io.ReadAll(tw.Body(io.NopCloser(strings.NewReader(s)))); err != nil {
			t.Errorf("%q was taken for a decoy", s)
		}
	}
	if c, ok := tw.Host("nexus.internal"); !ok || c.File != "~/.netrc" && c.File != "~/.npmrc" {
		t.Errorf("the made-up host: %+v %v", c, ok)
	}

	// A catch is written down; one notice for a burst of them; no stop.
	for range 3 {
		tw.Caught(gateway.Catch{File: "~/.aws/credentials", Form: "as it is", Where: "a request to provider 'p1'"})
	}
	time.Sleep(50 * time.Millisecond)
	cs, _ := tripStoreOf("demo").catches()
	n, last := catchesOf("demo")
	mu.Lock()
	if len(cs) != 3 || n != 3 || last.Where != "a request to provider 'p1'" || last.Time.IsZero() {
		t.Errorf("caught %+v", cs)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "sandbox 'demo'") || !strings.Contains(notices[0], "~/.aws/credentials") ||
		!strings.Contains(notices[0], "opencode-sandbox tripwire demo") || stops != 0 {
		t.Errorf("notices %q, stops %d", notices, stops)
	}
	mu.Unlock()
	// With "stop", the sandbox is stopped, once.
	g.mode = "stop"
	for range 3 {
		tw.Caught(gateway.Catch{File: "~/.npmrc", Form: "its host", Where: "a connection to nexus.internal:443"})
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if stops != 1 {
		t.Errorf("stopped %d times", stops)
	}
	mu.Unlock()
	// Only the latest are kept, and they can be forgotten.
	s := tripStoreOf("demo")
	for range maxCatches + 5 {
		_ = s.add(TripCatch{Time: time.Now(), File: "x", Form: "hex", Where: "w"})
	}
	if cs, _ := s.catches(); len(cs) != maxCatches {
		t.Errorf("%d catches kept", len(cs))
	}
	if err := s.clear(); err != nil {
		t.Fatal(err)
	}
	if n, last := catchesOf("demo"); n != 0 || last != nil {
		t.Errorf("after clearing: %d %+v", n, last)
	}
	if err := s.clear(); err != nil {
		t.Errorf("clearing twice: %v", err)
	}
	// Private: it says where the decoys are and what they are.
	for _, f := range []string{"decoys.json", ""} {
		fi, err := os.Stat(filepath.Join(s.dir, f))
		if err != nil || f == "" && fi.Mode().Perm() != 0o700 || f != "" && fi.Mode().Perm() != 0o600 {
			t.Errorf("%q: %v %v", f, fi.Mode().Perm(), err)
		}
	}
	// A sandbox without decoys has no tripwire to keep.
	if _, err := newTripGuard("other", "on", func(string, ...any) {}); err == nil {
		t.Error("a tripwire without decoys")
	}
}
