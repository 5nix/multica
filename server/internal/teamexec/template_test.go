//go:build darwin || linux

package teamexec

import (
	"errors"
	"testing"
)

var source = templateSource{"workspace", "reviewed"}

func grantFor(id binding) templateGrant {
	return templateGrant{personalInstance{source, id.User}, 1, id.User, true, true, true}
}

func fixtureGate(t *testing.T, ids ...binding) *templateGate {
	t.Helper()
	b := openBroker(t, t.TempDir())
	g := newTemplateGate(b)
	fields := map[string]string{"instructions": "summarize"}
	check(t, g.review(source, 1, fields, *first, 1))
	fields["instructions"] = "changed"
	if g.reviews[source].instructions != "summarize" {
		t.Fatal("mutable review")
	}
	for _, id := range ids {
		check(t, b.provision(id))
		check(t, g.setShared(grantFor(id).instance, true))
		check(t, g.setGrant(id, grantFor(id)))
		a := start(t, b, id, first, 1)
		expect(t, a, request{"write", "file", id.User + " file"}, "")
		expect(t, a, request{"write", "output", id.User + " output"}, "")
		expect(t, a, request{"log", "run", id.User + " log"}, "")
		check(t, a.transition("ready"))
	}
	return g
}

var reads = []request{{Op: "read", Name: "file"}, {Op: "output"}, {Op: "log", Name: "run"}}

func denyReads(t *testing.T, g *templateGate, user string, r *templateRun) {
	t.Helper()
	for _, q := range reads {
		got, err := g.read(user, r, q)
		reject(t, err)
		if got != "" {
			t.Fatal("leaked data")
		}
	}
}

func TestTemplateReviewAndEntry(t *testing.T) {
	g := fixtureGate(t, alice)
	for _, field := range []string{"secret", "script", "MCP", "history", "memory", "directory", "unknown"} {
		reject(t, g.review(source, 2, map[string]string{"instructions": "ok", field: "private"}, *first, 1))
	}
	reject(t, g.review(source, 1, map[string]string{"instructions": "edited"}, *first, 1))
	for _, entry := range []string{"", "automation", "comment", "merge", "reassign", "subtask"} {
		_, err := g.start("A", entry, alice, source, 1, first, 2)
		reject(t, err)
	}
	for _, n := range []*node{nil, {"fake-a", "shared"}, second, other} {
		_, err := g.start("A", "personal", alice, source, 1, n, 2)
		reject(t, err)
	}
	for _, user := range []string{"", "author", "runtime-owner", "B"} {
		_, err := g.start(user, "personal", alice, source, 1, first, 2)
		reject(t, err)
	}
	r, err := g.start("A", "personal", alice, source, 1, first, 2)
	check(t, err)
	for _, user := range []string{"", "author", "runtime-owner", "B"} {
		denyReads(t, g, user, r)
	}
	for _, op := range []string{"write", "install", "history", "cache", "dependency", "shell", "log", "read", "output"} {
		_, err := g.read("A", r, request{op, "run", "overwrite"})
		reject(t, err)
	}
	for _, op := range []string{"write", "install", "history", "cache", "dependency", "shell"} {
		_, err := g.read("A", r, request{Op: op, Name: "run"})
		reject(t, err)
	}
	check(t, g.review(source, 2, map[string]string{"instructions": "new"}, *first, 1))
	denyReads(t, g, "A", r)
	_, err = g.start("A", "personal", alice, source, 1, first, 3)
	reject(t, err)
	_, err = g.start("A", "personal", alice, source, 2, first, 3)
	reject(t, err)
	p := grantFor(alice)
	p.version = 2
	check(t, g.setGrant(alice, p))
	next, err := g.start("A", "personal", alice, source, 2, first, 3)
	check(t, err)
	if next.instance != r.instance {
		t.Fatal("version changed instance identity")
	}
}

func TestTemplateRevocation(t *testing.T) {
	for name, change := range map[string]func(*templateGrant){
		"unknown":    func(p *templateGrant) { p.contextOwner = "" },
		"foreign":    func(p *templateGrant) { p.contextOwner = "B" },
		"public":     func(p *templateGrant) { p.exclusive = false },
		"candidate":  func(p *templateGrant) { p.candidateAllowed = false },
		"repository": func(p *templateGrant) { p.repositoryAllowed = false },
	} {
		t.Run(name, func(t *testing.T) {
			g := fixtureGate(t, alice)
			r, err := g.start("A", "personal", alice, source, 1, first, 2)
			check(t, err)
			p := grantFor(alice)
			change(&p)
			check(t, g.setGrant(alice, p))
			denyReads(t, g, "A", r)
			_, err = g.start("A", "personal", alice, source, 1, first, 3)
			reject(t, err)
			check(t, g.setGrant(alice, grantFor(alice)))
			_, err = g.start("A", "personal", alice, source, 1, first, 3)
			check(t, err)
			denyReads(t, g, "A", r)
			_, err = r.attempt.tool(reads[0])
			reject(t, err)
		})
	}
}

func TestTemplateSharedLimit(t *testing.T) {
	bob := binding{"workspace", "B", "v1", "repo", "task-b"}
	g := fixtureGate(t, alice, bob)
	type result struct {
		run *templateRun
		err error
	}
	results := make(chan result, 2)
	for _, id := range []binding{alice, bob} {
		go func() {
			r, err := g.start(id.User, "personal", id, source, 1, first, 2)
			results <- result{r, err}
		}()
	}
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	check(t, a.err)
	if !errors.Is(b.err, denied) || b.run != nil {
		t.Fatal("source limit bypassed")
	}
	peer := bob
	if a.run.instance.user == bob.User {
		peer = alice
	}
	denyReads(t, g, peer.User, a.run)
	check(t, g.finish(a.run))
	next, err := g.start(peer.User, "personal", peer, source, 1, first, 2)
	check(t, err)
	if next.instance == a.run.instance {
		t.Fatal("shared instance")
	}
	for i, q := range reads {
		got, err := g.read(peer.User, next, q)
		check(t, err)
		if got != peer.User+[]string{" file", " output", " log"}[i] {
			t.Fatalf("unexpected %q", got)
		}
	}
	check(t, g.b.revoke(peer))
	denyReads(t, g, peer.User, next)
}
func TestTemplateUnshareAcrossTasks(t *testing.T) {
	otherTask := alice
	otherTask.Task = "another"
	g := fixtureGate(t, alice, otherTask)
	check(t, g.review(source, 2, map[string]string{"instructions": "summarize"}, *first, 2))
	p := grantFor(alice)
	p.version = 2
	var runs []*templateRun
	for _, id := range []binding{alice, otherTask} {
		check(t, g.setGrant(id, p))
		r, err := g.start("A", "personal", id, source, 2, first, 2)
		check(t, err)
		runs = append(runs, r)
	}
	check(t, g.setShared(p.instance, false))
	for _, r := range runs {
		denyReads(t, g, "A", r)
		_, err := g.start("A", "personal", r.attempt.issued.Binding, source, 2, first, 3)
		reject(t, err)
	}
	check(t, g.setShared(p.instance, true))
	for _, r := range runs {
		denyReads(t, g, "A", r)
	}
}
