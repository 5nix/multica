//go:build darwin || linux

package teamexec

import (
	"encoding/json"
	"strings"
	"testing"
)

const sampleSummary = `{"goal":"Review","actions":"Drafted","result":"Verified","remaining":"Read \"done\" as text"}`

func refuseSummary(t *testing.T, a *attempt, q request) {
	t.Helper()
	data, err := a.tool(q)
	reject(t, err)
	if data != "" {
		t.Fatal("denied request returned data")
	}
}

func TestSummaryHandoff(t *testing.T) {
	path := t.TempDir()
	b := openBroker(t, path)
	check(t, b.provision(alice))
	a := start(t, b, alice, first, 1)
	save := request{"save_handoff", "", sampleSummary}
	read := request{Op: "read_handoff"}
	refuseSummary(t, a, read)
	for _, data := range []string{
		"", "{}", sampleSummary + "{}", strings.Replace(sampleSummary, "Review", "  ", 1),
		strings.Replace(sampleSummary, "Review", strings.Repeat("x", 1025), 1),
		strings.Replace(sampleSummary, "Review", `\ud800`, 1),
		strings.Replace(sampleSummary, "Review", "\xff", 1),
		strings.Replace(sampleSummary, "Review", `\u0000`, 1),
		`{"goal":"other",` + sampleSummary[1:],
		`{"command":"ignored",` + sampleSummary[1:],
		`{"history":"ignored",` + sampleSummary[1:],
		`{"Goal":"other",` + sampleSummary[1:],
	} {
		refuseSummary(t, a, request{"save_handoff", "", data})
	}
	refuseSummary(t, a, request{"save_handoff", "path", sampleSummary})
	expect(t, a, save, "")
	expect(t, a, save, "")
	refuseSummary(t, a, read)
	check(t, a.transition("lost"))
	refuseSummary(t, a, save)
	check(t, a.transition("ready"))
	reopened := openBroker(t, path)
	for _, id := range []binding{
		{"workspace", "B", "v1", "repo", "task"},
		{"workspace", "A", "v1", "other", "task"},
		{"workspace", "A", "v2", "repo", "task"},
	} {
		_, err := reopened.start(id, second, 2)
		reject(t, err)
	}
	next := start(t, reopened, alice, second, 2)
	refuseSummary(t, a, read)
	refuseSummary(t, a, save)
	refuseSummary(t, next, request{"read_handoff", "", sampleSummary})
	refuseSummary(t, next, request{"read_handoff", "path", ""})
	expect(t, next, read, sampleSummary)
	for _, id := range []binding{
		{"other", "A", "v1", "repo", "task"},
		{"workspace", "A", "v1", "repo", "other"},
		{"workspace", "B", "v1", "repo", "peer"},
	} {
		check(t, b.provision(id))
		check(t, start(t, b, id, first, 1).transition("ready"))
		refuseSummary(t, start(t, b, id, second, 2), read)
	}
	check(t, b.revoke(alice))
	refuseSummary(t, next, read)
	refuseSummary(t, next, save)
}

func TestSummaryCorruption(t *testing.T) {
	b := openBroker(t, t.TempDir())
	check(t, b.provision(alice))
	a := start(t, b, alice, first, 1)
	expect(t, a, request{"save_handoff", "", sampleSummary}, "")
	check(t, a.transition("ready"))
	next := start(t, b, alice, second, 2)
	name := "task-" + key(alice.Workspace, alice.Task)
	data, err := b.root.ReadFile(name)
	check(t, err)
	bad := []byte(strings.Replace(string(data), "Verified", "", 1))
	if !json.Valid(bad) {
		t.Fatal("invalid fixture")
	}
	check(t, b.root.WriteFile(name, bad, 0600))
	check(t, b.root.WriteFile(name+".sum", digest(bad), 0600))
	refuseSummary(t, next, request{Op: "read_handoff"})
}

func TestSummaryReplacement(t *testing.T) {
	path := t.TempDir()
	b := openBroker(t, path)
	// Exercise the largest JSON expansion for both identity and summary.
	value := strings.Repeat("<", 1024)
	id := binding{value, value, value, value, value}
	n := &node{first.Provider, value}
	b.registered[n] = *n
	check(t, b.provision(id))
	a := start(t, b, id, n, 1)
	data, err := json.Marshal(taskSummary{value, value, value, value})
	check(t, err)
	expect(t, a, request{"save_handoff", "", string(data)}, "")
	check(t, a.transition("ready"))
	next := start(t, openBroker(t, path), id, second, 2)
	read := request{Op: "read_handoff"}
	expect(t, next, read, string(data))
	expect(t, next, request{"save_handoff", "", sampleSummary}, "")
	refuseSummary(t, next, read)
	check(t, next.transition("ready"))
	last := start(t, b, id, first, 3)
	expect(t, last, read, sampleSummary)
	refuseSummary(t, next, request{"save_handoff", "", string(data)})
	expect(t, last, read, sampleSummary)
}
