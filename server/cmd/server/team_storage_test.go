package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTeamStorageSeparated(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	path := func(name string) string { return filepath.Join(base, name) }
	if err := os.WriteFile(path("file"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dir, uploads, other string
		want                      bool
	}{
		{"empty", "", "", "", false},
		{"relative", "team", "", "", false},
		{"relative peer", path("team"), "", "repo", false},
		{"default", path("data/uploads"), "", "", false},
		{"default parent", path("data"), "", "", false},
		{"default child", path("data/uploads/team"), "", "", false},
		{"relative uploads", path("team"), "./team/uploads", "", false},
		{"private root", string(filepath.Separator), path("uploads"), "", false},
		{"root", path("team"), string(filepath.Separator), "", false},
		{"sibling prefix", path("data/uploads-private"), "", path("data/uploads-private2"), true},
		{"missing siblings", path("new/team"), path("new/uploads"), path("new/repo"), true},
		{"same peer", path("team"), "", path("team"), false},
		{"peer parent", path("team/files"), "", path("team"), false},
		{"peer child", path("team"), "", path("team/repo"), false},
		{"case alias", path("new/TEAM"), path("NEW/team/files"), "", false},
		{"file", path("file"), "", "", false},
		{"file parent", path("team"), path("file/uploads"), "", false},
		{"invalid suffix", path("missing/invalid\x00"), "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := teamStorageSeparated(tc.dir, tc.uploads, tc.other); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	for _, name := range []string{"data", "new", "team"} {
		if _, err := os.Lstat(path(name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to remain absent, got %v", name, err)
		}
	}
}

func TestTeamStorageSymlinks(t *testing.T) {
	base := t.TempDir()
	path := func(name string) string { return filepath.Join(base, name) }
	if err := os.Mkdir(path("real"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path("outside"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"real/link": "../outside", "alias": "real", "broken": "missing", "loop": "loop"} {
		if err := os.Symlink(target, path(name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		dir, uploads, other string
		want                bool
	}{
		{"real/link/team", "real", "", false},
		{"alias/new/team", "real/new", "", false},
		{"real/new", "alias/new/uploads", "", false},
		{"real/team", "uploads", "alias/TEAM", false},
		{"real", "alias", "", false},
		{"alias/team", "real/uploads", "", true},
		{"broken/team", "uploads", "", false},
		{"team", "broken/uploads", "", false},
		{"team", "uploads", "loop/repo", false},
		{"team", "alias/../uploads", "", false},
	} {
		other := tc.other
		if other != "" {
			other = path(other)
		}
		if got := teamStorageSeparated(path(tc.dir), base+"/"+tc.uploads, other); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}
