//go:build darwin || linux

package teamexec

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"syscall"
	"time"
)

// runIsolated accepts only the broker's trusted worker and fixed arguments.
// The worker receives no storage handle, identity, or authority to release a claim.
func (b *broker) runIsolated(parent context.Context, id binding, n *node, generation uint64, executable string, args ...string) (err error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	cmd, err := isolatedCommand(ctx, executable, args...)
	if err != nil {
		return err
	}
	for _, f := range cmd.ExtraFiles {
		defer f.Close()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a, err := b.start(id, n, generation)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, a.transition("lost"))
		}
	}()
	if err := exchange(ctx, cancel, cmd, a.serveTools); err != nil {
		return err
	}
	// A normal exit cannot clear a concurrent loss of authority or revocation.
	return b.update(id, func(r *record) error {
		if r.claim() != a.issued || r.Status != "active" {
			return denied
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		r.Status = "ready"
		return nil
	})
}

func exchange(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd, serve func(context.Context, io.Reader, io.Writer) error) error {
	in, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = in.Close()
		_ = out.Close()
	})
	defer stop()

	streamErr := serve(ctx, in, out)
	if streamErr != nil {
		cancel()
	}
	_ = out.Close()
	waitErr := cmd.Wait()
	if err := errors.Join(streamErr, waitErr, ctx.Err()); err != nil {
		return err
	}
	if syscall.Kill(-cmd.Process.Pid, 0) != syscall.ESRCH {
		return denied
	}
	return ctx.Err()
}
