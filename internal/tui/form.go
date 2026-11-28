package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"

	"github.com/apocas/opencode-sandbox/internal/core"
	"github.com/apocas/opencode-sandbox/internal/gateway"
	"github.com/apocas/opencode-sandbox/internal/netpolicy"
	"github.com/apocas/opencode-sandbox/internal/ui"
)

// newForm holds what the new-sandbox form asks.
type newForm struct {
	folder, name, key string
	providers         []string
	defaults          map[string]string // a default name for each folder

	// network is "open", "filtered" or "none", place where it runs (see
	// placeOf), and gateway "on" or "off": what CreateOptions takes.
	network, place, gateway string
	// memory ("8g") and cpus ("6") are the most it may use; each empty for
	// what new sandboxes get.
	memory, cpus string
	// tripwire is "on", "stop" or "off" (see core.TripwireFor).
	tripwire string
	// allow is what a sandbox with a filtered network may reach from the
	// start: hosts and built-in lists, with commas or spaces between them.
	allow string
	// args are opencode's own arguments, as a shell would take them apart.
	args string
	// manyProviders: the form asks which providers (there's more than one).
	manyProviders bool
	// placeOK says why a sandbox can't run in an engine and on a runtime
	// (core's CheckPlace; tests replace it).
	placeOK func(engine, rt string) error

	mu   sync.Mutex
	dots map[string]core.DotFiles // the dot files of each folder looked at
}

// dotFiles is what DotFiles finds in a folder, looked for once.
func (nf *newForm) dotFiles(c *core.Core, ws string) core.DotFiles {
	nf.mu.Lock()
	defer nf.mu.Unlock()
	d, ok := nf.dots[ws]
	if !ok {
		d = c.DotFiles(ws)
		nf.dots[ws] = d
	}
	return d
}

// empty says whether the folder field is left empty: nothing is copied.
func (nf *newForm) empty() bool { return strings.TrimSpace(nf.folder) == "" }

// workspace is the folder typed so far, checked; "" where nothing is copied.
func (nf *newForm) workspace(c *core.Core) (string, error) {
	if nf.empty() {
		return "", nil
	}
	return c.ResolveWorkspace(expand(nf.folder))
}

// about describes the folder typed so far: what happens to it, and the dot
// files it has, which are copied too.
func (nf *newForm) about(c *core.Core) string {
	const copied = "copied into /workspace, never mounted; leave empty to copy nothing"
	if nf.empty() {
		return "nothing is copied: /workspace starts empty"
	}
	ws, err := nf.workspace(c)
	if err != nil {
		return copied
	}
	if d := nf.dotFiles(c, ws); len(d.Found) > 0 {
		// On a line of its own, short enough not to be wrapped: the form
		// would break it in the middle of a name, at a dot.
		line := []rune("its dot files too, which often hold secrets: " + strings.ReplaceAll(d.List(3), ", ", " · "))
		if len(line) > 76 {
			line = append(line[:75], '…')
		}
		return copied + "\n" + string(line)
	}
	return copied
}

