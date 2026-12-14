package gvisor

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pkg/errors"
)

func Exec(ctx context.Context, runscPid int, args []string, stdin io.Reader, stdout, stderr io.Writer, attr *syscall.SysProcAttr) error {
	dir, err := RunscDir(runscPid)
	if err != nil {
		return errors.Wrap(err, "")
	}
	id := filepath.Base(dir)

	// Create cmdCtx, the context runsc uses.
	// cmdCtx waits on ctx, and upon ctx.Done cleans up gVisor processes.
	runscExitedCtx, notifyRunscExited := context.WithCancelCause(context.Background())
	defer notifyRunscExited(nil)
	pidReader, err := newInternalPidReader(dir)
	if err != nil {
		return errors.Wrap(err, "")
	}
	defer pidReader.Close()
	cmdCtx, cleanupDone := newCmdCtx(ctx, runscExitedCtx, func(ctx context.Context, internalPid int, sig string) error {
		return killInternalProc(ctx, dir, runscPid, internalPid, sig)
	}, pidReader.PidChan)

	// Create runsc command.
	runscArgs := subCommand(dir, runscPid, append([]string{"exec", "--internal-pid-file", pidReader.Path(), id}, args...)...)
	if attr != nil && attr.Setctty {
		// When the caller sets the controlling terminal, it likely
		// means the internal gVisor process is a terminal.
		// In this case, signals are sent to our helper processes as
		// well as runsc. We protect our helper processes from these
		// incoming signals, while runsc can forward them to gVisor.
		runscArgs = append([]string{envBin, "--ignore-signal=INT,QUIT,TSTP"}, runscArgs...)
	}
	cmd := exec.CommandContext(cmdCtx, runscArgs[0], runscArgs[1:]...)
	// Handle stdin ourselves, so we can return immediately when runsc exits
	// without waiting for stdin to close.
	var sinP io.WriteCloser
	if f, ok := stdin.(*os.File); ok {
		cmd.Stdin = f
	} else if stdin != nil {
		if sinP, err = cmd.StdinPipe(); err != nil {
			return errors.Wrap(err, "")
		}
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = attr
	cmd.WaitDelay = time.Second

	// Start runsc and wait.
	if err := cmd.Start(); err != nil {
		return errors.Wrap(err, "")
	}
	go func() {
		if sinP != nil {
			io.Copy(sinP, stdin)
			sinP.Close()
		}
	}()
	cmdErr := cmd.Wait()

	// Wait for background cleanup goroutine to finish.
	if isSignaled(cmd) {
		notifyRunscExited(errRunscNeedsCleanup)
	} else {
		notifyRunscExited(nil)
	}
	// Close the PID file immediately, since runsc has exited and will not
	// be writing to the file anymore.
	// In the case where runsc exits without writing the PID, for example
	// when the binary path is invalid, this allows the <-pidReader.PidChan
	// in the cleanup goroutine to unblock right away.
	pidReader.CloseWriter()
	<-cleanupDone

	// Report errors.
	if errors.Is(cmdErr, exec.ErrWaitDelay) {
		cmdErr = nil
	}
	if cmdErr != nil {
		return errors.Wrap(cmdErr, "")
	}
	if err := ctx.Err(); err != nil {
		return errors.Wrap(err, "")
	}
	return nil
}

func subCommand(dir string, runscPid int, args ...string) []string {
	nsArgs := []string{
		nsenterBin, "-t", strconv.Itoa(runscPid), "--user", "--pid", "--preserve-credentials",
		setprivBin, "--pdeathsig", "KILL", "--",
		runscBin, "--root", statePath(dir)}
	return append(nsArgs, args...)
}

func killInternalProc(ctx context.Context, dir string, runscPid int, pid int, sig string) error {
	args := subCommand(dir, runscPid, "kill", "--pid", strconv.Itoa(pid), filepath.Base(dir), sig)
	if out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput(); err != nil {
		return errors.Wrapf(err, "runsc kill %s: %s", sig, out)
	}
	return nil
}

var errRunscNeedsCleanup = errors.New("runsc needs cleanup")

func cleanupCtxDone(ctx, runscExited context.Context, kill func(ctx context.Context, pid int, sig string) error, pidC <-chan int) {
	// Wait for ctx to trigger, or when runsc exited unexpectedly.
	select {
	case <-ctx.Done():
	case <-runscExited.Done():
		if context.Cause(runscExited) != errRunscNeedsCleanup {
			return
		}
	}

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Get pid from gVisor's kernel.
	var pid int
	select {
	case <-cleanupCtx.Done():
		return
	case p, ok := <-pidC:
		if !ok {
			return
		}
		pid = p
	}

	// Kill pid, and wait till runsc exits.
	kill(cleanupCtx, pid, "KILL")
	select {
	case <-runscExited.Done():
	case <-cleanupCtx.Done():
	}
}

func newCmdCtx(ctx, runscExited context.Context, kill func(ctx context.Context, pid int, sig string) error, pidC <-chan int) (context.Context, <-chan struct{}) {
	cmdCtx, cmdCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer func() {
			cmdCancel()
			close(done)
		}()
		cleanupCtxDone(ctx, runscExited, kill, pidC)
	}()
	return cmdCtx, done
}

func isSignaled(cmd *exec.Cmd) bool {
	if cmd.ProcessState == nil {
		return false
	}
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok {
		return false
	}
	return ws.Signaled()
}

// RunscDir returns the sandbox directory of pid, which must be a `runsc run` process.
func RunscDir(pid int) (string, error) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return "", errors.Wrap(err, "")
	}
	args := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")

	// Match `runsc ... run --bundle id/bundle id`.
	n := len(args)
	if !(n >= 5 && args[0] == runscBin && args[n-4] == "run" && args[n-3] == "--bundle") {
		return "", errors.Errorf("pid %d is not runsc run: %q", pid, args)
	}
	bundle, id := args[n-2], args[n-1]
	dir := filepath.Dir(bundle)
	if !(filepath.Base(bundle) == "bundle" && filepath.Base(dir) == id) {
		return "", errors.Errorf("pid %d has unexpected bundle: %q", pid, args)
	}
	return dir, nil
}
