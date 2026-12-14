package util

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestParseEnv(t *testing.T) {
	type secret struct {
		Password          Secret[string]
		LineChannelSecret string
		XMRWallet         string
		Missing           Secret[string]
		unexported        string
	}
	env := `
# comment
Password = p@ss=word
  LineChannelSecret=  secret  
XMRWallet=wallet
unexported=unexported
Unknown=unknown
no equal sign
`
	var s secret
	if err := ParseEnv(&s, strings.NewReader(env)); err != nil {
		t.Fatalf("%+v", err)
	}
	if got := s.Password.Reveal(); got != "p@ss=word" {
		t.Errorf("Password %q", got)
	}
	if s.LineChannelSecret != "secret" {
		t.Errorf("LineChannelSecret %q", s.LineChannelSecret)
	}
	if s.XMRWallet != "wallet" {
		t.Errorf("XMRWallet %q", s.XMRWallet)
	}
	if got := s.Missing.Reveal(); got != "" {
		t.Errorf("Missing %q", got)
	}
	if s.unexported != "" {
		t.Errorf("unexported %q", s.unexported)
	}
	if str := fmt.Sprintf("%+v", s); strings.Contains(str, "p@ss") {
		t.Errorf("leaked secret: %s", str)
	}

	// Unsupported field types are rejected.
	var bad struct{ N int }
	if err := ParseEnv(&bad, strings.NewReader("")); err == nil {
		t.Errorf("expected error")
	}
}

func TestParentPid(t *testing.T) {
	ppid, err := ParentPid(os.Getpid())
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if ppid != os.Getppid() {
		t.Fatalf("%d %d", ppid, os.Getppid())
	}

	// A process that does not exist.
	if _, err := ParentPid(-1); err == nil {
		t.Fatalf("expected error")
	}
}

func TestPidExitChan(t *testing.T) {
	recv := func(t *testing.T, c <-chan error) error {
		select {
		case err := <-c:
			return err
		case <-time.After(5 * time.Second):
			t.Fatalf("timeout")
			return nil
		}
	}
	start := func(t *testing.T, args ...string) *exec.Cmd {
		cmd := exec.Command(args[0], args[1:]...)
		if err := cmd.Start(); err != nil {
			t.Fatalf("%+v", err)
		}
		t.Cleanup(func() {
			cmd.Process.Kill()
			cmd.Wait()
		})
		return cmd
	}

	t.Run("exit", func(t *testing.T) {
		cmd := start(t, "sleep", "0.2")
		if err := recv(t, PidExitChan(context.Background(), cmd.Process.Pid)); err != nil {
			t.Fatalf("%+v", err)
		}
	})

	t.Run("already exited", func(t *testing.T) {
		cmd := start(t, "true")
		time.Sleep(100 * time.Millisecond)
		// cmd is a zombie, exited but not reaped
		if err := recv(t, PidExitChan(context.Background(), cmd.Process.Pid)); err != nil {
			t.Fatalf("%+v", err)
		}
	})
	t.Run("no such process", func(t *testing.T) {
		cmd := start(t, "true")
		cmd.Wait() // reaped, so the pid no longer exists
		if err := recv(t, PidExitChan(context.Background(), cmd.Process.Pid)); err != nil {
			t.Fatalf("%+v", err)
		}
	})
}

func TestPidExited(t *testing.T) {
	check := func(t *testing.T, pid int, want bool) {
		t.Helper()
		got, err := PidExited(pid)
		if err != nil {
			t.Fatalf("%+v", err)
		}
		if got != want {
			t.Fatalf("got %v, want %v", got, want)
		}
	}

	t.Run("running", func(t *testing.T) {
		cmd := exec.Command("sleep", "10")
		if err := cmd.Start(); err != nil {
			t.Fatalf("%+v", err)
		}
		defer func() {
			cmd.Process.Kill()
			cmd.Wait()
		}()
		check(t, cmd.Process.Pid, false)
	})

	t.Run("zombie", func(t *testing.T) {
		cmd := exec.Command("sleep", "10")
		if err := cmd.Start(); err != nil {
			t.Fatalf("%+v", err)
		}
		defer cmd.Wait()

		// Kill the process and wait for it die.
		if err := cmd.Process.Kill(); err != nil {
			t.Fatalf("%+v", err)
		}
		var info unix.Siginfo
		if err := unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil); err != nil {
			t.Fatalf("%+v", err)
		}

		check(t, cmd.Process.Pid, true)
	})

	t.Run("no such process", func(t *testing.T) {
		cmd := exec.Command("true")
		if err := cmd.Run(); err != nil {
			t.Fatalf("%+v", err)
		}
		check(t, cmd.Process.Pid, true)
	})
}