// startForm opens the new-sandbox form, filled in with what pre says where
// it says something (nil for nothing): what `new` was given.
func (m *model) startForm(pre *core.CreateOptions) tea.Cmd {
	if m.isBusy() {
		return nil
	}
	if err := m.c.CanCreate(); err != nil {
		m.say(bad, "%v", err)
		return nil
	}
	ps, err := m.c.ProviderChoices()
	if err != nil {
		m.say(bad, "%v", err)
		return nil
	}
	wd, _ := os.Getwd()
	nf := &newForm{folder: ui.Tilde(wd), defaults: map[string]string{}, dots: map[string]core.DotFiles{}}
	c := m.c
	defaultName := func() string {
		ws, err := nf.workspace(c)
		if err != nil {
			return "the folder's name"
		}
		if n, ok := nf.defaults[ws]; ok {
			return n
		}
		n := c.DefaultName(ws)
		nf.defaults[ws] = n
		return n
	}
	if pre == nil {
		pre = &core.CreateOptions{}
	}
	choices, why := c.KeyChoicesFor(pre.Engine, pre.Runtime)
	keyOpts := make([]huh.Option[string], len(choices))
	for i, k := range choices {
		keyOpts[i] = huh.NewOption(k.Label+"  "+m.t.Dim.Render(k.Detail), k.Value)
	}
	nf.key = "new"
	if k := pre.Key; k != "" {
		known := false
		for _, ch := range choices {
			known = known || ch.Value == k
		}
		if !known { // a path, say: as it was given, for Create to check
			keyOpts = append(keyOpts, huh.NewOption(k, k))
		}
		nf.key = k
	}
	// What new sandboxes get when nothing more is asked.
	nf.network, _ = core.NetworkFor("")
	nf.gateway = "on"
	if !gateway.Wanted(os.Getenv(gateway.Switch)) {
		nf.gateway = "off"
	}
	nf.fill(c, pre)
	if nf.tripwire, err = core.TripwireFor(pre.Tripwire, nf.gateway == "on"); err != nil || nf.tripwire == "" {
		nf.tripwire = "on" // what's wrong is said when the form ends
	}
	nf.placeOK = c.CheckPlace
	fields := []huh.Field{
		huh.NewInput().Title("Folder to copy").
			DescriptionFunc(func() string { return nf.about(c) }, &nf.folder).
			Value(&nf.folder).
			SuggestionsFunc(func() []string { return dirSuggestions(nf.folder) }, &nf.folder).
			Validate(func(v string) error { return nf.checkFolder(c, v) }),
		huh.NewInput().Title("Name").
			PlaceholderFunc(defaultName, &nf.folder).
			Value(&nf.name).
			Validate(func(v string) error { return nf.checkName(c, v) }),
		keyField(nf, why, keyOpts),
	}
	if len(ps) > 1 {
		nf.manyProviders = true
		opts := make([]huh.Option[string], len(ps))
		for i, p := range ps {
			opts[i] = huh.NewOption(p.ID+"  "+m.t.Dim.Render(p.Description), p.ID)
		}
		// Height: the list's own, plus title and description. Left unset,
		// huh takes those two lines off the list and hides its options.
		fields = append(fields, huh.NewMultiSelect[string]().Title("Providers the sandbox may use").
			Description("space selects one or more").
			Options(opts...).Height(min(len(opts), 8)+2).Value(&nf.providers).
			Validate(func(v []string) error { return checkProviders(v) }))
	}
	fields = append(fields, optionFields(m, nf, pre)...)
	m.nf = nf
	// In a text field, tab completes the folder being typed, as in the copy
	// prompt and a shell (huh's own key for that is ctrl+e); enter moves on.
	// Where there's nothing to complete, tab moves on too (see updateForm).
	km := huh.NewDefaultKeyMap()
	km.Input.AcceptSuggestion = key.NewBinding(key.WithKeys("tab", "ctrl+e"), key.WithHelp("tab", "complete"))
	km.Input.Next = key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "next"))
	km.MultiSelect.Toggle = key.NewBinding(key.WithKeys(km.MultiSelect.Toggle.Keys()...), key.WithHelp("space", "select"))
	km.Select.Left = key.NewBinding(key.WithKeys("left", "h"), key.WithHelp("←/→", "change"))
	km.Select.Right = key.NewBinding(key.WithKeys("right", "l"), key.WithHelp("←/→", "change"))
	// The footer shows the keys (see formHints), not the form itself. Every
	// option is on the one page: what isn't changed keeps what's shown.
	m.form = huh.NewForm(huh.NewGroup(fields...).Title("New sandbox")).
		WithTheme(huh.ThemeFunc(huh.ThemeCharm)).WithKeyMap(km).WithShowHelp(false).WithWidth(min(max(m.w-8, 40), 100))
	m.mode = formMode
	return tea.Batch(m.form.Init(), m.sizeForm())
}

