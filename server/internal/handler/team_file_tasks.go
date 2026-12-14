package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/featureflags"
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
		if !r.closed.Load() && r.user == user && r.claim.Workspace == ws {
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
	id := chi.URLParam(req, "fileId")
	change, ok := h.taskSelection(w, req, func(r *PersonalRun, version string) bool {
		f, ok := r.files[id]
		if !ok || r.resourceVersion("file/"+id, f.revision) != version {
			return false
		}
		delete(r.files, id)
		return true
	})
	if !ok {
		return
	}
	actor, ok := h.teamRepoActor(w, req)
	if !ok {
		return
	}
	ws, user := actor.Workspace, actor.User
	ctx = context.WithValue(ctx, teamFileUserKey{}, user)
	revision, scope, err := h.TeamFiles.RevisionScope(ctx, ws, id)
	if err != nil {
		teamFileError(w, err)
		return
	}
	h.resourceTasks(w, req.WithContext(ctx), change, ws, user, "file/"+id, revision, nil, func(r *PersonalRun) bool {
		choice, ok := r.files[id]
		return ok && choice.revision == revision && choice.current(ctx, h.Queries)
	}, func(r *PersonalRun) error {
		project, err := r.watchProject(ctx, scope)
		if err != nil {
			return err
		}
		ref, err := h.TeamFiles.SelectRevision(r.fileContext(ctx), ws, r.claim.Task, id, revision)
		if err != nil {
			return err
		}
		r.files[id] = runFile{revision: revision, consent: r.version, ref: ref, project: project}
		return nil
	})
}

type taskChange struct {
	User     string `json:"expected_user_id"`
	Version  string `json:"version"`
	Selected *bool  `json:"selected"`
	task     string
}

// A withdrawal needs only the authenticated owner and the exact stored
// choice. Do not resolve the resource, contact a provider or expose task details.
func (h *Handler) taskSelection(w http.ResponseWriter, req *http.Request, withdraw func(*PersonalRun, string) bool) (taskChange, bool) {
	var change taskChange
	if req.Method == http.MethodGet {
		return change, true
	}
	if req.Method != http.MethodPut {
		writeError(w, 405, "method not allowed")
		return change, false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096))
	d.DisallowUnknownFields()
	if d.Decode(&change) != nil || d.Decode(new(any)) != io.EOF || change.User == "" || change.Version == "" || change.Selected == nil {
		writeError(w, 400, "invalid resource selection")
		return change, false
	}
	task, ok := parseUUIDOrBadRequest(w, chi.URLParam(req, "taskId"), "task_id")
	if !ok {
		return change, false
	}
	change.task = uuidToString(task)
	if *change.Selected {
		return change, true
	}
	ws, sub, _, ok := h.teamSession(w, req)
	if !ok {
		return change, false
	}
	if change.User == sub {
		for _, r := range h.personalTasks(ws, sub) {
			if r.claim.Task != change.task {
				continue
			}
			r.mu.Lock()
			removed := withdraw(r, change.Version)
			if removed {
				r.grantsChanged()
			}
			r.mu.Unlock()
			if removed {
				w.WriteHeader(http.StatusNoContent)
				return change, false
			}
			break
		}
	}
	writeError(w, 409, "selection changed")
	return change, false
}

// Run optional remote verification outside the individual execution lock.
// Check the version and apply the change together under that lock.
func (h *Handler) resourceTasks(w http.ResponseWriter, req *http.Request, change taskChange, ws, user, id, revision string, verifyGrant func() error, selected func(*PersonalRun) bool, apply func(*PersonalRun) error) {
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
	if change.User != user {
		writeError(w, 409, "user changed")
		return
	}
	for _, r := range runs {
		if r.claim.Task != change.task {
			continue
		}
		if verifyGrant != nil {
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
		if err := apply(r); err != nil {
			teamFileError(w, err)
			return
		}
		r.grantsChanged()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	teamFileError(w, teamfiles.ErrDenied)
}
