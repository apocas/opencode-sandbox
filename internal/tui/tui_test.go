package tui

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/apocas/opencode-sandbox/internal/core"
	"github.com/apocas/opencode-sandbox/internal/ui"
)

func sample() []core.Sandbox {
	return []core.Sandbox{
		{Name: "api-7f3a", State: core.StateOpen, Status: "open (5 minutes)", Created: "2 hours ago", Engine: "apple", RunsIn: "apple",
			KeyKind: "disposable", KeyName: "disposable", KeyInside: true, Providers: "my-provider", Gateway: true, Source: "/src/api", Version: core.Version,
			Limits: core.Limits{MemoryMB: 4096, CPUs: 4}},
		{Name: "web-12bc", State: core.StateClosed, Status: "closed 2 hours ago", Created: "3 days ago", Engine: "docker", RunsIn: "gvisor",
			KeyKind: "home", Key: "/h/.ssh/id_ed25519", KeyName: "id_ed25519", Providers: "anthropic,openai", APIKeysInside: true, Source: "/src/web", Version: "0.4.0"},
		{Name: "infra", State: core.StateNew, Status: "new", Created: "just now", Engine: "docker", RunsIn: "docker",
			KeyKind: "none", KeyName: "none", Providers: "", Source: "/ops"},
	}
}

// screen renders the model at w×h after msgs, without colors.
func screen(t *testing.T, m *model, w, h int, msgs ...tea.Msg) string {
	t.Helper()
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	for _, msg := range msgs {
		m.Update(msg)
	}
	return ansi.Strip(m.View().Content)
}

func newTest(t *testing.T) *model {
	t.Setenv("HOME", t.TempDir())
	return newModel(core.New(), ui.NewTheme(true), nil)
}

func press(s string) tea.KeyPressMsg {
	if s == "enter" {
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	}
	if s == "esc" {
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	}
	return tea.KeyPressMsg{Code: rune(s[0]), Text: s}
}