// fill sets the form's fields to what o says, where it says something: what
// `new` was given. The network and the gateway are filled in before (they
// decide what the tripwire is by default).
func (nf *newForm) fill(c *core.Core, o *core.CreateOptions) {
	nf.place = o.Engine + "|" + o.Runtime
	switch {
	case o.Empty:
		nf.folder = ""
	case o.Workspace != "":
		nf.folder = o.Workspace
		if ws, err := c.ResolveWorkspace(expand(o.Workspace)); err == nil {
			nf.folder = ui.Tilde(ws)
		}
	}
	nf.name, nf.providers = o.Name, o.Providers
	if o.Network != "" {
		nf.network = o.Network
	}
	if o.Gateway != "" {
		nf.gateway = o.Gateway
	}
	nf.allow = strings.Join(o.Allow, ", ")
	nf.memory, nf.cpus = o.Memory, o.CPUs
	var args []string
	for _, a := range o.Args {
		args = append(args, shellQuote(a))
	}
	nf.args = strings.Join(args, " ")
}

// shellQuote writes an argument so that splitArgs reads it back the same.
func shellQuote(a string) string {
	if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%_+=:,./-") == "" {
		return a
	}
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}

// options are what the form asks Create for, for a sandbox by that name.
func (nf *newForm) options(name string) core.CreateOptions {
	o := core.CreateOptions{Workspace: expand(nf.folder), Name: name, Key: nf.key, Providers: nf.providers,
		Network: nf.network, Gateway: nf.gateway,
		Memory: strings.TrimSpace(nf.memory), CPUs: strings.TrimSpace(nf.cpus), Allow: hostWords(nf.allow),
		Tripwire: nf.tripwire}
	o.Args, _ = splitArgs(nf.args)
	if nf.empty() {
		o.Workspace, o.Empty = "", true
	}
	o.Engine, o.Runtime = placeOf(nf.place)
	if o.Network == "none" {
		o.Key = "none" // nowhere to log in to
	}
	return o
}

