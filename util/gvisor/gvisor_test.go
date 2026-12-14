package gvisor

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fumin/jiami/util"
)

func TestSandbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// Create sandbox and terminals.
	pid := runSandbox(ctx, t)
	term0 := execTerminal(ctx, pid)
	term1 := execTerminal(ctx, pid)

	// term0 writes.
	if _, err := io.WriteString(term0.stdin, "echo foo > /tmp/bar\n"); err != nil {
		t.Fatalf("%+v", err)
	}
	if err := term0.Close(); err != nil {
		t.Fatalf("%+v %s", err, term0.stderr.String())
	}

	// term1 reads what term0 writes.
	if _, err := io.WriteString(term1.stdin, "cat /tmp/bar\n"); err != nil {
		t.Fatalf("%+v", err)
	}
	if err := term1.Close(); err != nil {
		t.Fatalf("%+v %s", err, term1.stderr.String())
	}

	if got := term1.stdout.String(); got != "foo\n" {
		t.Errorf("got %q, want %q, stderr %q", got, "foo\n", term1.stderr.String())
	}
}

func TestSandboxCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pid := runSandbox(ctx, t)
	term := execTerminal(context.Background(), pid)

	const stopTimeout = 10 * time.Second

	// Check that sandbox is closed by ctx.
	cancel()
	exitCtx, exitCancel := context.WithTimeout(context.Background(), stopTimeout)
	defer exitCancel()
	if err := <-util.PidExitChan(exitCtx, pid); err != nil {
		t.Fatalf("sandbox still running after ctx is done: %+v", err)
	}

	// Check that Exec is stopped when sandbox closes.
	select {
	case <-term.done:
	case <-time.After(stopTimeout):
		t.Fatalf("shell still running after sandbox stopped")
	}
}

func TestSandboxExecBash(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pid := runSandbox(ctx, t)

	tests := []struct {
		args []string
		want string
	}{
		// Arguments are passed as is, even those that look like flags.
		{args: []string{"/usr/bin/printf", "%s|", "a b", "-c", "--root", "'\"$HOME"}, want: `a b|-c|--root|'"$HOME|`},
		// Commands are looked up in PATH.
		{args: []string{"echo", "foo"}, want: "foo\n"},
	}
	for _, test := range tests {
		var stdout, stderr strings.Builder
		if err := Exec(ctx, pid, test.args, nil, &stdout, &stderr, nil); err != nil {
			t.Fatalf("%+v %q", err, stderr.String())
		}
		if got := stdout.String(); got != test.want {
			t.Errorf("%q: got %q, want %q", test.args, got, test.want)
		}
	}

	// A failing command returns its exit status.
	err := Exec(ctx, pid, []string{"/bin/sh", "-c", "exit 3"}, nil, io.Discard, io.Discard, nil)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Errorf("got %+v, want exit status 3", err)
	}
}

func TestSandboxExecCancelEarly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pid := runSandbox(ctx, t)

	for i, d := range []int{1, 2, 5, 10, 15, 20, 25, 30, 40, 60} {
		start := time.Now()
		err := func() error {
			// execCtx timeout almost immediately.
			execCtx, execCancel := context.WithTimeout(ctx, time.Duration(d)*time.Millisecond)
			defer execCancel()
			return Exec(execCtx, pid, []string{"sleep", strconv.Itoa(1000 + i)}, nil, io.Discard, io.Discard, nil)
		}()

		// Check that we got an error, and we did not hang.
		if err == nil {
			t.Errorf("cancel after %dms: no error", d)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("cancel after %dms: Exec took %v", d, took)
		}
	}
	if p := sandboxProcs(ctx, t, pid); strings.Contains(p, "sleep 10") {
		t.Errorf("cancelled commands still running:\n%s", p)
	}
}

func TestSandboxExecCancelKill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pid := runSandbox(ctx, t)

	start := time.Now()
	script := "sleep 2001 & " +
		"trap '' HUP INT TERM; " + // ignore SIGHUP, SIGINT and SIGTERM
		"while :; do sleep 0.1; done"
	err := func() error {
		execCtx, execCancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer execCancel()
		return Exec(execCtx, pid, []string{"/bin/sh", "-c", script}, nil, io.Discard, io.Discard, nil)
	}()
	// Check that we got an error, and we did not hang.
	if err == nil {
		t.Errorf("should get error")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Exec took %v", took)
	}

	// Check that the shell is killed, but its child process continues running.
	p := sandboxProcs(ctx, t, pid)
	if strings.Contains(p, "/bin/sh") {
		t.Errorf("cancelled command still running:\n%s", p)
	}
	if !strings.Contains(p, "sleep 2001") {
		t.Errorf("process started by the command killed:\n%s", p)
	}
}