func TestListAndDetails(t *testing.T) {
	m := newTest(t)
	out := screen(t, m, 120, 20, rowsMsg{ss: sample()})
	for _, want := range []string{"opencode-sandbox " + core.Version, "Sandboxes (3)", "› ", "api-7f3a", "open · 5 minutes",
		"web-12bc", "closed 2 hours ago", "gvisor", "infra", "new", "copied from  /src/api", "enter open", "n new", "q quit"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	details := strings.Join(strings.Fields(ansi.Strip(m.details(46))), " ")
	for _, want := range []string{"a VM of its own (Apple container)", "disposable, stored inside the sandbox", "s shell · open in another terminal",
		"api keys on this machine, behind a gateway", "gateway not running; reopen to restart it",
		"limits 4 GB of memory, 4 CPUs"} {
		if !strings.Contains(details, want) {
			t.Errorf("details: missing %q in %q", want, details)
		}
	}
	// Where a sandbox's API keys are, in the list and in words.
	ss := sample()
	for i, want := range []struct{ listed, words string }{
		{"my-provider", "on this machine, behind a gateway"},
		{"anthropic,openai*", "inside the sandbox (it has no gateway)"},
		{"all (old sandbox)", "none"},
	} {
		if got := ui.Providers(ss[i]); got != want.listed {
			t.Errorf("%s is listed with %q, want %q", ss[i].Name, got, want.listed)
		}
		if got := ui.APIKeys(ss[i]); got != want.words {
			t.Errorf("%s: API keys %q, want %q", ss[i].Name, got, want.words)
		}
	}
	// A sandbox without limits says what that means.
	if got := ui.Limits(ss[1]); !strings.HasPrefix(got, "none: it may use all the memory and CPUs of its engine") {
		t.Errorf("%s: limits %q", ss[1].Name, got)
	}
	ss[0].APIKeysInside = true
	if got := ui.APIKeys(ss[0]); !strings.Contains(got, "inside the sandbox for a provider") || !strings.Contains(got, "the rest on this machine") {
		t.Errorf("a gateway that can't serve every provider: %q", got)
	}
	for i, l := range strings.Split(out, "\n") {
		if w := ansi.StringWidth(l); w > 120 {
			t.Errorf("line %d is %d wide", i, w)
		}
	}
	if n := len(strings.Split(out, "\n")); n > 20 {
		t.Errorf("%d lines for a 20-line terminal", n)
	}
	if os.Getenv("SHOW") != "" {
		t.Log("\n" + out)
	}
}

func TestEmptyAndNarrow(t *testing.T) {
	m := newTest(t)
	out := screen(t, m, 70, 16, rowsMsg{})
	if !strings.Contains(out, "No sandboxes yet.") || !strings.Contains(out, "to create one") {
		t.Errorf("empty list:\n%s", out)
	}
	m = newTest(t)
	out = screen(t, m, 70, 16, rowsMsg{ss: sample()})
	if strings.Contains(out, "copied from") {
		t.Error("details shown on a narrow terminal")
	}
	for _, l := range strings.Split(out, "\n") {
		if ansi.StringWidth(l) > 70 {
			t.Errorf("too wide: %q", l)
		}
	}
	if os.Getenv("SHOW") != "" {
		t.Log("\n" + out)
	}
}

func TestDeleteAsksFirst(t *testing.T) {
	m := newTest(t)
	screen(t, m, 120, 20, rowsMsg{ss: sample()})
	m.Update(press(" ")) // mark api-7f3a, move to web-12bc
	m.Update(press(" ")) // mark web-12bc
	out := screen(t, m, 120, 20, press("d"))
	if m.mode != confirmMode || !strings.Contains(out, "Delete 2 sandboxes?") || !strings.Contains(out, "api-7f3a") {
		t.Fatalf("no confirmation:\n%s", out)
	}
	m.Update(press("n"))
	if m.mode != listMode || m.busy != "" || !strings.Contains(m.status, "nothing deleted") {
		t.Errorf("n didn't keep them: mode %v busy %q status %q", m.mode, m.busy, m.status)
	}
}

func TestFilter(t *testing.T) {
	m := newTest(t)
	screen(t, m, 120, 20, rowsMsg{ss: sample()})
	m.Update(press("/"))
	for _, r := range "web" {
		m.Update(press(string(r)))
	}
	out := screen(t, m, 120, 20)
	if len(m.rows) != 1 || m.rows[0].Name != "web-12bc" || !strings.Contains(out, `1 match "web"`) {
		t.Errorf("filter: %d rows\n%s", len(m.rows), out)
	}
	// An applied filter doesn't hide what's said on the status line.
	m.Update(press("enter"))
	m.say(good, "deleted web-12bc")
	if out := screen(t, m, 120, 20); !strings.Contains(out, "✓ deleted web-12bc") || !strings.Contains(out, `1 match "web"`) {
		t.Errorf("the message is hidden by the applied filter:\n%s", out)
	}
	m.Update(press("esc"))
	if len(m.rows) != 3 {
		t.Errorf("esc didn't clear the filter: %d rows", len(m.rows))
	}
}

func TestKeyAndProgressViews(t *testing.T) {
	m := newTest(t)
	screen(t, m, 100, 24, rowsMsg{ss: sample()})
	m.mode, m.busy = progressMode, "Creating 'api-7f3a'" // watched to the end
	m.Update(createdMsg{c: &core.Created{Name: "api-7f3a", NewKey: &core.NewKey{Sandbox: "api-7f3a",
		PublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample opencode-sandbox-api-7f3a-2026-11-27", Fingerprint: "SHA256:abc",
		Inside: true, Why: "Apple container runs each sandbox in a VM of its own"}}})
	out := screen(t, m, 100, 24)
	for _, want := range []string{"New disposable SSH key for 'api-7f3a'", "INSIDE the sandbox", "ssh-ed25519 AAAA", "SHA256:abc", "y copy", "enter open the sandbox"} {
		if !strings.Contains(out, want) {
			t.Errorf("key view: missing %q\n%s", want, out)
		}
	}
	m.Update(press("esc"))
	m.mode, m.busy = progressMode, "Creating 'x'"
	m.prog = progress{title: "Creating sandbox 'x' from ~/src/x", done: []string{"Building the sandbox image"}, current: "Creating sandbox 'x'",
		log: []string{"#1 building", "#2 done"}, notes: []string{"› using the only provider in your opencode config: p1"}}
	out = screen(t, m, 100, 24)
	for _, want := range []string{"Creating sandbox 'x' from ~/src/x", "✓ Building the sandbox image", "Creating sandbox 'x'", "#2 done", "using the only provider", "can't be cancelled"} {
		if !strings.Contains(out, want) {
			t.Errorf("progress view: missing %q\n%s", want, out)
		}
	}
	if os.Getenv("SHOW") != "" {
		t.Log("\n" + out)
	}
}

// ctrlC is the ctrl+c key.
var ctrlC = tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}

