package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"

	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	"github.com/multica-ai/multica/server/internal/util"
)

var errControllerLost = errors.New("controller exit unconfirmed")

// NewPersonalController is startup-only. The registry of machines that cannot
// update the CLI does not grant access. The supervisor and independent isolation
// witness must both be enrolled, and the native assignment must still be live.
func (h *Handler) NewPersonalController(environment string, entries []teammanaged.Enrollment) (func(context.Context, net.Conn) error, error) {
	gate, err := teammanaged.NewGate(environment, entries, func(c teammanaged.Claim) bool {
		id, err := util.ParseUUID(c.Task)
		if err != nil {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		t, err := h.Queries.GetAgentTask(ctx, id)
		return err == nil && t.Status == "running" && t.StartedAt.Valid && t.DispatchedAt.Valid && t.DispatchedAt.Time.UnixMicro() > 0 &&
			uint64(t.DispatchedAt.Time.UnixMicro()) == c.Generation && uuidToString(t.RuntimeID) == c.Runtime && personalChatOrigin(t)
	})
	if err != nil {
		return nil, err
	}
	if err := h.ConfigurePersonalRuns(gate.Identity()); err != nil {
		return nil, err
	}
	return func(ctx context.Context, conn net.Conn) error {
		return gate.Serve(ctx, conn, func(ctx context.Context, c teammanaged.Claim, version int64, ch *teammanaged.Channel) error {
			return h.ControlPersonalRun(ctx, c, version, ch.Prove, func(ctx context.Context, s *PersonalSession) error {
				return servePersonalInputs(ctx, ch, s)
			})
		})
	}, nil
}

// Once ready may have reached the supervisor, only an explicit joined
// finish/abort releases the database slot. Lost acknowledgements fail closed.
func servePersonalInputs(ctx context.Context, ch *teammanaged.Channel, s *PersonalSession) (result error) {
	defer func() {
		if errors.Is(result, errControllerLost) && ch.StopAndWait() {
			result = teamfiles.ErrDenied
		}
	}()
	if attempted, err := ch.Admit(); err != nil {
		if !attempted {
			return teamfiles.ErrDenied
		}
		return errControllerLost
	}
	remaining := 1 << 20
	for i := 0; i <= teammanaged.MaxRequests; i++ {
		req, err := ch.Next(ctx)
		if err != nil {
			return errControllerLost
		}
		switch req.Op {
		case "finish":
			return nil
		case "abort":
			return teamfiles.ErrDenied
		}
		if i == teammanaged.MaxRequests || ctx.Err() != nil {
			return errControllerLost
		}
		var data []byte
		err = s.WithResources(func(child context.Context, r PersonalResources) error {
			var err error
			switch req.Op {
			case "template":
				projection, err := s.ReviewedTemplate()
				if err != nil {
					return err
				}
				data, err = json.Marshal(teammanaged.Template{Instance: projection.Instance, Version: projection.Version, Instructions: projection.Instructions, Candidate: projection.Candidate})
				return err
			case "check":
				return r.CheckAccess(child)
			case "file":
				data, err = r.ReadFile(child, req.File)
			case "repo":
				data, err = r.ReadRepositoryFile(child, req.Installation, req.Repository, req.Commit, req.Path)
			default:
				return teamfiles.ErrDenied
			}
			return err
		})
		out := teammanaged.Frame{Op: "denied"}
		if err == nil && len(data) <= remaining && ctx.Err() == nil {
			remaining -= len(data)
			out = teammanaged.Frame{Op: "data", Data: data}
		}
		if ctx.Err() != nil || ch.Send(out) != nil {
			return errControllerLost
		}
	}
	return errControllerLost
}
