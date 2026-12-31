package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	noticeEvery = 3 * time.Second
	noticeLimit = 12 * time.Hour

	NoticeWaiting   = "waiting"
	NoticeDelivered = "delivered"
	NoticeFailed    = "failed"

	// cmdNotify is the internal subcommand notifyDone starts detached.
	cmdNotify = "__notify"
)

// Notice is what became of the message telling NotifyTerminal the case ended.
type Notice struct {
	Status string    `json:"status"`
	Reason string    `json:"reason,omitempty"`
	PID    int       `json:"pid"` // process delivering it
	At     time.Time `json:"at"`  // when it got this status
}

func (n *Notice) text(terminal string) string {
	at := n.At.Format("01-02 15:04:05")
	s := fmt.Sprintf("não entregue a %s em %s", terminal, at)
	switch {
	case n.Status == NoticeDelivered:
		s = fmt.Sprintf("entregue a %s em %s", terminal, at)
	case n.Status == NoticeWaiting && runnerAlive(n.PID):
		s = fmt.Sprintf("esperando %s desde %s", terminal, at)
	case n.Status == NoticeWaiting:
		s = fmt.Sprintf("não entregue a %s: o processo que esperava (pid %d) morreu", terminal, n.PID)
	}
	if n.Reason != "" {
		s += " (" + n.Reason + ")"
	}
	return s
}

// Asker identifies the session that was in NotifyTerminal at gar add time.
type Asker struct {
	Session string `json:"session,omitempty"` // label revive.session
	Agent   string `json:"agent,omitempty"`   // label revive.agent
	PID     int    `json:"pid,omitempty"`     // foreground program
}

// hcTerminal is the part of hc get --json used here.
type hcTerminal struct {
	State      string
	Labels     map[string]string
	Status     *struct{ App string }
	Foreground *struct {
		Pid  int
		Name string
		Argv []string
	}
}

// hcError is a refusal by hc: Kind is its JSON error.kind ("blocked", "not_found"...).
type hcError struct{ Kind, Message string }

func (e *hcError) Error() string { return e.Message }

// runHC runs hc and turns a failure into *hcError.
func runHC(ctx context.Context, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, "hc", args...).CombinedOutput()
	if err == nil {
		return out, nil
	}
	var body struct{ Error hcError }
	if json.Unmarshal(out, &body) == nil && body.Error.Kind != "" {
		return nil, &hcError{body.Error.Kind, body.Error.Kind + ": " + body.Error.Message}
	}
	e := &hcError{Message: "hc " + args[0] + ": " + err.Error()}
	if s := shorten(string(out), 200); s != "" {
		e.Message += ": " + s
	}
	var ee *exec.ExitError
	if args[0] == "send" && errors.As(err, &ee) && ee.ExitCode() == 9 {
		e.Kind = "blocked"
	}
	return nil, e
}

func isKind(err error, kind string) bool {
	var e *hcError
	return errors.As(err, &e) && e.Kind == kind
}

func getTerminal(t string) (*hcTerminal, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := runHC(ctx, "get", t, "--json")
	if err != nil {
		return nil, err
	}
	var term hcTerminal
	if err := json.Unmarshal(out, &term); err != nil {
		return nil, fmt.Errorf("hc get: %w", err)
	}
	return &term, nil
}

// askerIn reads who is in terminal t now; nil when hc does not say.
func askerIn(t string) *Asker {
	term, err := getTerminal(t)
	if err != nil {
		return nil
	}
	a := &Asker{Session: term.Labels["revive.session"], Agent: term.Labels["revive.agent"]}
	if term.Foreground != nil {
		a.PID = term.Foreground.Pid
	}
	if a.Session == "" && a.PID == 0 {
		return nil
	}
	return a
}

type presence int

const (
	unknown presence = iota // no foreground known, or another program in front of the same session
	here
	gone
)

// promptShell reports a shell sitting at its prompt (zsh -li), not one running a script or -c.
func promptShell(argv []string) bool {
	if len(argv) == 0 || !slices.Contains([]string{"zsh", "bash", "sh", "fish", "nu", "dash"},
		strings.TrimPrefix(filepath.Base(argv[0]), "-")) {
		return false
	}
	for _, a := range argv[1:] {
		if !strings.HasPrefix(a, "-") || (!strings.HasPrefix(a, "--") && strings.Contains(a, "c")) {
			return false
		}
	}
	return true
}

