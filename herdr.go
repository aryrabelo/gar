package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// herdrDialog reports whether gar run is the picker the gar-run mod shows in a
// Herdr desktop dialog. HC_TERMINAL_ID alone is not enough: a bora pane inside a
// Herdr terminal inherits it and would mark the outer terminal.
func herdrDialog() bool { return os.Getenv("GAR_HERDR_DIALOG") == "1" }

// quietRun runs name with a short timeout, detached from the picker's TTY.
func quietRun(name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Run() // nil stdio: /dev/null
}

// hideDialog closes the top Herdr dialog; the hc terminal running the picker stays alive.
func hideDialog() error {
	bin, err := exec.LookPath("herdr-app")
	if err != nil {
		bin = filepath.Join(os.Getenv("HOME"), ".local", "bin", "herdr-app")
	}
	return quietRun(bin, "do", "overlay.close")
}

// labelCase tags this hc terminal with the case it runs, so gar-run and gar-panel
// find it. Best effort: errors are ignored.
func labelCase(id int) {
	if t := os.Getenv("HC_TERMINAL_ID"); t != "" {
		_ = quietRun("hc", "label", t, "gar.case="+strconv.Itoa(id))
	}
}

// notifyDone tells the terminal that asked for a finished case how it ended.
// Skipped when nobody asked or when the asker ran it (the output is already in
// that conversation). hc send waits for a person's draft, so it runs detached
// and gar never waits on it; errors are ignored.
func notifyDone(r *Run) {
	t := r.NotifyTerminal
	if t == "" || t == os.Getenv("HC_TERMINAL_ID") {
		return
	}
	c := exec.Command("hc", "send", t, doneMessage(r)) // nil stdio: /dev/null
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if c.Start() == nil {
		_ = c.Process.Release()
	}
}

func doneMessage(r *Run) string {
	what := r.Status
	for i, s := range r.Steps {
		if s.Status != StatusFailed || s.ExitCode == nil {
			continue
		}
		what += fmt.Sprintf(" (passo %d exit %d", i+1, *s.ExitCode)
		if s.Reason != "" {
			what += ": " + s.Reason
		}
		what += ")"
		break
	}
	return fmt.Sprintf("gar: caso %d %s. Leia: gar show %d --json", r.ID, what, r.ID)
}
