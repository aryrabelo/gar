package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	blockedSend  = `echo '{"error":{"kind":"blocked","message":"t-pede is blocked (waiting)"}}' >&2; exit 9`
	notFoundSend = `echo '{"error":{"kind":"not_found","message":"no terminal"}}' >&2; exit 3`
	agentThere   = `{"state":"live","labels":{"revive.session":"s1","revive.agent":"omp"},"foreground":{"pid":7,"name":"omp","argv":["omp"]}}`
)

// scriptHC puts an hc on PATH that logs send calls, runs the send snippet for
// them and answers hc get with get.
func scriptHC(t *testing.T, get, send string) (dir string, env []string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "get.json"), []byte(get), 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nD=%s\ncase $1 in\nget) cat $D/get.json;;\nsend) echo \"$*\" >> $D/hc.log\n%s;;\nesac\n", dir, send)
	if err := os.WriteFile(filepath.Join(dir, "hc"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	path := dir + ":" + os.Getenv("PATH")
	t.Setenv("PATH", path) // for deliver called in-process
	return dir, []string{"PATH=" + path, "HC_TERMINAL_ID=t-teste"}
}

func sends(dir string) int { return strings.Count(readLog(dir, "hc"), "send ") }

// finishedCase stores a done case asked by session s1 in t-pede.
func finishedCase(t *testing.T) (Store, *Run) {
	t.Helper()
	st := Store{Home: t.TempDir()}
	if err := st.Init(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := &Run{Status: StatusDone, FinishedAt: &now, NotifyTerminal: "t-pede",
		Asker: &Asker{Session: "s1", Agent: "omp", PID: 7}, Steps: []Step{{Cmd: "true", Status: StatusDone}}}
	if err := st.Create(r); err != nil {
		t.Fatal(err)
	}
	return st, r
}

func loadCase(t *testing.T, st Store, id int) *Run {
	t.Helper()
	r, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// startDeliver runs deliver in the background and returns once it waits on the blocked terminal.
func startDeliver(t *testing.T, st Store, r *Run, limit time.Duration) (done chan struct{}) {
	t.Helper()
	done = make(chan struct{})
	go func() { deliver(st, r.ID, *r.FinishedAt, 300*time.Millisecond, limit); close(done) }()
	waitFor(t, "aviso esperando", func() bool {
		n := loadCase(t, st, r.ID).Notice
		return n != nil && n.Status == NoticeWaiting && strings.Contains(n.Reason, "blocked")
	}, func() string { return "" })
	return done
}

func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deliver não terminou")
	}
}

// Blocked twice, then free: gar run leaves at once and the notice lands exactly once.
func TestNoticeWaitsForBlockedTerminal(t *testing.T) {
	home := t.TempDir()
	dir, env := scriptHC(t, agentThere, `[ $(wc -l < $D/hc.log) -le 2 ] && { `+blockedSend+`; }; echo entregue >> $D/ok.log`)
	if out, code := garIn(t, home, env, "add", "--why", "teste", "--notify", "t-pede", "--", "exit 3"); code != 0 {
		t.Fatalf("add exit %d: %s", code, out)
	}
	if a := showCase(t, home, firstID).Asker; a == nil || *a != (Asker{Session: "s1", Agent: "omp", PID: 7}) {
		t.Fatalf("notify_asker %+v", a)
	}

	run, _, screen := startRunEnv(t, home, env, strconv.Itoa(firstID), "--yes")
	if code := exitOf(t, run.Wait()); code != 3 {
		t.Fatalf("exit %d; tela: %q", code, screen())
	}
	if readLog(dir, "ok") != "" {
		t.Fatal("gar run esperou o aviso")
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		r := showCase(t, home, firstID)
		if r.Status != StatusFailed {
			t.Fatalf("o aviso mudou o status para %s", r.Status)
		}
		if r.Notice != nil && r.Notice.Status == NoticeDelivered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("aviso não entregue: %+v; hc: %q", r.Notice, readLog(dir, "hc"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := readLog(dir, "ok"); got != "entregue\n" || sends(dir) != 3 {
		t.Fatalf("entregas %q em %d tentativas", got, sends(dir))
	}
	if strings.Contains(readLog(dir, "hc"), "--force") {
		t.Fatal("hc send --force")
	}
	if out, _ := gar(t, home, "show", strconv.Itoa(firstID)); !strings.Contains(out, "aviso: entregue a t-pede") {
		t.Fatalf("gar show sem o aviso: %s", out)
	}
}

func TestNoticeOtherErrorEnds(t *testing.T) {
	dir, _ := scriptHC(t, agentThere, notFoundSend)
	st, r := finishedCase(t)
	deliver(st, r.ID, *r.FinishedAt, time.Millisecond, 10*time.Second)
	n := loadCase(t, st, r.ID).Notice
	if sends(dir) != 1 || n == nil || n.Status != NoticeFailed || !strings.Contains(n.Reason, "not_found") {
		t.Fatalf("%d envios, aviso %+v", sends(dir), n)
	}
}

func TestNoticeStaleAfterAgain(t *testing.T) {
	dir, _ := scriptHC(t, agentThere, blockedSend)
	st, r := finishedCase(t)
	done := startDeliver(t, st, r, 10*time.Second)
	if _, err := st.Update(r.ID, func(r *Run) error {
		if err := r.Reset(); err != nil {
			return err
		}
		return r.SetStatus(StatusRunning)
	}); err != nil {
		t.Fatal(err)
	}
	before := sends(dir)
	waitDone(t, done)
	got := loadCase(t, st, r.ID)
	// One attempt may already have been past its check when the case was reset.
	if sends(dir) > before+1 || got.Status != StatusRunning || got.Notice != nil {
		t.Fatalf("aviso velho: %d envios (eram %d), status %s, aviso %+v", sends(dir), before, got.Status, got.Notice)
	}
	// Even once it finished again, the notice of the old outcome stays out.
	now := time.Now()
	if _, err := st.Update(r.ID, func(r *Run) error { r.FinishedAt = &now; return r.SetStatus(StatusFailed) }); err != nil {
		t.Fatal(err)
	}
	before = sends(dir)
	deliver(st, r.ID, *r.FinishedAt, time.Millisecond, time.Second)
	if sends(dir) != before || loadCase(t, st, r.ID).Notice != nil {
		t.Fatal("aviso do desfecho antigo enviado")
	}
}

func TestNoticeStopsWhenAskerLeft(t *testing.T) {
	for name, get := range map[string]string{
		"outra sessão": strings.Replace(agentThere, `"s1"`, `"s2"`, 1),
		"shell":        `{"state":"live","labels":{"revive.session":"s1","revive.agent":"omp"},"status":{"app":"omp"},"foreground":{"pid":9,"name":"zsh","argv":["/bin/zsh","-li"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			// Only the first send is refused: any later one would be typed.
			dir, _ := scriptHC(t, get, `[ $(wc -l < $D/hc.log) -gt 1 ] || { `+blockedSend+`; }`)
			st, r := finishedCase(t)
			deliver(st, r.ID, *r.FinishedAt, time.Millisecond, 10*time.Second)
			n := loadCase(t, st, r.ID).Notice
			if sends(dir) != 1 || n == nil || n.Status != NoticeFailed {
				t.Fatalf("%d envios, aviso %+v", sends(dir), n)
			}
		})
	}
}

func TestNoticeGivesUpAtLimit(t *testing.T) {
	scriptHC(t, agentThere, blockedSend)
	st, r := finishedCase(t)
	waitDone(t, startDeliver(t, st, r, 2*time.Second))
	if n := loadCase(t, st, r.ID).Notice; n.Status != NoticeFailed || !strings.Contains(n.Reason, "desisti") {
		t.Fatalf("aviso %+v", n)
	}
}

func TestWhoIsThere(t *testing.T) {
	term := func(session, app string, pid int, argv ...string) *hcTerminal {
		h := &hcTerminal{State: "live", Labels: map[string]string{"revive.session": session}}
		h.Status = &struct{ App string }{app}
		h.Foreground = &struct {
			Pid  int
			Name string
			Argv []string
		}{pid, filepath.Base(argv[0]), argv}
		return h
	}
	omp := &Asker{Session: "s1", Agent: "omp", PID: 7}
	for _, c := range []struct {
		name string
		a    *Asker
		t    *hcTerminal
		want presence
	}{
		{"mesma sessão", omp, term("s1", "omp", 7, "omp"), here},
		{"sessão retomada, outro pid", omp, term("s1", "omp", 8, "omp"), here},
		{"editor na frente", omp, term("s1", "omp", 8, "vim", "x"), unknown},
		{"sem label, mesmo pid", &Asker{PID: 7}, term("", "", 7, "codex"), here},
		{"sem label, outro pid", &Asker{PID: 7}, term("", "", 8, "codex"), gone},
		{"caso antigo, agente", nil, term("", "omp", 8, "omp"), here},
		{"caso antigo, shell", nil, term("", "omp", 8, "-zsh"), gone},
		{"caso antigo, status de um agente que saiu", nil, term("", "omp", 8, "vim", "x"), unknown},
		{"terminal encerrado", omp, &hcTerminal{State: "exited"}, gone},
	} {
		if got := whoIsThere(c.a, c.t); got != c.want {
			t.Errorf("%s: %d, quer %d", c.name, got, c.want)
		}
	}
}
