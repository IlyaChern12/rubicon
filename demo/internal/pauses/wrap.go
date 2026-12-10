package pauses

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
)

// Wrap runs argv as a child process for services that cannot load the tap
// in-process (the JVM): the child's stdout and stderr go through Copy to
// stdout and stderr, SIGTERM and SIGINT are forwarded, and the exit code
// of the child is returned. Metrics are served on addr while it runs.
func Wrap(ctx context.Context, addr string, argv []string, stdout, stderr io.Writer) (int, error) {
	if len(argv) == 0 {
		return 2, errors.New("pauses: no command to run")
	}
	ln, err := Listen(ctx, addr)
	if err != nil {
		return 1, err
	}
	reg, m := NewRegistry(false)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _ = Serve(ctx, ln, reg) }()

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the command line is the container's entrypoint
	// Canceling ctx asks the child to shut down like docker stop would.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.Stdin = os.Stdin
	outR, err := cmd.StdoutPipe()
	if err != nil {
		return 1, fmt.Errorf("pauses: stdout pipe: %w", err)
	}
	errR, err := cmd.StderrPipe()
	if err != nil {
		return 1, fmt.Errorf("pauses: stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return 1, fmt.Errorf("pauses: start %s: %w", argv[0], err)
	}

	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigs)
	go func() {
		for {
			select {
			case s := <-sigs:
				_ = cmd.Process.Signal(s)
			case <-ctx.Done():
				return
			}
		}
	}()

	// Both pipes must be drained before Wait, which closes them.
	var wg sync.WaitGroup
	for _, p := range []struct {
		w io.Writer
		r io.Reader
	}{{stdout, outR}, {stderr, errR}} {
		wg.Go(func() {
			if Copy(p.w, p.r, m) != nil {
				_, _ = io.Copy(io.Discard, p.r)
			}
		})
	}
	wg.Wait()
	err = cmd.Wait()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exitErr):
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return exitErr.ExitCode(), nil
	default:
		return 1, fmt.Errorf("pauses: wait: %w", err)
	}
}

// InstallBinary copies the running executable into dir, so that an init
// container can hand the wrapper to a service image that lacks it.
func InstallBinary(dir string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("pauses: locate executable: %w", err)
	}
	src, err := os.Open(self) //nolint:gosec // our own executable
	if err != nil {
		return "", fmt.Errorf("pauses: open executable: %w", err)
	}
	defer src.Close() //nolint:errcheck // read-only
	dst := filepath.Join(dir, filepath.Base(self))
	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755) //nolint:gosec // must be executable by the service user
	if err != nil {
		return "", fmt.Errorf("pauses: create %s: %w", tmp, err)
	}
	if _, err := io.Copy(f, src); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("pauses: copy to %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("pauses: close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return "", fmt.Errorf("pauses: install %s: %w", dst, err)
	}
	return dst, nil
}
