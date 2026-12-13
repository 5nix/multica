package handler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamfiles"
)

type fileTaskOption struct {
	ID        string `json:"id"`
	AgentName string `json:"agent_name"`
	Version   string `json:"version"`
	Selected  bool   `json:"selected"`
}

func (h *Handler) personalTasks(ws, user string) []*PersonalRun {
	runs := h.personalRuns
	if runs == nil {
		return nil
	}
	runs.mu.Lock()
	defer runs.mu.Unlock()
	var out []*PersonalRun
	for _, r := range runs.active {
		if r.user == user && r.claim.Workspace == ws {
			out = append(out, r)
		}
	}
	return out
}

func (r *PersonalRun) fileVersion(id, revision string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(r.version+"\x00"+id+"\x00"+revision)))
}

func (h *Handler) TeamFileTasks(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	ctx := req.Context()
	if h.TeamFiles == nil || !h.FeatureFlags.IsEnabled(ctx, featureflags.TeamFiles, false) {
		http.NotFound(w, req)
		return
	}
	if req.Header.Get("X-Actor-Source") != "" || middleware.IsPersonalAccessToken(ctx) {
		writeError(w, 403, "user session required")
		return
	}
	ws := h.resolveWorkspaceID(req)
	if header := req.Header.Get("X-Workspace-ID"); header != "" && header != ws {
		writeError(w, 404, "workspace not found")
		return
	}
	m, ok := h.requireWorkspaceRole(w, req, ws, "workspace not found", "owner", "admin", "member")
	if !ok {
		return
	}
	ws, user := uuidToString(m.WorkspaceID), uuidToString(m.UserID)
	id := chi.URLParam(req, "fileId")
	ctx = context.WithValue(ctx, teamFileUserKey{}, user)
	revision, err := h.TeamFiles.Revision(ctx, ws, id)
	if err != nil {
		teamFileError(w, err)
		return
	}
	runs := h.personalTasks(ws, user)
	if req.Method == http.MethodGet {
		items := make([]fileTaskOption, 0, len(runs))
		for _, r := range runs {
			agent, err := r.validate(ctx)
			if err != nil {
				continue
			}
			r.mu.Lock()
			choice, selected := r.files[id]
			if r.authorized() {
				items = append(items, fileTaskOption{ID: r.claim.Task, AgentName: agent.Name, Version: r.fileVersion(id, revision), Selected: selected && choice.revision == revision})
			}
			r.mu.Unlock()
		}
		sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
		writeJSON(w, 200, map[string]any{"tasks": items})
		return
	}
	if req.Method != http.MethodPut {
		writeError(w, 405, "method not allowed")
		return
	}
	var change struct {
		User     string `json:"expected_user_id"`
		Version  string `json:"version"`
		Selected *bool  `json:"selected"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096))
	d.DisallowUnknownFields()
	if d.Decode(&change) != nil || d.Decode(new(any)) != io.EOF || change.User == "" || change.Version == "" || change.Selected == nil {
		writeError(w, 400, "invalid file selection")
		return
	}
	if change.User != user {
		writeError(w, 409, "user changed")
		return
	}
	task, ok := parseUUIDOrBadRequest(w, chi.URLParam(req, "taskId"), "task_id")
	if !ok {
		return
	}
	for _, r := range runs {
		if r.claim.Task != uuidToString(task) {
			continue
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if _, err := r.validate(ctx); err != nil {
			teamFileError(w, err)
			return
		}
		if r.fileVersion(id, revision) != change.Version {
			writeError(w, 409, "selection changed")
			return
		}
		if *change.Selected {
			ref, err := h.TeamFiles.SelectRevision(r.fileContext(ctx), ws, r.claim.Task, id, revision)
			if err != nil {
				teamFileError(w, err)
				return
			}
			r.files[id] = runFile{revision: revision, ref: ref}
		} else {
			delete(r.files, id)
		}
		r.version = rand.Text()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	teamFileError(w, teamfiles.ErrDenied)
}