// hostWords takes what's typed in the form's list of hosts apart.
func hostWords(typed string) []string {
	return strings.FieldsFunc(typed, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}

// placeOf takes a place's value in the form apart: the engine and runtime
// CreateOptions takes.
func placeOf(v string) (engine, rt string) {
	engine, rt, _ = strings.Cut(v, "|")
	return
}

// keyField asks which SSH key; why says why keys from ~/.ssh aren't
// offered, if they aren't. Without a network it gets none, and says so.
func keyField(nf *newForm, why string, opts []huh.Option[string]) huh.Field {
	f := huh.NewSelect[string]().Inline(true).
		TitleFunc(func() string {
			if nf.network == "none" {
				return "SSH key: none, whichever is picked: without a network it has nowhere to log in to"
			}
			return "SSH key"
		}, &nf.network).
		Options(opts...).Value(&nf.key)
	if why != "" { // (an empty description would still take a line)
		f.Description(why)
	}
	return f
}

// optionFields are the options that have defaults, each on a line of its
// own: what the sandbox can reach, where it runs, where its providers' API
// keys are, its tripwire, the memory and CPUs it may use, and opencode's
// own arguments.
func optionFields(m *model, nf *newForm, pre *core.CreateOptions) []huh.Field {
	c, dim := m.c, m.t.Dim.Render
	var places []huh.Option[string]
	known := false
	for _, p := range c.Places() {
		places = append(places, huh.NewOption(p.Label+"  "+dim(p.Detail), p.Engine+"|"+p.Runtime))
		known = known || p.Engine+"|"+p.Runtime == nf.place
	}
	if len(places) == 0 { // (a form opened where nothing runs sandboxes)
		places = append(places, huh.NewOption("automatic", "|"))
		known = known || nf.place == "|"
	}
	if !known { // as it was given: --engine docker --runtime runc, say
		label := strings.TrimSpace(pre.Engine + " " + pre.Runtime)
		places = append(places, huh.NewOption(label+"  "+dim("as asked for"), nf.place))
	}
	// What a sandbox gets in the place picked when the field is left empty.
	usual := func() core.Limits {
		l, _ := c.LimitsFor(placeOf(nf.place))
		return l
	}
	return []huh.Field{
		huh.NewSelect[string]().Title("Network").Inline(true).
			Options(
				huh.NewOption("open  "+dim("the internet, your network and services on this machine"), "open"),
				huh.NewOption("filtered  "+dim("only its providers and the hosts allowed below"), "filtered"),
				huh.NewOption("none  "+dim("only its providers: no SSH key, no downloads"), "none"),
			).Value(&nf.network),
		huh.NewInput().Title("Allowed hosts").
			PlaceholderFunc(func() string {
				if nf.network == "filtered" {
					return "hosts, or github, gitlab, npm, pypi, go"
				}
				return "only with a filtered network"
			}, &nf.network).
			Value(&nf.allow).
			Validate(nf.checkHosts),
		huh.NewSelect[string]().Title("Runs in").Inline(true).
			Options(places...).Value(&nf.place).
			Validate(func(v string) error { return nf.checkPlace(c, v) }),
		huh.NewSelect[string]().Title("API keys").Inline(true).
			Options(
				huh.NewOption("proxied  "+dim("they stay on this machine; a gateway here puts them into its requests"), "on"),
				huh.NewOption("inside the sandbox  "+dim("in its config, where the agent can read them"), "off"),
			).Value(&nf.gateway).
			Validate(nf.checkGateway),
		huh.NewSelect[string]().Title("Tripwire").Inline(true).
			Options(
				huh.NewOption("on  "+dim("decoy credentials: one leaving is refused, and you're told"), "on"),
				huh.NewOption("stop  "+dim("and the sandbox is stopped"), "stop"),
				huh.NewOption("off  "+dim("no decoys"), "off"),
			).Value(&nf.tripwire).
			Validate(nf.checkTripwire),
		huh.NewInput().Title("Memory").
			PlaceholderFunc(func() string {
				if l := usual(); l.MemoryMB > 0 {
					return core.MemoryArg(l.MemoryMB) + " (like 8g or 512m)"
				}
				return "no limit"
			}, &nf.place).
			Value(&nf.memory).
			Validate(checkMemory),
		huh.NewInput().Title("CPUs").
			PlaceholderFunc(func() string {
				if l := usual(); l.CPUs > 0 {
					return fmt.Sprint(l.CPUs)
				}
				return "no limit"
			}, &nf.place).
			Value(&nf.cpus).
			Validate(checkCPUs),
		huh.NewInput().Title("opencode arguments").
			Placeholder("none (e.g. --model provider/model)").
			Value(&nf.args).
			Validate(func(v string) error { _, err := splitArgs(v); return err }),
	}
}

// The form's checks, each of one field's value, in the light of the others.

func (nf *newForm) checkFolder(c *core.Core, v string) error {
	if strings.TrimSpace(v) == "" {
		return nil // nothing is copied
	}
	_, err := c.ResolveWorkspace(expand(v))
	return err
}

func (nf *newForm) checkName(c *core.Core, v string) error {
	if v == "" {
		return nil
	}
	return c.CheckName(v)
}

func checkProviders(v []string) error {
	if len(v) == 0 {
		return errors.New("pick at least one")
	}
	return nil
}

func (nf *newForm) checkHosts(v string) error {
	ws := hostWords(v)
	if len(ws) > 0 && nf.network != "filtered" {
		return errors.New("a list of hosts goes with the filtered network: pick that above, or leave this empty")
	}
	for _, w := range ws {
		if err := netpolicy.Check(w); err != nil {
			return err
		}
	}
	return nil
}

func (nf *newForm) checkPlace(c *core.Core, v string) error {
	engine, rt := placeOf(v)
	if err := nf.placeOK(engine, rt); err != nil {
		return err
	}
	if nf.network == "none" || nf.key == "new" || nf.key == "none" {
		return nil
	}
	choices, _ := c.KeyChoicesFor(engine, rt)
	for _, k := range choices {
		if k.Value == nf.key {
			return nil
		}
	}
	return fmt.Errorf("the SSH key picked (%s) would have to be copied into a sandbox there; pick a disposable key or none", nf.key)
}

func (nf *newForm) checkGateway(v string) error {
	if v == "off" && nf.network != "open" {
		return errors.New("without a network of its own, a sandbox reaches its providers through the gateway only")
	}
	return nil
}

func (nf *newForm) checkTripwire(v string) error {
	if v != "off" && nf.gateway == "off" {
		return errors.New("the tripwire is watched by the gateway: with the API keys inside the sandbox, pick off")
	}
	return nil
}

// limitError is why a limit typed in the form can't be used, without the
// option's name core puts first.
func limitError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, by := range []string{"--memory: ", "--cpus ", "--memory ", "--cpus: "} {
		msg = strings.TrimPrefix(msg, by)
	}
	return errors.New(msg)
}

