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
