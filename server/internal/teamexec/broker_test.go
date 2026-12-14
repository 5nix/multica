//go:build darwin || linux

package teamexec

import (
	"errors"
	"io/fs"
	"os"
	"testing"
)

var (
	alice  = binding{"workspace", "A", "v1", "repo", "task"}
	first  = &node{"fake-a", "shared"}
	second = &node{"fake-b", "shared"}
	other  = &node{"fake-a", "other"}
)

func openBroker(t *testing.T, path string) *broker {
	t.Helper()
	root, err := os.OpenRoot(path)
	check(t, err)
	t.Cleanup(func() { root.Close() })
	return &broker{
		root:       root,
		registered: map[*node]node{first: *first, second: *second, other: *other},
		packages: map[packageKey]string{
			{alice.Base, "sample"}: "synthetic dependency",
			{"v2", "sample"}:       "second base build",
		},
	}
}
func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func reject(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, denied) {
		t.Fatalf("expected denial, got %v", err)
	}
}
func start(t *testing.T, b *broker, id binding, n *node, g uint64) *attempt {
	t.Helper()
	a, err := b.start(id, n, g)
	check(t, err)
	return a
}
func expect(t *testing.T, a *attempt, q request, want string) {
	t.Helper()
	got, err := a.tool(q)
	check(t, err)
	if got != want {
		t.Fatalf("%v: got %q, want %q", q, got, want)
	}
}
func missing(t *testing.T, a *attempt, ops ...string) {
	t.Helper()
	for _, op := range ops {
		got, err := a.tool(request{op, "sample", ""})
		if got != "" || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s leaked %q (%v)", op, got, err)
		}
	}
}

func TestPersistenceAndSeparation(t *testing.T) {
	path := t.TempDir()
	b := openBroker(t, path)
	check(t, b.provision(alice))
	a := start(t, b, alice, first, 1)
	expect(t, a, request{"install", "sample", ""}, "")
	expect(t, a, request{"write", "sample", "uncommitted"}, "")
	for _, op := range []string{"cache", "history", "log"} {
		expect(t, a, request{op, "sample", "private " + op}, "")
	}
	for _, id := range []binding{
		{"workspace", "B", "v1", "repo", "task-b"},
		{"workspace", "A", "v2", "repo", "task-v2"},
		{"other", "A", "v1", "repo", "task"},
		{"workspace", "A", "v1", "repo", "new-task"},
	} {
		check(t, b.provision(id))
		peer := start(t, b, id, first, 1)
		missing(t, peer, "read", "cache", "history", "log")
		if id.Task == "new-task" {
			expect(t, peer, request{"dependency", "sample", ""}, "synthetic dependency")
		} else {
			missing(t, peer, "dependency")
		}
		expect(t, peer, request{"write", "sample", "peer"}, "")
	}
	check(t, a.transition("ready"))
	reopened := openBroker(t, path)
	next := start(t, reopened, alice, second, 2)
	expect(t, next, request{"dependency", "sample", ""}, "synthetic dependency")
	expect(t, next, request{"read", "sample", ""}, "uncommitted")
	missing(t, next, "cache", "history", "log")
	check(t, next.transition("ready"))
	switched := start(t, b, alice, other, 3)
	missing(t, switched, "cache", "history", "log")
	check(t, switched.transition("ready"))
	resumed := start(t, b, alice, first, 4)
	for _, op := range []string{"cache", "history", "log"} {
		expect(t, resumed, request{op, "sample", ""}, "private "+op)
	}
}

func TestTrustedAdmission(t *testing.T) {
	b := openBroker(t, t.TempDir())
	_, err := b.start(alice, first, 1)
	reject(t, err)
	check(t, b.provision(alice))
	real := &node{"real-provider", "shared"}
	b.registered[real] = *real
	clone := *first
	for _, n := range []*node{nil, real, &clone, {"ordinary", "shared"}} {
		_, err := b.start(alice, n, 1)
		reject(t, err)
	}
	for _, id := range []binding{
		{"workspace", "B", "v1", "repo", "task"},
		{"workspace", "A", "v2", "repo", "task"},
		{"workspace", "A", "v1", "other", "task"},
		{"other", "A", "v1", "repo", "task"},
		{"workspace", "A", "v1", "repo", "other"},
	} {
		_, err := b.start(id, first, 1)
		reject(t, err)
	}
	_, err = b.start(alice, first, 2)
	reject(t, err)
}

