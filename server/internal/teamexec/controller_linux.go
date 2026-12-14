package teamexec

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/multica-ai/multica/server/internal/teammanaged"
)

// WitnessedInput is for the fixed read-only resource helper. The pinned
// executable digest, assignment and provers come from the trusted launcher.
// The helper never receives the control connection or either signing key.
type WitnessedInput struct {
	Executable         string
	Digest             [sha256.Size]byte
	Selection          Selection
	Claim              teammanaged.Claim
	Version            int64
	Machine, Isolation teammanaged.Prover
}

type checkedPipe struct {
	ctx     context.Context
	witness *liveWitness
	pipe    io.Writer
}

func (p checkedPipe) Write(b []byte) (int, error) {
	if p.witness.verify() != nil || p.ctx.Err() != nil {
		return 0, denied
	}
	return p.pipe.Write(b)
}

// Run owns conn. A failed or incomplete reap must interrupt the connection
// before RunController can acknowledge termination.
func (job WitnessedInput) Run(parent context.Context, conn net.Conn) error {
	if conn == nil {
		return denied
	}
	defer conn.Close()
	if parent == nil || parent.Err() != nil || job.Machine == nil || job.Isolation == nil || job.Version < 0 {
		return denied
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	run, err := prepareResourceRun(job.Executable, job.Selection)
	if err != nil {
		return err
	}

	readIn, toWorker, err := os.Pipe()
	if err != nil {
		return err
	}
	defer readIn.Close()
	defer toWorker.Close()
	fromWorker, writeOut, err := os.Pipe()
	if err != nil {
		return err
	}
	defer fromWorker.Close()
	defer writeOut.Close()
	cmd, v, err := startWitnessed(ctx, job.Executable, "resource-"+run.aliases, job.Digest, readIn, writeOut)
	if err != nil {
		return err
	}
	defer v.Close()
	readIn.Close()
	writeOut.Close()
	joined := false
	defer func() {
		if !joined {
			cancel()
			_ = cmd.Wait()
		}
	}()
	prove := func(ctx context.Context, c teammanaged.Claim, n [32]byte) ([]byte, error) {
		if c != job.Claim || ctx.Err() != nil || v.verify() != nil {
			return nil, denied
		}
		signature, err := job.Isolation(ctx, c, n)
		if err != nil || v.verify() != nil || ctx.Err() != nil {
			return nil, denied
		}
		return signature, nil
	}
	return teammanaged.RunController(ctx, conn, job.Claim, job.Version, job.Machine, prove, func(session context.Context, client *teammanaged.ControllerClient) error {
		run.access = client
		stop := context.AfterFunc(session, func() { fromWorker.Close(); toWorker.Close() })
		defer stop()
		streamErr := run.serveResources(session, fromWorker, checkedPipe{session, v, toWorker})
		toWorker.Close()
		if streamErr != nil && v.stop() != nil {
			_ = cmd.Process.Kill()
		}
		waitErr := cmd.Wait()
		joined = true
		if !v.waitExited() || syscall.Kill(-cmd.Process.Pid, 0) != syscall.ESRCH {
			conn.Close()
			return denied
		}
		return errors.Join(streamErr, waitErr, session.Err())
	})
}