func TestSandboxExecRunscKilled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pid := runSandbox(ctx, t)

	done := make(chan error, 1)
	go func() {
		done <- Exec(ctx, pid, []string{"sleep", "4001"}, nil, io.Discard, io.Discard, nil)
	}()

	// Get the host pid of runsc, and the sandbox pid of sleep.
	var runscPid, sleepPid int
	for start := time.Now(); (runscPid == 0 || sleepPid == 0) && time.Since(start) < 5*time.Second; {
		out, _ := exec.Command("pgrep", "-n", "-f", "^"+runscBin+" .* sleep 4001$").Output()
		runscPid, _ = strconv.Atoi(strings.TrimSpace(string(out)))
		var sout strings.Builder
		Exec(ctx, pid, []string{"pgrep", "-x", "-f", "sleep 4001"}, nil, &sout, io.Discard, nil)
		sleepPid, _ = strconv.Atoi(strings.TrimSpace(sout.String()))
		time.Sleep(200 * time.Millisecond)
	}
	if runscPid == 0 || sleepPid == 0 {
		t.Fatalf("processes not found %d %d", runscPid, sleepPid)
	}

	// Kill runsc, and check that Exec returns quickly.
	if err := syscall.Kill(runscPid, syscall.SIGKILL); err != nil {
		t.Fatalf("%+v", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Errorf("should get error")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Exec still running after runsc was killed")
	}

	// Check that process inside gVisor is killed as well.
	var out strings.Builder
	Exec(ctx, pid, []string{"ps", "-o", "args=", "-p", strconv.Itoa(sleepPid)}, nil, &out, &out, nil)
	if p := strings.TrimSpace(out.String()); p != "" {
		t.Errorf("command still running after runsc was killed: pid %d: %s", sleepPid, p)
	}
}

func TestMain(m *testing.M) {
	flag.Parse()
	log.SetFlags(log.Lmicroseconds | log.Llongfile | log.LstdFlags)

	m.Run()
}

func defaultConfig() Config {
	root, err := filepath.Abs(filepath.Join("..", "..", "..", "data", "ubuntu-24.04"))
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	return DefaultConfig(root)
}

func runSandbox(ctx context.Context, t *testing.T) int {
	dir := filepath.Join(t.TempDir(), util.RandStr())

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var runErr error
	started := make(chan struct{})
	go func() {
		runErr = Run(runCtx, dir, defaultConfig(), func() { close(started) })
		cancel()
		close(done)
	}()
	// Stop the sandbox when the test finishes, and report the error from Run.
	t.Cleanup(func() {
		cancel()
		<-done
		if runErr != nil {
			t.Errorf("%+v", runErr)
		}
	})
	select {
	case <-started:
	case <-done:
		t.Fatalf("sandbox exited before starting: %+v", runErr)
	}

	pid, err := runscPid(dir)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	return pid
}

// runscPid returns the host PID of runsc.
func runscPid(dir string) (int, error) {
	pattern := "^" + regexp.QuoteMeta(runscBin) + " .* run --bundle " +
		regexp.QuoteMeta(filepath.Join(dir, "bundle")+" "+filepath.Base(dir)) + "$"
	out, err := exec.Command("pgrep", "-f", pattern).Output()
	if err != nil {
		return -1, fmt.Errorf("runsc for %s not found: %w", dir, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return -1, fmt.Errorf("pgrep %q: %w", out, err)
	}
	return pid, nil
}

type terminal struct {
	stdin  *io.PipeWriter
	stdout bytes.Buffer
	stderr bytes.Buffer
	done   chan error
}

func execTerminal(ctx context.Context, pid int) *terminal {
	stdinR, stdinW := io.Pipe()
	t := &terminal{stdin: stdinW, done: make(chan error, 1)}
	go func() {
		t.done <- Exec(ctx, pid, []string{"/bin/bash"}, stdinR, &t.stdout, &t.stderr, nil)
	}()
	return t
}

func (t *terminal) Close() error {
	t.stdin.Close()
	return <-t.done
}

// sandboxProcs returns the command lines of the processes running in runsc.
func sandboxProcs(ctx context.Context, t *testing.T, pid int) string {
	t.Helper()
	var out strings.Builder
	if err := Exec(ctx, pid, []string{"ps", "-eo", "args"}, nil, &out, &out, nil); err != nil {
		t.Fatalf("%+v %s", err, out.String())
	}
	return out.String()
}
