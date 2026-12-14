package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
)

// Terminal task notifications are in memory. Check persisted outcomes on
// startup and periodically, including on servers without quota metering.
func runAutopilotRunReconciler(ctx context.Context, svc *service.AutopilotService) {
	var after pgtype.UUID
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			next, err := svc.ReconcileAutopilotRuns(ctx, after, 100)
			if err != nil && ctx.Err() == nil {
				slog.Warn("autopilot run recovery failed", "error", err)
			}
			after = next
			delay := time.Minute
			if after.Valid {
				delay = time.Second
			}
			timer.Reset(delay)
		}
	}
}
