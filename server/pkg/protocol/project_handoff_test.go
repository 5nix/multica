package protocol

import (
	"strings"
	"testing"
)

func TestProjectBranchGrant(t *testing.T) {
	base := strings.Repeat("a", 40)
	for _, ref := range []string{"", "main", "release/1.0"} {
		grant := ProjectCheckout{ProjectID: "project", ResourceID: "repo", URL: "https://example.invalid/repo", Ref: ref}
		work := ProjectHandoff{Checkout: grant}
		if !grant.Grant() || work.Valid() || work.Digest() != "" {
			t.Fatal("unbound grant authorized edits")
		}
		work.Checkout.Commit = base
		if !grant.Accepts(work.Checkout) || !work.Valid() || work.Digest() == "" {
			t.Fatal("checkout failed to bind")
		}
		changed := work.Checkout
		changed.Ref = "other"
		if grant.Accepts(changed) {
			t.Fatal("grant accepted replacement branch")
		}
		changed = work.Checkout
		changed.Commit = strings.Repeat("b", 40)
		if work.Checkout.Accepts(changed) {
			t.Fatal("bound checkout changed commits")
		}
		changed = work.Checkout
		changed.Ref = base
		if changed.Pinned() {
			t.Fatal("commit grant may not supply a second commit")
		}
	}
}

func TestProjectUnsafeBranch(t *testing.T) {
	for _, ref := range []string{"HEAD", "@", "-main", "refs/tags/v1", "main^", "main~1", "a@{0}", "a/.file", "a//b", "a.lock", "a\b", "a	b"} {
		checkout := ProjectCheckout{ProjectID: "project", ResourceID: "repo", URL: "https://example.invalid/repo", Ref: ref}
		if checkout.Grant() {
			t.Fatalf("unexpected checkout grant for %q", ref)
		}
	}
}

func TestProjectSparseGrant(t *testing.T) {
	grant := ProjectCheckout{ProjectID: "project", ResourceID: "repo", URL: "https://example.invalid/repo", Ref: strings.Repeat("a", 40), SparsePaths: []string{"app/main", "docs"}}
	for name, want := range map[string]bool{
		"root.txt": true, "app/input.go": true, "app/main/lib/code.go": true, "docs/a.md": true,
		"app/main2/note.md": false, "doc/a.md": false, "app/off/note.txt": false, "other/file.md": false,
	} {
		work := ProjectHandoff{Checkout: grant, Files: []ProjectEdit{{Path: name, Created: true, Content: []byte("new")}}}
		if work.Valid() != want || (work.Digest() != "") != want {
			t.Errorf("unexpected inclusion of %q", name)
		}
	}
	for _, replacement := range [][]string{nil, {"app"}, {"app/main", "docs", "other"}, {"../app"}, {"a/.git/b"}} {
		changed := grant
		changed.SparsePaths = replacement
		if grant.Accepts(changed) || changed.Accepts(grant) {
			t.Fatal("sparse checkout changed during retry")
		}
	}
}

func TestProjectMultiHandoff(t *testing.T) {
	base := strings.Repeat("a", 40)
	a := ProjectCheckout{ProjectID: "project", ResourceID: "a", URL: "https://example.invalid/app", Ref: base}
	b := ProjectCheckout{ProjectID: "project", ResourceID: "b", URL: "https://example.invalid/lib", Ref: "main", SparsePaths: []string{"src"}}
	grant := ProjectCheckout{ProjectID: "project", Repositories: []ProjectCheckout{a, b}}
	b.Commit = strings.Repeat("b", 40)
	bound := ProjectCheckout{ProjectID: "project", Repositories: []ProjectCheckout{a, b}}
	if !grant.Grant() || grant.Pinned() || !grant.Accepts(bound) || !bound.Equal(bound) || !bound.Sparse() || !bound.NeedsBranch() {
		t.Fatal("mixed grant failed to bind")
	}
	for _, replaced := range []ProjectCheckout{a, grant, {ProjectID: "project", Repositories: []ProjectCheckout{a, a}}, {ProjectID: "project", Repositories: []ProjectCheckout{a, bound}}} {
		if bound.Accepts(replaced) || bound.Equal(replaced) {
			t.Fatal("accepted a different resource set")
		}
	}
	for _, mutate := range []func(*ProjectCheckout){
		func(r *ProjectCheckout) { r.Commit = base },
		func(r *ProjectCheckout) { r.ResourceID = "c" },
		func(r *ProjectCheckout) { r.URL = "https://example.invalid/lib2" },
		func(r *ProjectCheckout) { r.SparsePaths = nil },
		func(r *ProjectCheckout) { r.ProjectID = "other" },
	} {
		c := b
		mutate(&c)
		changed := ProjectCheckout{ProjectID: "project", Repositories: []ProjectCheckout{a, c}}
		if bound.Accepts(changed) {
			t.Fatal("changed repository accepted")
		}
	}
	one := ProjectEdit{ResourceID: "a", Path: "work.txt", BaseBlob: base, Content: []byte("first")}
	two := one
	two.ResourceID = "b"
	two.Content = []byte("second")
	work := ProjectHandoff{Checkout: bound, Files: []ProjectEdit{one, two}}
	if !work.Valid() || work.Digest() == "" {
		t.Fatal("same relative path in different repositories rejected")
	}
	for _, id := range []string{"", "a", "unknown"} {
		work.Files[1].ResourceID = id
		if work.Valid() {
			t.Fatalf("accepted ambiguous file owner %q", id)
		}
	}
	work.Files[1] = two
	work.Files[1].Path = "other/note.txt"
	if work.Valid() {
		t.Fatal("accepted path outside second repository cone")
	}
	work.Files[1] = two
	work.Files[0].Content = []byte(strings.Repeat("a", MaxProjectEditBytes/2))
	work.Files[1].Content = work.Files[0].Content
	if work.Valid() {
		t.Fatal("file budget multiplied by repositories")
	}
}

