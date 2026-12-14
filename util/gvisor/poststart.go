package gvisor

import (
	"context"
	"net"
	"os"
	"path/filepath"

	"github.com/pkg/errors"
)

// poststartListener learns runsc's PID from runsc's poststart hook, which
// connects to Socket once the container has started.
// https://github.com/opencontainers/runtime-spec/blob/20f948a4a944629335518533250dd719fedd73f2/config.md#poststart
type PoststartListener struct {
	ln   *net.UnixListener
	sock string
}

func NewPoststartListener(dir string) (*PoststartListener, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, errors.Wrap(err, "")
	}
	sock := filepath.Join(dir, "poststart.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	l := &PoststartListener{ln: ln, sock: sock}
	return l, nil
}

func (l *PoststartListener) Close() error {
	return l.ln.Close()
}

func (l *PoststartListener) Socket() string {
	return l.sock
}

// Listen waits for the poststart hook to be called.
func (l *PoststartListener) Listen(ctx context.Context) error {
	// Run Accept in background.
	c := make(chan error, 1)
	// Close listener to guarantee Accept returns when we return.
	defer l.ln.Close()
	go func() {
		conn, err := l.ln.Accept()
		if err == nil {
			conn.Close()
		}
		c <- err
	}()

	// Get result of Accept.
	var err error
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err = <-c:
	}
	if err != nil {
		return errors.Wrap(err, "")
	}

	return nil
}
