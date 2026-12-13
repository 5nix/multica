package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type teamFileUserKey struct{}
type fileAccess struct{ h *Handler }

// A session can select files manually. No task credential or ordinary daemon
// can resolve an execution capability through this adapter.
func (a fileAccess) Current(ctx context.Context, ws string) (teamfiles.Member, error) {
	user, _ := ctx.Value(teamFileUserKey{}).(string)
	m, err := a.h.getWorkspaceMember(ctx, user, ws)
	if err != nil || (!isWorkspaceAdmin(m) && m.Role != "member") {
		return teamfiles.Member{}, teamfiles.ErrDenied
	}
	return teamfiles.Member{Workspace: uuidToString(m.WorkspaceID), User: uuidToString(m.UserID), Admin: isWorkspaceAdmin(m)}, nil
}

func (a fileAccess) ProjectAccess(ctx context.Context, m teamfiles.Member, id string, write bool) error {
	project, err := util.ParseUUID(id)
	if err != nil || uuidToString(project) != id {
		return teamfiles.ErrDenied
	}
	member, err := a.h.getWorkspaceMember(ctx, m.User, m.Workspace)
	if err != nil || projectaccess.IsGuestRole(member.Role) {
		return teamfiles.ErrDenied
	}
	p, err := a.h.Queries.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{ID: project, WorkspaceID: member.WorkspaceID})
	if err != nil || (write && p.ArchivedAt.Valid) {
		return teamfiles.ErrDenied
	}
	hidden, err := projectaccess.ForMember(ctx, a.h.Queries, member)
	if err != nil || !hidden.CanSeeProject(p.ID) {
		return teamfiles.ErrDenied
	}
	return nil
}

func (h *Handler) OpenTeamFiles(dir string) error {
	store, err := teamfiles.NewLocal(dir, fileAccess{h})
	if err != nil {
		return err
	}
	h.TeamFiles = store
	return nil
}

func teamFileError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, teamfiles.ErrDenied):
		writeError(w, http.StatusNotFound, "file or scope not found")
	case errors.Is(err, teamfiles.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid file name")
	default:
		writeError(w, http.StatusInternalServerError, "file storage unavailable")
	}
}

func (h *Handler) TeamFileRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if h.TeamFiles == nil || !h.FeatureFlags.IsEnabled(r.Context(), featureflags.TeamFiles, false) {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("X-Actor-Source") != "" || middleware.IsPersonalAccessToken(r.Context()) {
		writeError(w, http.StatusForbidden, "user session required")
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, h.resolveWorkspaceID(r), "workspace not found")
	if !ok {
		return
	}
	ws := uuidToString(member.WorkspaceID)
	ctx := context.WithValue(r.Context(), teamFileUserKey{}, uuidToString(member.UserID))
	id := chi.URLParam(r, "fileId")
	q := r.URL.Query()
	scope := teamfiles.Scope{Kind: teamfiles.Kind(q.Get("kind")), ProjectID: q.Get("project_id")}
	switch r.Method {
	case http.MethodGet:
		if id == "" {
			files, err := h.TeamFiles.List(ctx, ws, scope)
			if err != nil {
				teamFileError(w, err)
				return
			}
			slices.SortFunc(files, func(a, b teamfiles.File) int {
				if a.Name == b.Name {
					return strings.Compare(a.ID, b.ID)
				}
				return strings.Compare(a.Name, b.Name)
			})
			writeJSON(w, 200, map[string]any{"files": files, "can_write": h.TeamFiles.CanWrite(ctx, ws, scope)})
			return
		}
		file, data, err := h.TeamFiles.Download(ctx, ws, id)
		if err != nil {
			teamFileError(w, err)
			return
		}
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Name}))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Write(data)
	case http.MethodPost:
		if !h.TeamFiles.CanWrite(ctx, ws, scope) {
			teamFileError(w, teamfiles.ErrDenied)
			return
		}
		// Spill large uploads to a temporary file instead of buffering them twice.
		r.Body = http.MaxBytesReader(w, r.Body, maxUploadBodySize)
		err := r.ParseMultipartForm(1 << 20)
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeError(w, 413, "file exceeds upload limit")
			} else {
				writeError(w, 400, "invalid upload")
			}
			return
		}
		if len(r.MultipartForm.File) != 1 || len(r.MultipartForm.File["file"]) != 1 {
			writeError(w, 400, "one file is required")
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			writeError(w, 400, "missing file")
			return
		}
		defer file.Close()
		if header.Size > maxUploadSize {
			writeError(w, 413, "file exceeds upload limit")
			return
		}
		result, err := h.TeamFiles.UploadReader(ctx, ws, scope, header.Filename, file, header.Size)
		if err != nil {
			teamFileError(w, err)
			return
		}
		writeJSON(w, 201, result)
	case http.MethodPatch:
		var dest teamfiles.Scope
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		d.DisallowUnknownFields()
		if d.Decode(&dest) != nil || d.Decode(new(any)) != io.EOF {
			writeError(w, 400, "invalid destination")
			return
		}
		moved, err := h.TeamFiles.Move(ctx, ws, id, dest)
		if err != nil {
			teamFileError(w, err)
			return
		}
		writeJSON(w, 200, moved)
	case http.MethodDelete:
		if err := h.TeamFiles.Delete(ctx, ws, id); err != nil {
			teamFileError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