func TestProjectDependencyReads(t *testing.T) {
	base := strings.Repeat("b", 40)
	grant := ProjectCheckout{ProjectID: "project", ResourceID: "repo", URL: "https://example.invalid/repo", Ref: base}
	large := []byte(strings.Repeat("x", MaxProjectEditBytes+1))
	for _, name := range []string{"package-lock.json", "app/pnpm-lock.yaml", "yarn.lock", "bun.lock", "npm-shrinkwrap.json", "Cargo.lock", "uv.lock", "poetry.lock", "Pipfile.lock", "go.sum", "go.work.sum"} {
		edit := ProjectEdit{Path: name, BaseBlob: base, Content: large}
		if !edit.Readable() {
			t.Errorf("cannot read %s", name)
		}
		edit.Content = []byte("small")
		work := ProjectHandoff{Checkout: grant, Files: []ProjectEdit{edit}}
		if work.Valid() {
			t.Errorf("accepted %s as a change", name)
		}
		edit.Created = true
		edit.BaseBlob = ""
		if edit.Readable() {
			t.Errorf("read untracked %s", name)
		}
	}
	for _, name := range []string{".cache/pnpm-lock.yaml", "other.lock", "private.json", ".npmrc", "a/.env", "key.yaml", "pnpm-lock.yaml.bak"} {
		if (ProjectEdit{Path: name, BaseBlob: base}).Readable() {
			t.Errorf("read %s", name)
		}
	}
	for _, data := range [][]byte{{0}, {0xff}, []byte(strings.Repeat("x", 5<<20))} {
		if (ProjectEdit{Path: "pnpm-lock.yaml", BaseBlob: base, Content: data}).Readable() {
			t.Error("read invalid lockfile")
		}
	}
	if (ProjectEdit{Path: "app.ts", BaseBlob: base, Content: large}).Readable() {
		t.Error("changed source limit")
	}
}

func TestProjectCreatedParents(t *testing.T) {
	base := strings.Repeat("a", 40)
	work := ProjectHandoff{Checkout: ProjectCheckout{ProjectID: "project", ResourceID: "repo", URL: "https://example.invalid/repo", Ref: base}}
	edit := ProjectEdit{Path: "src/new/task.md", Created: true, CreatedParents: 2}
	work.Files = []ProjectEdit{edit}
	digest := work.Digest()
	if digest == "" || !work.NeedsDirectories() {
		t.Fatal("missing directory receipt")
	}
	for _, n := range []int{-1, 3} {
		work.Files[0].CreatedParents = n
		if work.Valid() {
			t.Fatalf("accepted parent count %d", n)
		}
	}
	work.Files[0].CreatedParents = 0
	if work.Digest() == "" || work.Digest() == digest || work.NeedsDirectories() {
		t.Fatal("directory count not bound to receipt")
	}
	work.Files[0] = ProjectEdit{Path: edit.Path, BaseBlob: base, CreatedParents: 1}
	if work.Valid() {
		t.Fatal("tracked file cannot have new parents")
	}
	work.Files = []ProjectEdit{{Path: "src.md", Created: true}, {Path: "src.md/item.md", Created: true, CreatedParents: 1}}
	if work.Valid() {
		t.Fatal("file is also a directory")
	}
}

func TestProjectPlanTransfer(t *testing.T) {
	h := ProjectHandoff{Checkout: ProjectCheckout{ProjectID: "p", ResourceID: "r", URL: "https://example.invalid/repo", Ref: strings.Repeat("b", 40)}}
	original := h.Digest()
	h.Plan = ProjectPlan{}
	if original == "" || h.Digest() != original {
		t.Fatal("empty plan changed the handoff digest")
	}
	entry := ProjectPlanEntry{Content: "Check formatter", Status: "pending", Priority: "medium"}
	h.Plan = ProjectPlan{entry}
	first := h.Digest()
	h.Plan[0].Status = "completed"
	if first == "" || first == original || first == h.Digest() || h.Digest() == "" {
		t.Fatal("plan state was not bound to the handoff")
	}
	for _, s := range []string{" ", "two\nlines", strings.Repeat("a", 513), "AKIA" + strings.Repeat("A", 16)} {
		h.Plan[0].Content = s
		if h.Digest() != "" {
			t.Fatal("accepted invalid plan text")
		}
	}
	h.Plan[0] = entry
	h.Plan[0].Priority = "urgent"
	if h.Valid() {
		t.Fatal("accepted unknown priority")
	}
	h.Plan = nil
	for range 17 {
		h.Plan = append(h.Plan, entry)
	}
	if h.Valid() {
		t.Fatal("accepted too many entries")
	}
}
