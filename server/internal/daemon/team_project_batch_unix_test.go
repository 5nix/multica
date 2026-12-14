//go:build !windows

package daemon

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectBatch(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := createNamedDaemonTestRepo(t, "base")
	for _, dir := range []string{"src", "src/lib", "docs"} {
		if err := os.Mkdir(filepath.Join(repo, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, dir, "base.txt"), []byte(dir), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("local.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runDaemonTestGit(t, "-C", repo, "add", ".")
	runDaemonTestGit(t, "-C", repo, "commit", "-m", "Add nested project files")
	base := runDaemonTestGit(t, "-C", repo, "rev-parse", "HEAD")
	cache := repocache.New(t.TempDir(), slog.Default())
	ctx := t.Context()
	if err := cache.SyncContext(ctx, "workspace", []repocache.RepoInfo{{URL: repo}}); err != nil {
		t.Fatal(err)
	}
	bare := cache.Lookup("workspace", repo)
	checkout := func(t *testing.T) string {
		t.Helper()
		tree, err := cache.CreateWorktreeContext(ctx, repocache.WorktreeParams{WorkspaceID: "workspace", RepoURL: repo, Ref: base, WorkDir: t.TempDir(), TaskID: "test", AgentName: "test", IsolatedGitMetadata: true})
		if err != nil {
			t.Fatal(err)
		}
		return tree.Path
	}
	work := protocol.ProjectHandoff{Checkout: protocol.ProjectCheckout{ProjectID: "project", ResourceID: "resource", URL: repo, Ref: base}}
	for i := range 64 {
		dir := []string{"docs", "src/lib", "src"}[i*3/64]
		name := fmt.Sprintf("%s/note %02d.md", dir, i)
		work.Files = append(work.Files, protocol.ProjectEdit{Path: name, Created: true, Content: []byte(name)})
	}
	t.Run("full receipt", func(t *testing.T) {
		dest := checkout(t)
		start := time.Now()
		if err := repocache.RestoreProjectWork(ctx, bare, dest, &work); err != nil {
			t.Fatal(err)
		}
		restored := time.Now()
		receipt, err := repocache.NewProjectEditor(bare, dest, &work, true).Finish(ctx)
		if err != nil || receipt.Digest() != work.Digest() {
			t.Fatalf("changed receipt: %v", err)
		}
		t.Logf("64 files: restore %v, finish %v", restored.Sub(start), time.Since(restored))
	})
	for _, name := range []string{"src/lib/local.txt", "docs/base.txt", "scratch/notes.md"} {
		t.Run(name, func(t *testing.T) {
			dest := checkout(t)
			if err := os.Mkdir(filepath.Join(dest, "scratch"), 0700); err != nil {
				t.Fatal(err)
			}
			bad := work
			bad.Files = []protocol.ProjectEdit{work.Files[0], {Path: name, Created: true, Content: []byte("draft")}}
			if repocache.RestoreProjectWork(ctx, bare, dest, &bad) == nil {
				t.Fatal("accepted an invalid draft")
			}
			if _, err := os.Lstat(filepath.Join(dest, work.Files[0].Path)); !os.IsNotExist(err) {
				t.Fatal("partially restored an invalid draft set")
			}
		})
	}
}