// quits reports whether cmd quits the dashboard.
func quits(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

// pump runs cmd and feeds the model what it produces within 100ms, a few
// rounds deep: enough for a form to settle, without waiting on timers.
func pump(m *model, cmd tea.Cmd, depth int) {
	if cmd == nil || depth == 0 {
		return
	}
	ch := make(chan tea.Msg, 1)
	go func() { ch <- cmd() }()
	select {
	case msg := <-ch:
		// A batch or a sequence (an unexported slice of commands) is run
		// command by command; anything else goes to the model.
		if v := reflect.ValueOf(msg); msg != nil && v.Kind() == reflect.Slice && v.Type().Elem() == reflect.TypeOf(tea.Cmd(nil)) {
			for i := 0; i < v.Len(); i++ {
				pump(m, v.Index(i).Interface().(tea.Cmd), depth)
			}
		} else if msg != nil {
			_, next := m.Update(msg)
			pump(m, next, depth-1)
		}
	case <-time.After(100 * time.Millisecond):
	}
}

// withForm opens the new-sandbox form on a config with two providers.
func withForm(t *testing.T) *model {
	t.Helper()
	t.Setenv(core.TripwireEnv, "")
	m := newTest(t)
	cfg := filepath.Join(t.TempDir(), "oc.json")
	if err := os.WriteFile(cfg, []byte(`{"provider":{"p1":{"name":"One","models":{"m1":{}}},"p2":{"name":"Two","models":{"m2":{},"m3":{}}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_SANDBOX_CONFIG", cfg)
	screen(t, m, 110, 32, rowsMsg{ss: sample()})
	_, cmd := m.Update(press("n"))
	pump(m, cmd, 4)
	if m.mode != formMode {
		t.Fatalf("n didn't open the form: mode %v, status %q", m.mode, m.status)
	}
	return m
}

func TestFormShowsEverythingAndItsKeys(t *testing.T) {
	m := withForm(t)
	out := screen(t, m, 110, 32)
	for _, want := range []string{"New sandbox", "Folder to copy", "Name", "SSH key", "new disposable key", "Providers", "p1", "p2",
		"ctrl+s create", "tab complete", "enter next", "esc cancel"} {
		if !strings.Contains(out, want) {
			t.Errorf("form: missing %q", want)
		}
	}
	if strings.Count(out, "enter next") != 1 {
		t.Errorf("the keys are shown %d times, want once", strings.Count(out, "enter next"))
	}
	if os.Getenv("SHOW") != "" {
		t.Log("\n" + out)
	}
}

func TestEscAndCtrlCLeaveTheForm(t *testing.T) {
	for name, key := range map[string]tea.KeyPressMsg{"esc": press("esc"), "ctrl+c": ctrlC} {
		m := withForm(t)
		_, cmd := m.Update(key)
		if m.mode != listMode || m.form != nil || m.busy != "" {
			t.Errorf("%s: still in the form (mode %v, busy %q)", name, m.mode, m.busy)
		}
		if quits(cmd) {
			t.Errorf("%s in the form quit the dashboard", name)
		}
		if out := screen(t, m, 110, 32); !strings.Contains(out, "Sandboxes (3)") || !strings.Contains(out, "no sandbox created") {
			t.Errorf("%s: not back at the list:\n%s", name, out)
		}
	}
	// After moving on a field, shift+tab goes back one and esc still leaves.
	// tab moves on from the name, which has nothing to complete.
	m := withForm(t)
	m.nf.placeOK = func(string, string) error { return nil } // nothing runs sandboxes here
	_, cmd := m.Update(press("enter"))
	pump(m, cmd, 4)
	if out := screen(t, m, 110, 32); !strings.Contains(out, "shift+tab previous field") || strings.Contains(out, "tab complete") {
		t.Errorf("on the name: no way back shown, or completion offered:\n%s", out)
	}
	_, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	pump(m, cmd, 4)
	if out := screen(t, m, 110, 32); !strings.Contains(out, "←/→ change") {
		t.Errorf("tab didn't move on from the name to the key's choice:\n%s", out)
	}
	// On the providers' list, esc while filtering ends the filter first, and
	// only then leaves the form.
	_, cmd = m.Update(press("enter"))
	pump(m, cmd, 4)
	_, cmd = m.Update(press("/"))
	pump(m, cmd, 4)
	m.Update(press("esc"))
	if m.mode != formMode {
		t.Error("esc while filtering left the form instead of ending the filter")
	}
	m.Update(press("esc"))
	if m.mode != listMode {
		t.Error("esc on the providers didn't leave the form")
	}
	// On the last field, enter creates; tab there doesn't.
	m = withForm(t)
	m.nf.placeOK = func(string, string) error { return nil }
	for _, k := range []tea.KeyPressMsg{press("enter"), press("enter"), press("enter"), {Code: tea.KeySpace, Text: " "}, press("enter"),
		press("enter"), press("enter"), press("enter"), press("enter"), press("enter"), press("enter"), press("enter")} {
		_, cmd = m.Update(k)
		pump(m, cmd, 4)
	}
	if out := screen(t, m, 110, 32); !strings.Contains(out, "enter create") || !strings.Contains(out, "opencode arguments") {
		t.Errorf("on the last field:\n%s", out)
	}
	_, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	pump(m, cmd, 4)
	if m.mode != formMode || m.busy != "" {
		t.Fatalf("tab on the last field left the form: mode %v, busy %q", m.mode, m.busy)
	}
}

func TestCtrlCQuitsOnlyFromTheList(t *testing.T) {
	m := newTest(t)
	screen(t, m, 120, 20, rowsMsg{ss: sample()})
	// Twice, so one ctrl+c too many after closing opencode doesn't quit.
	if _, cmd := m.Update(ctrlC); quits(cmd) || !strings.Contains(m.status, "again to quit") {
		t.Errorf("the first ctrl+c in the list: quit %v, status %q", quits(cmd), m.status)
	}
	if _, cmd := m.Update(ctrlC); !quits(cmd) {
		t.Error("the second ctrl+c in the list didn't quit")
	}
	m.Update(ctrlC)
	m.Update(press("j")) // another key in between starts over
	if _, cmd := m.Update(ctrlC); quits(cmd) {
		t.Error("ctrl+c quit after another key in between")
	}
	if _, cmd := m.Update(press("q")); !quits(cmd) {
		t.Error("q didn't quit")
	}
	for _, md := range []mode{keyMode, confirmMode, inputMode, healthMode} {
		m := newTest(t)
		screen(t, m, 120, 20, rowsMsg{ss: sample()})
		m.mode = md
		_, cmd := m.Update(ctrlC)
		if quits(cmd) || m.mode != listMode {
			t.Errorf("ctrl+c in mode %v: quit %v, mode %v; want back at the list", md, quits(cmd), m.mode)
		}
	}
}

func TestLeavingAndReturningToProgress(t *testing.T) {
	m := newTest(t)
	screen(t, m, 120, 20, rowsMsg{ss: sample()})
	m.mode, m.busy = progressMode, "Creating 'new-1'"
	m.prog = progress{title: "Creating sandbox 'new-1'", current: "Building the sandbox image"}

	out := screen(t, m, 120, 20, press("esc"))
	if m.mode != listMode || m.busy == "" || !strings.Contains(out, "Creating 'new-1'…") || !strings.Contains(out, "Sandboxes (3)") {
		t.Fatalf("esc didn't go back to the list with the work carrying on:\n%s", out)
	}
	// Nothing else may start meanwhile, and the dashboard can't be quit.
	for _, k := range []string{"n", "d", "enter", "s", "c", "b", "q"} {
		_, cmd := m.Update(press(k))
		if m.mode != listMode || quits(cmd) || !strings.Contains(m.status, "wait until it's done creating 'new-1'") {
			t.Errorf("%s while busy: mode %v, quit %v, status %q", k, m.mode, quits(cmd), m.status)
		}
	}
	if out := screen(t, m, 120, 20); !strings.Contains(out, "wait until it's done") {
		t.Errorf("the reason isn't shown while busy:\n%s", out)
	}

	// Done while unwatched: said and pointed at, not opened.
	created := core.Sandbox{Name: "new-1", State: core.StateNew, Status: "new", RunsIn: "apple", Engine: "apple", KeyKind: "none", KeyName: "none"}
	_, cmd := m.Update(createdMsg{c: &core.Created{Name: "new-1"}})
	if m.busy != "" || m.mode != listMode || !strings.Contains(m.status, "created 'new-1'; enter opens it") {
		t.Errorf("after creation: busy %q, mode %v, status %q", m.busy, m.mode, m.status)
	}
	_ = cmd // a reload; here the list comes from the test
	m.Update(rowsMsg{ss: append(sample(), created)})
	if cur := m.current(); cur == nil || cur.Name != "new-1" {
		t.Errorf("the new sandbox isn't selected: %+v", cur)
	}

	// A failure while unwatched is shown.
	m.busy, m.prog = "Creating 'new-2'", progress{title: "Creating sandbox 'new-2'", log: []string{"#3 ERROR: no space left"}}
	m.Update(createdMsg{err: errors.New("could not build the image")})
	out = screen(t, m, 120, 20)
	if m.mode != progressMode || !strings.Contains(out, "could not build the image") || !strings.Contains(out, "no space left") {
		t.Errorf("failure not shown:\n%s", out)
	}
	m.Update(press("esc"))
	if m.mode != listMode {
		t.Error("esc didn't leave the failure")
	}
}

func TestArrowsMoveWhileFiltering(t *testing.T) {
	m := newTest(t)
	screen(t, m, 120, 20, rowsMsg{ss: sample()})
	m.Update(press("/"))
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if !m.filtering || m.cursor != 1 {
		t.Errorf("down while filtering: filtering %v, cursor %d", m.filtering, m.cursor)
	}
}

// The form says which dot files of the folder typed are copied too.
func TestFormNamesDotFiles(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	for _, f := range []string{".env", ".npmrc", ".gitignore"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	m := withForm(t)
	if got, want := m.nf.about(m.c), "copied into /workspace, never mounted; leave empty to copy nothing\nits dot files too, which often hold secrets: .env · .npmrc"; got != want {
		t.Errorf("about the folder: %q, want %q", got, want)
	}
	raw := screen(t, m, 110, 32)
	out := strings.Join(strings.Fields(strings.ReplaceAll(raw, "┃", " ")), " ")
	if !strings.Contains(out, "leave empty to copy nothing its dot files too, which often hold secrets: .env · .npmrc >") || strings.Contains(out, ".gitignore") {
		t.Errorf("the form doesn't name them:\n%s", raw)
	}
	if os.Getenv("SHOW") != "" {
		t.Log("\n" + raw)
	}
	// A folder without any: only what happens to it.
	clean := filepath.Join(dir, "src")
	if err := os.Mkdir(clean, 0o755); err != nil {
		t.Fatal(err)
	}
	m.nf.folder = clean
	if got := m.nf.about(m.c); got != "copied into /workspace, never mounted; leave empty to copy nothing" {
		t.Errorf("a folder without dot files: %q", got)
	}
	if o := m.nf.options("x"); o.Empty || o.Workspace != clean {
		t.Errorf("what's asked for with a folder: %+v", o)
	}
	m.nf.folder = filepath.Join(dir, "nope")
	if got := m.nf.about(m.c); got != "copied into /workspace, never mounted; leave empty to copy nothing" {
		t.Errorf("a folder that isn't there: %q", got)
	}
	// The field left empty: nothing is copied, and that isn't a mistake.
	for _, v := range []string{"", "  "} {
		m.nf.folder = v
		if got := m.nf.about(m.c); got != "nothing is copied: /workspace starts empty" {
			t.Errorf("no folder (%q): %q", v, got)
		}
		if o := m.nf.options("x"); !o.Empty || o.Workspace != "" {
			t.Errorf("what's asked for with no folder (%q): %+v", v, o)
		}
		if ws, err := m.nf.workspace(m.c); ws != "" || err != nil {
			t.Errorf("the folder of an empty field: %q, %v", ws, err)
		}
	}
}

// A folder typed with ~ is completed as typed. The form opens on "~" when
// the dashboard is started in the home folder.
func TestCompletingUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, d := range []string{"Github/api", "Github/web", "Documents", ".ssh"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		typed string
		want  []string
	}{
		{"~", []string{"~/"}},
		{"~/", []string{"~/Documents/", "~/Github/"}},
		{"~/G", []string{"~/Github/"}},
		{"~/Github/", []string{"~/Github/api/", "~/Github/web/"}},
		{"~/Github/a", []string{"~/Github/api/"}},
		{"~/.", []string{"~/.ssh/"}},
		{"~/x", nil},
		{home + "/G", []string{home + "/Github/"}},
		{"", nil},
	} {
		if got := dirSuggestions(c.typed); !reflect.DeepEqual(got, c.want) {
			t.Errorf("suggestions for %q: %q, want %q", c.typed, got, c.want)
		}
	}
	for _, c := range [][2]string{
		{"~", "~/"},
		{"~/", "~/"},
		{"~/G", "~/Github/"},
		{"~/Github/", "~/Github/"},
		{"~/Github/a", "~/Github/api/"},
		{"~/n", "~/notes.txt"},
		{"~/x", "~/x"},
		{home + "/D", home + "/Documents/"},
	} {
		if got := complete(c[0]); got != c[1] {
			t.Errorf("completing %q: %q, want %q", c[0], got, c[1])
		}
	}
}

// Every option is on the form from the start, each on a line of its own,
// with what a sandbox gets when it isn't changed.
func TestFormShowsEveryOption(t *testing.T) {
	m := withForm(t)
	out := screen(t, m, 110, 50)
	if os.Getenv("SHOW") != "" {
		t.Log("\n" + out)
	}
	for _, want := range []string{"New sandbox", "Folder to copy", "Name", "SSH key", "Providers", "Network", "open  the internet, your network",
		"Allowed hosts", "only with a filtered network", "Runs in", "automatic", "API keys", "proxied  they stay on this machine", "Tripwire", "on  decoy credentials",
		"Memory", "CPUs", "opencode arguments", "none (e.g. --model provider/model)", "ctrl+s create"} {
		if !strings.Contains(out, want) {
			t.Errorf("the form lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ctrl+o") {
		t.Errorf("the form still hides options behind ctrl+o:\n%s", out)
	}
	if o := m.nf.options("x"); o.Network != "open" || o.Gateway != "on" || o.Engine != "" || o.Runtime != "" || o.Key != "new" ||
		o.Tripwire != "on" || o.Memory != "" || o.CPUs != "" || len(o.Args) != 0 {
		t.Errorf("what's asked for when nothing is changed: %+v", o)
	}
	enter := press("enter")
	walk := func(keys ...tea.KeyPressMsg) {
		t.Helper()
		for _, k := range keys {
			_, cmd := m.Update(k)
			pump(m, cmd, 6)
		}
	}
	// Through folder, name, key and a provider, to the network: → changes it.
	walk(enter, enter, enter, tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}, enter)
	if out := screen(t, m, 110, 50); !strings.Contains(out, "←/→ change") {
		t.Errorf("on a choice, its keys:\n%s", out)
	}
	walk(tea.KeyPressMsg{Code: tea.KeyRight})
	if m.nf.network != "filtered" {
		t.Fatalf("network picked: %q", m.nf.network)
	}
	if out := screen(t, m, 110, 50); !strings.Contains(out, "hosts, or github, gitlab, npm, pypi, go") {
		t.Errorf("with a filtered network, the hosts field says what it takes:\n%s", out)
	}
	// A filtered network keeps the key that was picked, and takes a list of hosts.
	m.nf.allow = "github, example.com:8443  *.corp.example"
	if o := m.nf.options("x"); o.Network != "filtered" || o.Key != "new" || strings.Join(o.Allow, "|") != "github|example.com:8443|*.corp.example" {
		t.Errorf("what's asked for with a filtered network: %+v", o)
	}
	m.nf.allow = ""
	// No network: no key, whatever was picked before; and the gateway.
	walk(tea.KeyPressMsg{Code: tea.KeyRight})
	if o := m.nf.options("x"); o.Network != "none" || o.Key != "none" || len(o.Providers) != 1 {
		t.Errorf("what's asked for without a network: %+v", o)
	}
	if out := screen(t, m, 110, 50); !strings.Contains(out, "none, whichever is picked: without a network it has nowhere to log in to") {
		t.Errorf("without a network, the key field says so:\n%s", out)
	}
	m.nf.tripwire = "stop"
	if o := m.nf.options("x"); o.Tripwire != "stop" {
		t.Errorf("the tripwire asked for: %+v", o)
	}
	m.nf.tripwire = "on"
	m.nf.gateway = "off"
	if o := m.nf.options("x"); o.Gateway != "off" || o.Memory != "" || o.CPUs != "" {
		t.Errorf("gateway off: %+v", o)
	}
	m.nf.gateway, m.nf.network = "on", "open"
	// Its limits, as typed; what can't be one is refused in the field's words.
	m.nf.memory, m.nf.cpus = " 8g ", "6"
	if o := m.nf.options("x"); o.Memory != "8g" || o.CPUs != "6" {
		t.Errorf("limits: %+v", o)
	}
	for in, want := range map[string]string{"8": `"8" isn't an amount of memory; say it like 8g or 512m`, "100m": "opencode needs at least 512m, and 100m is less"} {
		if err := limitError(core.CheckLimits(in, "")); err == nil || err.Error() != want {
			t.Errorf("memory %q: %v, want %q", in, err, want)
		}
	}
	if err := limitError(core.CheckLimits("", "half")); err == nil || err.Error() != `must be a whole number of CPUs, 1 or more, not "half"` {
		t.Errorf("CPUs: %v", err)
	}
	if err := limitError(core.CheckLimits("", "")); err != nil {
		t.Errorf("fields left empty: %v", err)
	}
	// opencode's own arguments, taken apart as a shell would.
	m.nf.args = `--model "p1/m 1" --agent plan`
	if o := m.nf.options("x"); strings.Join(o.Args, "|") != "--model|p1/m 1|--agent|plan" {
		t.Errorf("opencode's arguments: %q", o.Args)
	}
	// Where it runs, as the form holds it.
	for v, want := range map[string][2]string{"|": {"", ""}, "apple|": {"apple", ""}, "docker|runsc-ssh": {"docker", "runsc-ssh"}} {
		if e, rt := placeOf(v); e != want[0] || rt != want[1] {
			t.Errorf("placeOf(%q) = %q, %q", v, e, rt)
		}
	}
	// ctrl+s creates it from any field, once everything checks; else it
	// says which field is wrong, and the form stays. (Nothing runs
	// sandboxes here: anywhere will do.)
	m.nf.placeOK = func(string, string) error { return nil }
	m.nf.memory = "8"
	walk(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	if m.mode != formMode || !strings.Contains(m.status, `Memory: "8" isn't an amount of memory`) {
		t.Errorf("ctrl+s with a wrong field: mode %v, %q", m.mode, m.status)
	}
	m.nf.memory = "8g"
	_, cmd := m.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	if m.mode != progressMode || cmd == nil || m.busy == "" {
		t.Fatalf("ctrl+s didn't create: mode %v, busy %q, %q", m.mode, m.busy, m.status)
	}
	notes := strings.Join(m.prog.notes, "\n")
	for _, want := range []string{"network open", "API keys proxied", "tripwire on", "8 GB of memory, 6 CPUs", `opencode --model "p1/m 1" --agent plan`} {
		if !strings.Contains(notes, want) {
			t.Errorf("the progress doesn't say %q: %q", want, notes)
		}
	}
}

func TestSplitArgs(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "  ": "", "--version": "--version", `--model a/b  --x`: "--model|a/b|--x",
		`"a b" 'c d' e\ f`: "a b|c d|e f", `--k="x y"`: "--k=x y", `''`: "", `'' x`: "|x", `a"b"c`: "abc", `'a\b'`: `a\b`,
	} {
		got, err := splitArgs(in)
		if err != nil || strings.Join(got, "|") != want || want == "" && len(got) != 0 && in != `''` {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{`"open`, `'open`, `x\`} {
		if got, err := splitArgs(in); err == nil {
			t.Errorf("%q was taken: %q", in, got)
		}
	}
}

// Where new sandboxes get no network by default, the form says so, and
// asks for none without more being asked.
func TestFormWithoutNetworkByDefault(t *testing.T) {
	t.Setenv(core.NetworkEnv, "none")
	m := withForm(t)
	if out := screen(t, m, 110, 50); !strings.Contains(out, "none, whichever is picked: without a network it has nowhere to log in to") ||
		!strings.Contains(out, "none  only its providers") {
		t.Errorf("the form doesn't say so:\n%s", out)
	}
	if o := m.nf.options("x"); o.Network != "none" || o.Key != "none" {
		t.Errorf("what's asked for: %+v", o)
	}
}

// `new` opens the form at once, filled in with what it was given; what it
// wasn't given is what a sandbox gets by itself.
func TestFormFilledInByNew(t *testing.T) {
	t.Setenv(core.TripwireEnv, "")
	t.Setenv(core.NetworkEnv, "")
	cfg := filepath.Join(t.TempDir(), "oc.json")
	if err := os.WriteFile(cfg, []byte(`{"provider":{"p1":{"name":"One","models":{"m1":{}}},"p2":{"name":"Two","models":{"m2":{}}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_SANDBOX_CONFIG", cfg)
	dir := t.TempDir()
	m := newTest(t)
	m.startNew = &core.CreateOptions{Workspace: dir, Name: "from-new", Key: "none", Providers: []string{"p2"},
		Network: "filtered", Allow: []string{"github", "example.com:8443"}, Engine: "docker", Runtime: "runc",
		Memory: "2g", CPUs: "3", Tripwire: "stop", Args: []string{"--model", "p2/m2", "it's"}}
	out := screen(t, m, 110, 60)
	if m.mode != formMode || m.intro {
		t.Fatalf("not straight into the form: mode %v, intro %v", m.mode, m.intro)
	}
	nf := m.nf
	if nf.name != "from-new" || nf.key != "none" || strings.Join(nf.providers, ",") != "p2" || nf.network != "filtered" ||
		nf.allow != "github, example.com:8443" || nf.place != "docker|runc" || nf.memory != "2g" || nf.cpus != "3" ||
		nf.tripwire != "stop" || nf.args != `--model p2/m2 'it'\''s'` {
		t.Errorf("filled in: %+v", nf)
	}
	for _, want := range []string{"from-new", "github, example.com:8443", "docker runc  as asked for", "2g", "stop  and the sandbox is stopped"} {
		if !strings.Contains(out, want) {
			t.Errorf("the form doesn't show %q:\n%s", want, out)
		}
	}
	// What the form asks for is what was given.
	m.nf.placeOK = func(string, string) error { return nil }
	o := nf.options("from-new")
	if o.Key != "none" || o.Network != "filtered" || o.Engine != "docker" || o.Runtime != "runc" || o.Tripwire != "stop" ||
		strings.Join(o.Args, "|") != "--model|p2/m2|it's" || strings.Join(o.Allow, ",") != "github,example.com:8443" {
		t.Errorf("asked for: %+v", o)
	}
	// Nothing given: the form as n opens it. A folder of nothing: empty.
	m = newTest(t)
	m.startNew = &core.CreateOptions{Empty: true}
	screen(t, m, 110, 60)
	if m.mode != formMode || m.nf.folder != "" || m.nf.key != "new" || m.nf.network != "open" || m.nf.tripwire != "on" || m.nf.place != "|" {
		t.Errorf("with nothing but --empty: %+v", m.nf)
	}
	// esc leaves it for the list, as from n.
	m.Update(press("esc"))
	if m.mode != listMode {
		t.Errorf("esc: mode %v", m.mode)
	}
}

func TestShellQuote(t *testing.T) {
	for _, a := range []string{"plain", "--model=a/b", "two words", "it's", `"quoted"`, "", `back\slash`, "tab\there"} {
		got, err := splitArgs(shellQuote(a))
		if err != nil || len(got) != 1 || got[0] != a {
			t.Errorf("%q written as %s, read back as %q, %v", a, shellQuote(a), got, err)
		}
	}
}
