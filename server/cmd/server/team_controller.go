package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	"github.com/multica-ai/multica/server/internal/util"
)

type controllerConfig struct {
	Directory   string                   `json:"directory"`
	Environment string                   `json:"environment"`
	Enrollments []teammanaged.Enrollment `json:"enrollments"`
}

var errPrivateController = errors.New("invalid private controller configuration")

// Only a trusted local supervisor may connect. The private directory and
// its parents must stay under operator control. Never unlink an old socket
// on startup: another instance may still be serving active assignments.
func openTeamController(h *handler.Handler, raw, uploads, files, repos, credentials string) (func(), error) {
	if raw == "" {
		return func() {}, nil
	}
	var cfg controllerConfig
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 256<<10 || d.Decode(&cfg) != nil || d.Decode(new(any)) != io.EOF || len(cfg.Enrollments) > 256 || !controllerDirectory(cfg.Directory) {
		return nil, errPrivateController
	}
	for _, other := range []string{files, repos, credentials} {
		if !teamStorageSeparated(cfg.Directory, uploads, other) {
			return nil, errPrivateController
		}
	}
	for _, entry := range cfg.Enrollments {
		owner, err := util.ParseUUID(entry.Owner)
		if err != nil || !h.TeamManaged.BlocksCLIUpdate(owner, pgtype.Text{String: entry.Daemon, Valid: true}) {
			return nil, errPrivateController
		}
	}
	path := filepath.Join(cfg.Directory, "controller.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, errPrivateController
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, errPrivateController
	}
	serve, err := h.NewPersonalController(cfg.Environment, cfg.Enrollments)
	if err != nil {
		listener.Close()
		return nil, errPrivateController
	}
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	capacity := make(chan struct{}, 32)
	workers.Go(func() {
		for {
			c, err := listener.AcceptUnix()
			if err != nil {
				if ctx.Err() == nil {
					slog.Error("Private controller listener stopped")
					cancel()
				}
				return
			}
			select {
			case capacity <- struct{}{}:
				workers.Go(func() {
					defer func() { <-capacity }()
					_ = serve(ctx, c)
				})
			default:
				c.Close()
			}
		}
	})
	return sync.OnceFunc(func() { cancel(); listener.Close(); workers.Wait() }), nil
}