func TestContentionLossAndRevocation(t *testing.T) {
	path := t.TempDir()
	one, two := openBroker(t, path), openBroker(t, path)
	check(t, one.provision(alice))
	type result struct {
		a   *attempt
		err error
	}
	results := make(chan result, 2)
	gate := make(chan struct{})
	for _, b := range []*broker{one, two} {
		go func() { <-gate; a, err := b.start(alice, first, 1); results <- result{a, err} }()
	}
	close(gate)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	check(t, winner.err)
	reject(t, loser.err)
	old := winner.a
	check(t, old.transition("lost"))
	reopened := openBroker(t, path)
	_, err := reopened.start(alice, second, 2)
	reject(t, err)
	write := request{"write", "sample", "late"}
	_, err = old.tool(write)
	reject(t, err)
	check(t, old.transition("ready"))
	_, err = two.start(alice, first, 1)
	reject(t, err)
	current := start(t, two, alice, second, 2)
	reject(t, old.transition("ready"))
	_, err = old.tool(write)
	reject(t, err)
	missing(t, current, "read")
	expect(t, current, write, "")
	check(t, one.revoke(alice))
	for _, q := range []request{write, {"read", "sample", ""}, {"install", "sample", ""}, {"history", "sample", "late"}} {
		_, err = current.tool(q)
		reject(t, err)
	}
	reject(t, current.transition("ready"))
	reject(t, two.provision(alice))
	_, err = two.start(alice, first, 3)
	reject(t, err)
}

func TestFileBoundary(t *testing.T) {
	b := openBroker(t, t.TempDir())
	check(t, b.provision(alice))
	check(t, b.root.WriteFile("credential", []byte("synthetic sentinel"), 0600))
	for _, id := range []binding{alice, {"workspace", "B", "v1", "repo", "task-b"}} {
		if id != alice {
			check(t, b.provision(id))
		}
		a := start(t, b, id, first, 1)
		tool := a.tool
		expect(t, a, request{"write", "local", "safe"}, "")
		scope := a.issued.scope("read")
		check(t, b.root.Symlink("local", scope+"/alias"))
		check(t, b.root.Symlink("../credential", scope+"/escape"))
		check(t, b.root.Link("credential", scope+"/hard"))
		for _, name := range []string{"", ".", "..", "../credential", "/credential", "a/../local", "a\\local", "alias", "escape", "hard"} {
			for _, op := range []string{"read", "write"} {
				_, err := tool(request{op, name, "changed"})
				reject(t, err)
			}
		}
		for _, op := range []string{"exec", "shell", "credential", "list"} {
			_, err := tool(request{op, "local", ""})
			reject(t, err)
		}
		check(t, b.root.Symlink(scope, a.issued.scope("cache")))
		_, err := tool(request{"cache", "local", ""})
		reject(t, err)
		expect(t, a, request{"read", "local", ""}, "safe")
		missingCredential, err := tool(request{"read", "credential", ""})
		if missingCredential != "" || !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("credential exposed")
		}
	}
	data, err := b.root.ReadFile("credential")
	check(t, err)
	if string(data) != "synthetic sentinel" {
		t.Fatal("sentinel overwritten")
	}
}

func TestDependencyInstallationRequiresTrustedPackage(t *testing.T) {
	path := t.TempDir()
	b := openBroker(t, path)
	check(t, b.provision(alice))
	a := start(t, b, alice, first, 1)
	for _, q := range []request{{"install", "unknown", ""}, {"install", "sample", "unapproved"}, {"install", "Sample", ""}} {
		if _, err := a.tool(q); !errors.Is(err, denied) {
			t.Errorf("unexpected result for %q: %v", q.Name, err)
		}
	}
	expect(t, a, request{"install", "sample", ""}, "")
	file := a.issued.scope("dependency") + "/sample"
	check(t, b.root.WriteFile(file, []byte("corrupt"), 0600))
	if data, err := a.tool(request{"dependency", "sample", ""}); !errors.Is(err, denied) || data != "" {
		t.Fatal("read a modified dependency")
	}
	expect(t, a, request{"install", "sample", ""}, "")
	expect(t, a, request{"dependency", "sample", ""}, "synthetic dependency")
	check(t, a.transition("ready"))
	reopened := openBroker(t, path)
	delete(reopened.packages, packageKey{alice.Base, "sample"})
	next := start(t, reopened, alice, second, 2)
	_, err := next.tool(request{"dependency", "sample", ""})
	reject(t, err)
	_, err = next.tool(request{"install", "sample", ""})
	reject(t, err)
}
