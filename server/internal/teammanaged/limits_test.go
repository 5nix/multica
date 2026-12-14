package teammanaged

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestControllerRequestBudget(t *testing.T) {
	p := startControllerPeer(t, func(ctx context.Context, c *ControllerClient) error {
		if _, err := c.ReadRepositoryFile(ctx, 1, 2, "c", strings.Repeat("<", 1400)); err == nil {
			return errors.New("oversize request reached server")
		}
		for i := 0; i < 256; i++ {
			if err := c.CheckAccess(ctx); err != nil {
				return err
			}
		}
		if c.CheckAccess(ctx) == nil {
			return errors.New("accepted extra read")
		}
		return nil
	})
	p.ready()
	for i := 0; i < 256; i++ {
		p.expect("check")
		p.send(Frame{Op: "data"})
	}
	p.expect("finish")
	p.send(Frame{Op: "ok"})
	if err := <-p.result; err != nil {
		t.Fatal(err)
	}
}

func TestControllerJoinedStop(t *testing.T) {
	for _, inflight := range []bool{true, false} {
		p := startControllerPeer(t, func(ctx context.Context, c *ControllerClient) error {
			if inflight {
				return c.CheckAccess(ctx)
			}
			<-ctx.Done()
			return nil
		})
		p.ready()
		if inflight {
			p.expect("check")
		}
		p.send(Frame{Op: "stop"})
		p.expect("abort")
		p.send(Frame{Op: "refused"})
		if err := <-p.result; err == nil {
			t.Fatal("accepted stopped run")
		}
	}
}
