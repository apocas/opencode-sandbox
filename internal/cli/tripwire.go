package cli

import (
	"fmt"

	"github.com/apocas/opencode-sandbox/internal/ui"
)

func times(n int) string { return ui.Times(n) }

func (x *cli) tripwire(args []string) (int, error) {
	clear := false
	var names []string
	for _, a := range args {
		switch a {
		case "--clear":
			clear = true
		default:
			names = append(names, a)
		}
	}
	if len(names) != 1 {
		return 0, usagef("tripwire needs one sandbox name (see: opencode-sandbox ls)")
	}
	name := names[0]
	if clear {
		if err := x.c.ClearCatches(name); err != nil {
			return 0, err
		}
		x.done(fmt.Sprintf("forgot what sandbox '%s''s tripwire caught", name))
		return 0, nil
	}
	tw, err := x.c.Tripwire(name)
	if err != nil {
		return 0, err
	}
	if tw.Mode == "" || tw.Mode == "off" {
		fmt.Printf("sandbox '%s' has no tripwire: it was made before 0.16.0, with --tripwire off, or with its API keys inside\n", name)
		return 0, nil
	}
	dim := x.t.Dim.Render
	fmt.Printf("sandbox '%s' has decoy credentials in its home, which nothing real uses:\n", name)
	w := 0
	for _, d := range tw.Decoys {
		w = max(w, len(d.File()))
	}
	for _, d := range tw.Decoys {
		x.out(fmt.Sprintf("  %-*s  %s", w, d.File(), dim(d.About)))
	}
	then := "the request is refused and you're told"
	if tw.Mode == "stop" {
		then += ", and the sandbox is stopped"
	}
	x.out(dim("When one of them leaves the sandbox through its gateway, " + then + "."))
	if len(tw.Catches) == 0 {
		fmt.Println("\nnothing was caught")
		return 0, nil
	}
	fmt.Printf("\ncaught %s:\n", times(len(tw.Catches)))
	for _, c := range tw.Catches {
		form := ""
		if c.Form != "as it is" {
			form = " (" + c.Form + ")"
		}
		x.out(fmt.Sprintf("  %s  %s%s in %s", dim(ui.Ago(c.Time)), c.File, form, c.Where))
	}
	x.out(dim("\nSomething in the sandbox read those files: an agent hunting for credentials, or one that had a reason to. Forget these with: opencode-sandbox tripwire " + name + " --clear"))
	return 0, nil
}