// whoIsThere tells whether the session that asked is still in the terminal
// (same rule as pr-watch's WhoIsThere). Labels and status outlive a killed
// agent, so they only count with the agent in the foreground.
func whoIsThere(a *Asker, t *hcTerminal) presence {
	if t.State != "live" {
		return gone
	}
	fg := t.Foreground
	if fg == nil {
		return unknown
	}
	if promptShell(fg.Argv) {
		return gone // the text would run as a command
	}
	inFront := func(app string) bool {
		return app != "" && (fg.Name == app || (len(fg.Argv) > 0 && filepath.Base(fg.Argv[0]) == app))
	}
	if a == nil { // older case, or hc was silent at add time: any agent in front will do
		if t.Status != nil && inFront(t.Status.App) {
			return here
		}
		return unknown
	}
	samePID := a.PID != 0 && fg.Pid == a.PID
	now := t.Labels["revive.session"]
	switch {
	case a.Session == "" || now == "":
		if samePID {
			return here
		}
		return gone
	case now != a.Session:
		return gone
	case samePID || inFront(a.Agent):
		return here
	}
	return unknown
}

// notifyDone tells the terminal that asked for a finished case how it ended.
// Skipped when nobody asked or when the asker ran it (the output is already in
// that conversation). Delivery can take hours (a person's draft, a blocked
// terminal), so a detached gar does it, in its own session to outlive this terminal.
func notifyDone(st Store, r *Run) {
	t := r.NotifyTerminal
	if t == "" || t == os.Getenv("HC_TERMINAL_ID") || r.FinishedAt == nil {
		return
	}
	exe, err := os.Executable()
	if err == nil {
		c := exec.Command(exe, cmdNotify, strconv.Itoa(r.ID), r.FinishedAt.Format(time.RFC3339Nano)) // nil stdio: /dev/null
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err = c.Start(); err == nil {
			_ = c.Process.Release()
			return
		}
	}
	_ = setNotice(st, r.ID, *r.FinishedAt, NoticeFailed, err.Error())
}

func runNotify(st Store, args []string) int {
	if len(args) != 2 {
		return exitUsage
	}
	id, err := strconv.Atoi(args[0])
	if err != nil {
		return exitUsage
	}
	finished, err := time.Parse(time.RFC3339Nano, args[1])
	if err != nil {
		return exitUsage
	}
	deliver(st, id, finished, noticeEvery, noticeLimit)
	return 0
}

// sameOutcome reports whether the case still has the outcome reached at
// finished, i.e. gar run --again did not take it meanwhile.
func sameOutcome(r *Run, finished time.Time) bool {
	return r.Terminal() && r.FinishedAt != nil && r.FinishedAt.Equal(finished)
}

// setNotice records the notice in the stored case, only while it still has the
// outcome the notice is about, so it never undoes a gar run --again.
func setNotice(st Store, id int, finished time.Time, status, reason string) error {
	_, err := st.Update(id, func(r *Run) error {
		if !sameOutcome(r, finished) {
			return errUnchanged
		}
		r.Notice = &Notice{Status: status, Reason: reason, PID: os.Getpid(), At: time.Now()}
		return nil
	})
	return err
}

// deliver sends the notice about the outcome of case id reached at finished. A
// blocked terminal (its program shows a dialog the text would answer) is tried
// again every `every` until limit; any other refusal ends it.
func deliver(st Store, id int, finished time.Time, every, limit time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	record := func(status, reason string) { _ = setNotice(st, id, finished, status, reason) }
	record(NoticeWaiting, "")
	reason := ""
	for first := true; ; first = false {
		r, err := st.Load(id)
		if err != nil || !sameOutcome(r, finished) {
			return
		}
		why := ""
		if !first {
			term, err := getTerminal(r.NotifyTerminal)
			switch {
			case isKind(err, "not_found"):
				record(NoticeFailed, err.Error())
				return
			case err != nil:
				why = err.Error()
			default:
				switch whoIsThere(r.Asker, term) {
				case gone:
					record(NoticeFailed, "a sessão que pediu saiu do terminal")
					return
				case unknown:
					why = "não sei se a sessão que pediu ainda está no terminal"
				}
			}
		}
		if why == "" {
			// Never --force: it would type into the dialog and could pick an option.
			_, err := runHC(ctx, "send", r.NotifyTerminal, doneMessage(r))
			if err == nil {
				record(NoticeDelivered, "")
				return
			}
			why = err.Error()
			if !isKind(err, "blocked") && ctx.Err() == nil {
				record(NoticeFailed, why)
				return
			}
		}
		if why != reason {
			reason = why
			record(NoticeWaiting, why)
		}
		select {
		case <-ctx.Done():
			record(NoticeFailed, fmt.Sprintf("desisti depois de %s; %s", limit, reason))
			return
		case <-time.After(every):
		}
	}
}