func checkMemory(v string) error { return limitError(core.CheckLimits(strings.TrimSpace(v), "")) }
func checkCPUs(v string) error   { return limitError(core.CheckLimits("", strings.TrimSpace(v))) }

// check runs every field's check on what the form holds now, and says which
// field is wrong first: for a sandbox created from any field (ctrl+s).
func (nf *newForm) check(c *core.Core) error {
	_, argsErr := splitArgs(nf.args)
	for _, f := range []struct {
		title string
		err   error
	}{
		{"Folder to copy", nf.checkFolder(c, nf.folder)},
		{"Name", nf.checkName(c, nf.name)},
		{"Providers", func() error {
			if nf.manyProviders {
				return checkProviders(nf.providers)
			}
			return nil
		}()},
		{"Allowed hosts", nf.checkHosts(nf.allow)},
		{"Runs in", nf.checkPlace(c, nf.place)},
		{"API keys", nf.checkGateway(nf.gateway)},
		{"Tripwire", nf.checkTripwire(nf.tripwire)},
		{"Memory", checkMemory(nf.memory)},
		{"CPUs", checkCPUs(nf.cpus)},
		{"opencode arguments", argsErr},
	} {
		if f.err != nil {
			return fmt.Errorf("%s: %w", f.title, f.err)
		}
	}
	return nil
}

// splitArgs takes arguments apart as a shell would: at spaces, except in
// quotes; a backslash keeps the next character as it is.
func splitArgs(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	in, quote, escaped := false, rune(0), false
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped, in = false, true
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	switch {
	case quote != 0:
		return nil, fmt.Errorf("a %c is never closed", quote)
	case escaped:
		return nil, errors.New("it ends in a backslash")
	case in:
		out = append(out, cur.String())
	}
	return out, nil
}

// sizeForm tells the form how much room it has, so it shows every field
// that fits and scrolls to the one in use otherwise.
func (m *model) sizeForm() tea.Cmd {
	if m.form == nil || m.w == 0 {
		return nil
	}
	// header, status and footer (up to two lines), and the form's padding
	f, cmd := m.form.Update(tea.WindowSizeMsg{Width: m.w, Height: max(m.h-7, 6)})
	if ff, ok := f.(*huh.Form); ok {
		m.form = ff
	}
	return cmd
}

// formUses reports whether the field in use has a job for key right now,
// e.g. esc while filtering a list.
func formUses(f *huh.Form, k string) bool {
	if f == nil {
		return false
	}
	for _, b := range f.KeyBinds() {
		if !b.Enabled() {
			continue
		}
		for _, bk := range b.Keys() {
			if bk == k {
				return true
			}
		}
	}
	return false
}

// formEnter says what enter does in the field in use: "next", "select",
// "submit"…
func formEnter(f *huh.Form) string {
	for _, b := range f.KeyBinds() {
		if !b.Enabled() {
			continue
		}
		for _, k := range b.Keys() {
			if k == "enter" {
				return b.Help().Desc
			}
		}
	}
	return ""
}

// formHints lists the keys of the field in use, then how to leave.
func formHints(f *huh.Form) [][2]string {
	var out [][2]string
	seen := map[string]bool{}
	for _, b := range f.KeyBinds() {
		h := b.Help()
		if !b.Enabled() || h.Key == "" || seen[h.Key+h.Desc] {
			continue
		}
		seen[h.Key+h.Desc] = true
		desc := h.Desc
		switch desc {
		case "back":
			desc = "previous field"
		case "submit":
			desc = "create"
		}
		out = append(out, [2]string{h.Key, desc})
	}
	if !formUses(f, "esc") {
		out = append(out, [2]string{"esc", "cancel"})
	}
	return out
}

