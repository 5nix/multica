package repocache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncLocalRepositoryTransfersReachableObjects(t *testing.T) {
	t.Parallel()
	source := createTestRepo(t)
	draft := filepath.Join(source, "draft.txt")
	if err := os.WriteFile(draft, []byte("not part of any commit"), 0600); err != nil {
		t.Fatal(err)
	}
	loose, err := runGitOutput("-C", source, "hash-object", "-w", draft)
	if err != nil {
		t.Fatal(err)
	}
	cache := New(t.TempDir(), testLogger())
	if err := cache.Sync("ws", []RepoInfo{{URL: source}}); err != nil {
		t.Fatal(err)
	}
	bare := cache.Lookup("ws", source)
	if _, err := runGitOutput("-C", bare, "cat-file", "-e", "HEAD^{commit}"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitOutput("-C", bare, "cat-file", "-e", strings.TrimSpace(string(loose))); err == nil {
		t.Fatal("local clone copied an unreachable loose object")
	}
}
