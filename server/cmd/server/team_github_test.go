package main

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/multica-ai/multica/server/internal/handler"
)

type offlineCatalog struct{ t *testing.T }

func (c offlineCatalog) RoundTrip(*http.Request) (*http.Response, error) {
	c.t.Fatal("startup attempted an external request")
	return nil, http.ErrNotSupported
}

func TestTeamGitHubStartup(t *testing.T) {
	dir := t.TempDir()
	credentials, policies, files, uploads := filepath.Join(dir, "private"), filepath.Join(dir, "policies"), filepath.Join(dir, "files"), filepath.Join(dir, "uploads")
	t.Setenv("MULTICA_TEAM_GITHUB_CREDENTIAL_DIR", credentials)
	t.Setenv("MULTICA_TEAM_REPO_FIXTURES", "")
	t.Setenv("MULTICA_TEAM_GITHUB_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	t.Setenv("MULTICA_TEAM_GITHUB_SECRET_KEY_PREVIOUS", "")
	t.Setenv("MULTICA_TEAM_GITHUB_CLIENT_ID", "synthetic-client")
	t.Setenv("MULTICA_TEAM_GITHUB_CLIENT_SECRET", "synthetic")
	t.Setenv("MULTICA_TEAM_GITHUB_REDIRECT_URI", "https://example.invalid/auth/team-github")
	const raw = `[{"workspace_id":"c0dfffd1-8077-4ce4-8c79-1cfea714998a","owner_id":"c73c7195-6130-4df1-a080-5ccf97fe7869","account_id":7,"app_id":8,"installation_id":9,"source":"personal","account":"fixture"}]`
	for _, path := range []string{files, uploads, policies, filepath.Join(files, "credentials"), dir} {
		t.Run("overlap-"+filepath.Base(path), func(t *testing.T) {
			t.Setenv("MULTICA_TEAM_GITHUB_CREDENTIAL_DIR", path)
			h := &handler.Handler{}
			if _, err := openTeamGitHub(h, raw, policies, files, uploads, offlineCatalog{t}); err == nil || h.TeamRepos != nil {
				t.Fatal("overlapping private directory accepted")
			}
		})
	}
	for key, value := range map[string]string{"MULTICA_TEAM_GITHUB_REDIRECT_URI": "https://example.invalid/auth/other", "MULTICA_TEAM_GITHUB_CLIENT_SECRET": "", "MULTICA_TEAM_GITHUB_SECRET_KEY": "short", "MULTICA_TEAM_REPO_FIXTURES": "{}"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			h := &handler.Handler{}
			if _, err := openTeamGitHub(h, raw, policies, files, uploads, offlineCatalog{t}); err == nil || h.TeamRepos != nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
	for range 2 {
		h := &handler.Handler{}
		stop, err := openTeamGitHub(h, raw, policies, files, uploads, offlineCatalog{t})
		if err != nil || h.TeamRepos == nil {
			t.Fatalf("valid directory unavailable: %v", err)
		}
		stop()
	}
}
