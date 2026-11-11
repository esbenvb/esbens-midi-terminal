//go:build unix

package main

import (
	"bufio"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What this process inherited, read before any test can change it (nothing here
// ever calls signal.Ignore or signal.Reset on the test process: they cannot be
// undone). A child cannot get back a signal that was ignored on entry, and a POSIX
// shell cannot un-ignore one either, so a test that needs a child with a signal at
// its default is skipped when this run began without it: under nohup, or as a
// background job of a non-interactive shell (SIGINT is then ignored).
var ignoredAtStart = map[os.Signal]bool{
	syscall.SIGHUP:  signal.Ignored(syscall.SIGHUP),
	syscall.SIGINT:  signal.Ignored(syscall.SIGINT),
	syscall.SIGTERM: signal.Ignored(syscall.SIGTERM),
}

func skipIfIgnoredAtStart(t *testing.T, sigs ...os.Signal) {
	t.Helper()
	for _, s := range sigs {
		if ignoredAtStart[s] {
			t.Skipf("%v was ignored when this test run started (nohup, or a background job of a non-interactive shell), "+
				"and a child process cannot get it back at its default; run the tests from a foreground shell to cover this", s)
		}
	}
}

// The real thing, in a child process: a shutdown that hangs must not leave the
// user without a way out. Before the fix, every Ctrl-C after the first was
// swallowed by the still-installed handler.
func TestSecondInterruptEndsAShutdownThatHangs(t *testing.T) {
	if os.Getenv("EMMTERM_SIGNAL_CHILD") != "1" {
		skipIfIgnoredAtStart(t, syscall.SIGINT)
	}
	if os.Getenv("EMMTERM_SIGNAL_CHILD") == "1" {
		ctx, stop := interruptContext(newLogger(os.Stderr, slog.LevelInfo))
		defer stop()
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("shutting down")
		time.Sleep(time.Minute) // a driver that will not let go
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestSecondInterruptEndsAShutdownThatHangs$")
	cmd.Env = append(os.Environ(), "EMMTERM_SIGNAL_CHILD=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill() })

	lines := bufio.NewScanner(out)
	want := func(line string) {
		t.Helper()
		got := make(chan bool, 1)
		go func() {
			for lines.Scan() {
				if strings.TrimSpace(lines.Text()) == line {
					got <- true
					return
				}
			}
			got <- false
		}()
		select {
		case ok := <-got:
			if !ok {
				t.Fatalf("the child ended before printing %q", line)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the child did not print %q", line)
		}
	}

	want("ready")
	cmd.Process.Signal(syscall.SIGINT)
	want("shutting down")
	select {
	case err := <-waited:
		t.Fatalf("the child ended after one Ctrl-C although its shutdown hangs: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	cmd.Process.Signal(syscall.SIGINT)
	select {
	case err := <-waited:
		if err == nil {
			t.Error("the child exited normally; it should have been killed by the second signal")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a second Ctrl-C did not end the process")
	}
}

// A child that runs interruptContext, prints what happens to it, and exits 0 once
// its context has ended. How it was started is up to the test. SIGUSR1 only makes
// it say so: a test that wants to know that an earlier signal has been dealt with
// (and did not kill the child) sends one after it; signals reach a process in order,
// and the lowest number first when several are pending.
func signalChild() {
	ctx, stop := interruptContext(newLogger(os.Stderr, slog.LevelInfo))
	defer stop()
	usr := make(chan os.Signal, 1)
	signal.Notify(usr, syscall.SIGUSR1)
	go func() {
		for range usr {
			fmt.Println("usr1")
		}
	}()
	fmt.Println("ready")
	<-ctx.Done()
	fmt.Println("shutting down")
}

// childLines starts cmd and returns a way to wait for its stdout lines and for its end.
func childLines(t *testing.T, cmd *exec.Cmd) (want func(line string), waited <-chan error) {
	t.Helper()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w := make(chan error, 1)
	go func() { w <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill() })
	lines := bufio.NewScanner(out)
	return func(line string) {
		t.Helper()
		got := make(chan bool, 1)
		go func() {
			for lines.Scan() {
				if strings.TrimSpace(lines.Text()) == line {
					got <- true
					return
				}
			}
			got <- false
		}()
		select {
		case ok := <-got:
			if !ok {
				t.Fatalf("the child ended before printing %q", line)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the child did not print %q", line)
		}
	}, w
}

// Closing the terminal (or a dropped ssh session) sends SIGHUP. By default that
// kills the process on the spot: no shutdown, no BY to the endpoints, which then
// hold the session until their silence timeout. It must take the polite path.
func TestSighupShutsDownLikeCtrlC(t *testing.T) {
	if os.Getenv("EMMTERM_SIGNAL_CHILD") == "hup" {
		signalChild()
		return
	}
	skipIfIgnoredAtStart(t, syscall.SIGHUP)
	cmd := exec.Command(os.Args[0], "-test.run=^TestSighupShutsDownLikeCtrlC$")
	cmd.Env = append(os.Environ(), "EMMTERM_SIGNAL_CHILD=hup")
	want, waited := childLines(t, cmd)
	want("ready")
	cmd.Process.Signal(syscall.SIGHUP)
	want("shutting down")
	select {
	case err := <-waited:
		if err != nil {
			t.Errorf("the child ended with %v, want a clean exit after SIGHUP", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the child did not end after SIGHUP")
	}
}

// A closing terminal delivers SIGHUP twice, once from the tty and once from a shell
// that forwards its own hangup to its jobs (zsh, a millisecond later). The first
// begins the shutdown; the second used to find the handler already given back,
// take SIGHUP's default and end the process in the middle of it. SIGTERM must
// still end a shutdown that hangs. The child is told apart from a death by SIGHUP
// without any waiting: SIGUSR1, sent after the second hangup and caught by the
// child, can only arrive once a hangup that comes first has been dealt with.
func TestSecondSighupDoesNotEndTheShutdownButSigtermDoes(t *testing.T) {
	if os.Getenv("EMMTERM_SIGNAL_CHILD") == "hup2" {
		ctx, stop := interruptContext(newLogger(os.Stderr, slog.LevelInfo))
		defer stop()
		usr := make(chan os.Signal, 1)
		signal.Notify(usr, syscall.SIGUSR1)
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("shutting down")
		<-usr
		fmt.Println("survived")
		time.Sleep(time.Minute) // a driver that will not let go
		return
	}
	skipIfIgnoredAtStart(t, syscall.SIGHUP, syscall.SIGTERM)
	cmd := exec.Command(os.Args[0], "-test.run=^TestSecondSighupDoesNotEndTheShutdownButSigtermDoes$")
	cmd.Env = append(os.Environ(), "EMMTERM_SIGNAL_CHILD=hup2")
	want, waited := childLines(t, cmd)
	want("ready")
	cmd.Process.Signal(syscall.SIGHUP)
	want("shutting down")
	cmd.Process.Signal(syscall.SIGHUP) // the shell's
	cmd.Process.Signal(syscall.SIGUSR1)
	want("survived")

	cmd.Process.Signal(syscall.SIGTERM) // and a hung shutdown can still be ended
	select {
	case err := <-waited:
		if err == nil {
			t.Error("the child exited normally; it should have been killed by SIGTERM")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SIGTERM did not end a shutdown that hangs")
	}
}

// "nohup emmterm run &" starts with SIGHUP ignored, and must stay immune:
// signal.Notify would switch the ignoring off.
func TestSighupIgnoredAtStartStaysIgnored(t *testing.T) {
	if os.Getenv("EMMTERM_SIGNAL_CHILD") == "nohup" {
		signalChild()
		return
	}
	cmd := exec.Command("/bin/sh", "-c", `trap "" HUP; exec "$0" "$@"`, os.Args[0], "-test.run=^TestSighupIgnoredAtStartStaysIgnored$")
	cmd.Env = append(os.Environ(), "EMMTERM_SIGNAL_CHILD=nohup")
	want, waited := childLines(t, cmd)
	want("ready")
	cmd.Process.Signal(syscall.SIGHUP)
	cmd.Process.Signal(syscall.SIGUSR1)
	want("usr1") // the hangup came first, and the child is still there to say so
	select {
	case err := <-waited:
		t.Fatalf("the child ended after SIGHUP although it was started ignoring it: %v", err)
	default:
	}
	cmd.Process.Signal(syscall.SIGINT) // it still shuts down for Ctrl-C
	want("shutting down")
	select {
	case err := <-waited:
		if err != nil {
			t.Errorf("the child ended with %v after Ctrl-C", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the child did not end after Ctrl-C")
	}
}