func (m *model) updateForm(msg tea.Msg) (tea.Model, tea.Cmd) {
	// ctrl+s creates the sandbox from any field, with what the form shows.
	if k, ok := msg.(tea.KeyPressMsg); ok && k.String() == "ctrl+s" {
		if err := m.nf.check(m.c); err != nil {
			m.say(bad, "%v", err)
			return m, nil
		}
		return m.createFromForm()
	}
	// tab moves on from a text field with nothing to complete. Never from
	// the last field: there, moving on would create the sandbox.
	if k, ok := msg.(tea.KeyPressMsg); ok && k.String() == "tab" && !formUses(m.form, "tab") {
		if _, text := m.form.GetFocusedField().(*huh.Input); text && formEnter(m.form) == "next" {
			msg = tea.KeyPressMsg{Code: tea.KeyEnter}
		}
	}
	f, cmd := m.form.Update(msg)
	if ff, ok := f.(*huh.Form); ok {
		m.form = ff
	}
	switch m.form.State {
	case huh.StateAborted:
		m.mode, m.form = listMode, nil
		m.say(info, "no sandbox created")
		return m, nil
	case huh.StateCompleted:
		return m.createFromForm()
	}
	return m, cmd
}

// createFromForm creates the sandbox the form describes.
func (m *model) createFromForm() (tea.Model, tea.Cmd) {
	{
		nf, c := m.nf, m.c
		m.mode, m.form = progressMode, nil
		ws, _ := nf.workspace(c)
		name := nf.name
		if name == "" {
			name = nf.defaults[ws]
		}
		o := nf.options(name)
		m.prog = progress{title: "Creating sandbox '" + name + "' from " + ui.Tilde(ws)}
		if ws == "" {
			m.prog.title = "Creating sandbox '" + name + "', with nothing copied into it"
		}
		m.prog.notes = append(m.prog.notes, prefix(false)+nf.summary(c))
		if d := nf.dotFiles(c, ws); len(d.Found) > 0 {
			m.prog.notes = append(m.prog.notes, prefix(true)+"copying its dot files too: "+d.List(4))
		}
		return m, m.background("Creating '"+name+"'", func() tea.Msg {
			created, err := c.Create(o)
			return createdMsg{created, err}
		})
	}
}

// summary says in a line what the sandbox gets: "network filtered (github)
// · Apple container · API keys proxied · tripwire on · 4 GB of
// memory, 4 CPUs".
func (nf *newForm) summary(c *core.Core) string {
	network := "network " + nf.network
	if ws := hostWords(nf.allow); nf.network == "filtered" && len(ws) > 0 {
		network += " (" + strings.Join(ws, ", ") + ")"
	}
	where := "automatic"
	for _, p := range c.Places() {
		if p.Engine+"|"+p.Runtime == nf.place {
			where = p.Label
		}
	}
	keys := map[string]string{"on": "API keys proxied", "off": "API keys inside"}[nf.gateway]
	l, _ := c.LimitsFor(placeOf(nf.place))
	if m := strings.TrimSpace(nf.memory); m != "" {
		l.MemoryMB, _ = core.ParseMemory(m)
	}
	if n := strings.TrimSpace(nf.cpus); n != "" {
		fmt.Sscan(n, &l.CPUs)
	}
	limits := l.String()
	if l == (core.Limits{}) {
		limits = "the usual limits"
	}
	parts := []string{network, where, keys, "tripwire " + nf.tripwire, limits}
	if strings.TrimSpace(nf.args) != "" {
		parts = append(parts, "opencode "+strings.TrimSpace(nf.args))
	}
	return strings.Join(parts, " · ")
}

// dirSuggestions completes the folder being typed.
func dirSuggestions(typed string) []string {
	if typed == "~" {
		return []string{"~/"}
	}
	head, base := filepath.Split(typed)
	if head == "" {
		return nil
	}
	ents, err := os.ReadDir(expand(head))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), base) || strings.HasPrefix(e.Name(), ".") && !strings.HasPrefix(base, ".") {
			continue
		}
		out = append(out, head+e.Name()+"/")
	}
	sort.Strings(out)
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}
