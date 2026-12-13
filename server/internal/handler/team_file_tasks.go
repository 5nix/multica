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

func (r *PersonalRun) resourceVersion(id, revision string) string {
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
	h.resourceTasks(w, req.WithContext(ctx), ws, user, "file/"+id, revision, nil, func(r *PersonalRun) bool {
		choice, ok := r.files[id]
		return ok && choice.revision == revision
	}, func(r *PersonalRun, selected bool) error {
		if !selected {
			delete(r.files, id)
			return nil
		}
		ref, err := h.TeamFiles.SelectRevision(r.fileContext(ctx), ws, r.claim.Task, id, revision)
		if err != nil {
			return err
		}
		r.files[id] = runFile{revision: revision, ref: ref}
		return nil
	})
}

// Run optional remote verification outside the individual execution lock.
// Check the version and apply the change together under that lock.
func (h *Handler) resourceTasks(w http.ResponseWriter, req *http.Request, ws, user, id, revision string, verifyGrant func() error, selected func(*PersonalRun) bool, apply func(*PersonalRun, bool) error) {
	ctx := req.Context()
	runs := h.personalTasks(ws, user)
	if req.Method == http.MethodGet {
		items := make([]fileTaskOption, 0, len(runs))
		for _, r := range runs {
			agent, err := r.validate(ctx)
			if err != nil {
				continue
			}
			r.mu.Lock()
			if r.authorized() {
				items = append(items, fileTaskOption{ID: r.claim.Task, AgentName: agent.Name, Version: r.resourceVersion(id, revision), Selected: selected(r)})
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
		writeError(w, 400, "invalid resource selection")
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
		if *change.Selected && verifyGrant != nil {
			if err := verifyGrant(); err != nil {
				teamRepoError(w, err)
				return
			}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if _, err := r.validate(ctx); err != nil {
			teamFileError(w, err)
			return
		}
		if r.resourceVersion(id, revision) != change.Version {
			writeError(w, 409, "selection changed")
			return
		}
		if err := apply(r, *change.Selected); err != nil {
			teamFileError(w, err)
			return
		}
		r.version = rand.Text()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	teamFileError(w, teamfiles.ErrDenied)
}
