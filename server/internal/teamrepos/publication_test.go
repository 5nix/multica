package teamrepos

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type publicationStub struct {
	*githubStub
	orgSource                     bool
	operation                     Operation
	head, fault                   string
	mutations                     int
	releasedWrites, releasedReads int
	onTarget, onDispatch          func()
}

func (s *publicationStub) WriteInstallationToken(_ context.Context, r GitHubRegistration, id int64, op Operation) (string, error) {
	if !s.orgSource || id != 42 || r.InstallationID != 20 || op != s.operation {
		s.t.Fatal("wrong write scope")
	}
	return "fixture-scoped", nil
}
func (s *publicationStub) PullRequestReadToken(_ context.Context, r GitHubRegistration, id int64) (string, error) {
	if !s.orgSource || id != 42 || r.InstallationID != 20 || s.operation != CreatePR {
		s.t.Fatal("wrong inspection scope")
	}
	return "fixture-inspect", nil
}

func (s *publicationStub) ReleaseInstallationToken(token string) {
	switch token {
	case "fixture-install":
		if !s.orgSource {
			s.t.Fatal("released an installation token for a personal source")
		}
	case "fixture-scoped":
		s.releasedWrites++
	case "fixture-inspect":
		s.releasedReads++
	default:
		s.t.Fatal("released a credential outside the single-repository grant")
	}
}

func (s *publicationStub) RoundTrip(r *http.Request) (*http.Response, error) {
	auth := r.Header.Get("Authorization")
	if r.URL.Path != "/graphql" {
		if auth == "Bearer fixture-scoped" {
			if r.URL.Path != "/installation/repositories" && r.URL.Path != "/repos/acme/Shared" {
				s.t.Fatal("unexpected use of scoped token")
			}
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer fixture-install")
		}
		resp, err := s.githubStub.RoundTrip(r)
		if err == nil && strings.HasPrefix(r.URL.Path, "/repos/") {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			body := strings.Replace(string(b), `"permissions":{"pull":true}`, `"node_id":"repo","permissions":{"pull":true,"push":true}`, 1)
			resp.Body = io.NopCloser(strings.NewReader(body))
		}
		return resp, err
	}
	defer r.Body.Close()
	var q struct {
		Query     string
		Variables struct {
			ID, Head, Base string
			Input          map[string]any
		}
	}
	if r.URL.String() != "https://api.github.com/graphql" || r.Method != "POST" || r.GetBody != nil || json.NewDecoder(r.Body).Decode(&q) != nil {
		s.t.Fatal("unsafe graph request")
	}
	name, token := "alice/First", "fixture-user"
	if s.orgSource {
		name, token = "acme/Shared", "fixture-install"
		switch q.Query {
		case commitMutation, draftMutation:
			token = "fixture-scoped"
		case draftsQuery:
			token = "fixture-inspect"
		}
	}
	if s.orgSource && q.Query == targetQuery && auth == "Bearer fixture-scoped" {
		token = "fixture-scoped"
	}
	if auth != "Bearer "+token {
		s.t.Fatal("wrong graph token")
	}
	draft := `{"number":3,"isDraft":true,"headRefName":"feature","baseRefName":"main","headRefOid":"` + commitID + `","baseRefOid":"` + rootID + `","headRepository":{"id":"repo"},"repository":{"id":"repo"}}`
	draft = strings.Replace(draft, commitID, s.head, 1)
	var data string
	v := q.Variables
	switch q.Query {
	case targetQuery:
		head := `{"id":"r","name":"feature","target":{"oid":"` + s.head + `"}}`
		base, baseName := head, "feature"
		if s.operation == CreatePR {
			base, baseName = `{"id":"b","name":"main","target":{"oid":"`+rootID+`"}}`, "main"
		}
		if v.ID != "repo" || v.Head != "refs/heads/feature" || v.Base != "refs/heads/"+baseName {
			s.t.Fatal("wrong refs")
		}
		if s.onTarget != nil {
			s.onTarget()
		}
		data = fmt.Sprintf(`{"node":{"id":"repo","nameWithOwner":%q,"head":%s,"base":%s}}`, name, head, base)
	case draftsQuery:
		if v.ID != "repo" || v.Head != "feature" || v.Base != "main" {
			s.t.Fatal("wrong inspection")
		}
		data = `{"node":{"id":"repo","pullRequests":{"nodes":[` + draft + `]}}}`
	case commitMutation, draftMutation:
		s.mutations++
		if s.onDispatch != nil {
			s.onDispatch()
		}
		in := v.Input
		nonce, _ := in["clientMutationId"].(string)
		if nonce == "" {
			s.t.Fatal("missing correlation")
		}
		if s.fault == "nonce" {
			nonce = "other"
		}
		if q.Query == commitMutation {
			encoded, _ := json.Marshal(in["fileChanges"])
			if s.operation != Push || in["expectedHeadOid"] != commitID || in["branch"].(map[string]any)["id"] != "r" || string(encoded) != `{"additions":[{"contents":"AP8=","path":"a.bin"}],"deletions":[{"path":"old"}]}` {
				s.t.Fatal("unexpected commit")
			}
			s.head = dirID
			data = fmt.Sprintf(`{"createCommitOnBranch":{"clientMutationId":%q,"ref":{"id":"r","name":"feature"},"commit":{"oid":%q,"repository":{"id":"repo"},"parents":{"nodes":[{"oid":%q}]}}}}`, nonce, dirID, commitID)
		} else {
			if s.operation != CreatePR || in["draft"] != true || in["headRepositoryId"] != "repo" || in["repositoryId"] != "repo" || in["baseRefName"] != "main" || in["headRefName"] != "feature" || in["title"] != "approved change" || in["body"] != "summary" {
				s.t.Fatal("unexpected PR")
			}
			data = fmt.Sprintf(`{"createPullRequest":{"clientMutationId":%q,"pullRequest":%s}}`, nonce, draft)
		}
		switch s.fault {
		case "lost":
			return nil, io.ErrUnexpectedEOF
		case "wrong parent":
			data = strings.Replace(data, commitID, rootID, 1)
		case "moving head":
			s.head = dirID
			data = strings.Replace(data, commitID, dirID, 1)
		case "changed base":
			data = strings.Replace(data, rootID, dirID, 1)
		case "duplicate":
			data += `,"data":{}`
		case "partial":
			data += `,"errors":[{}]`
		}
	default:
		s.t.Fatal("unexpected query")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":` + data + `}`)), Header: http.Header{}}, nil
}

func publicationFixture(t *testing.T, org bool, op Operation) (*fixture, *publicationStub, Publication, func()) {
	t.Helper()
	c, stub, personal, organization := githubFixture(t)
	stub.installation = strings.Replace(stub.installation, `"contents":"read"`, `"contents":"write","pull_requests":"write"`, 1)
	stub.org = strings.Replace(stub.org, `"contents":"write"`, `"contents":"write","pull_requests":"write"`, 1)
	s := &publicationStub{githubStub: stub, orgSource: org, operation: op, head: commitID}
	c.client.Transport = s
	c.tokens = s
	f := setup()
	reg := personal
	if org {
		reg = organization
		f.binding.RepositoryID = 42
	}
	f.actor.User, f.actor.Workspace, f.actor.Admin = personal.User, reg.Workspace, org
	f.install.Scope = reg.Scope
	b := &f.binding
	b.Workspace, b.Initiator, b.Scope = reg.Workspace, f.actor, reg.Scope
	b.OrganizationApproved, b.PersonalConsent, b.Operation, b.EffectID = org, !org, op, "one"
	p := Publication{Operation: op, Branch: "feature", ExpectedHead: commitID, Title: "approved change", Body: "summary"}
	if op == Push {
		p.Files = []FileChange{{Path: "a.bin", Content: []byte{0, 255}}, {Path: "old", Delete: true}}
	} else {
		p.Base, p.ExpectedBase, p.TrackBranchUpdates = "main", rootID, true
	}
	var err error
	b.ApprovedWrite, err = p.Digest(*b)
	want(t, err, nil)
	dir := filepath.Join(t.TempDir(), "state")
	open := func() {
		f.Service, err = NewLocal(f, c, dir)
		want(t, err, nil)
	}
	open()
	t.Cleanup(func() { want(t, f.Close(), nil) })
	f.change(t, 0, Select, b.RepositoryID)
	return f, s, p, func() {
		want(t, f.Close(), nil)
		raw, err := os.ReadFile(filepath.Join(dir, stateName))
		want(t, err, nil)
		for _, sensitive := range []string{"fixture-", p.Title, p.Body, "a.bin", "AP8="} {
			if strings.Contains(string(raw), sensitive) {
				t.Fatal("private material on disk")
			}
		}
		open()
		b.Task, b.Runtime, b.Generation = "successor", "other", 2
	}
}

func TestPublicationOnceAcrossHandoff(t *testing.T) {
	for _, org := range []bool{false, true} {
		for _, op := range []Operation{Push, CreatePR} {
			for _, fault := range []string{"", "lost", "nonce", "partial", "duplicate", "wrong parent", "changed base"} {
				if fault == "wrong parent" && op != Push || fault == "changed base" && op != CreatePR {
					continue
				}
				t.Run(fmt.Sprintf("org=%t/%s/%s", org, op, fault), func(t *testing.T) {
					f, s, p, restart := publicationFixture(t, org, op)
					s.fault = fault
					b := &f.binding
					ctx := t.Context()
					_, err := f.InspectPublication(ctx, b.Claim, b.RepositoryID, p)
					want(t, err, ErrDenied)
					s.onDispatch = func() { _, err := f.Publish(ctx, b.Claim, b.RepositoryID, p); want(t, err, ErrUncertain) }
					result, err := f.Publish(ctx, b.Claim, b.RepositoryID, p)
					replayErr := ErrDuplicate
					if fault != "" {
						want(t, err, ErrUncertain)
						replayErr = ErrUncertain
						if result != (PublicationResult{}) {
							t.Fatal("uncertain result disclosed")
						}
					} else {
						want(t, err, nil)
						if op == Push && result.Commit != dirID || op == CreatePR && result.PullRequest != 3 {
							t.Fatal("missing confirmed result")
						}
					}
					if (org && s.releasedWrites != 1) || (!org && s.releasedWrites != 0) {
						t.Fatalf("write releases after dispatch: %d", s.releasedWrites)
					}
					restart()
					for range 2 {
						obs, err := f.InspectPublication(ctx, b.Claim, b.RepositoryID, p)
						want(t, err, nil)
						if obs.Confirmed != (fault == "") || obs.ObservedHead != s.head || op == CreatePR && obs.MatchingDraft != 3 {
							t.Fatal(obs)
						}
						_, err = f.Publish(ctx, b.Claim, b.RepositoryID, p)
						want(t, err, replayErr)
					}
					if org && op == CreatePR && s.releasedReads != 2 {
						t.Fatalf("draft inspection releases: %d", s.releasedReads)
					}
					p.Title = "different approval"
					b.ApprovedWrite, err = p.Digest(*b)
					want(t, err, nil)
					_, err = f.Publish(ctx, b.Claim, b.RepositoryID, p)
					want(t, err, ErrDenied)
					if s.mutations != 1 {
						t.Fatal(s.mutations)
					}
				})
			}
		}
	}
}

func TestPublicationPreflightAndRevocation(t *testing.T) {
	f, s, p, _ := publicationFixture(t, false, Push)
	ctx, b := t.Context(), &f.binding
	send := func(expected error) {
		t.Helper()
		_, err := f.Publish(ctx, b.Claim, b.RepositoryID, p)
		want(t, err, expected)
	}
	before := s.requests
	p.Files[0].Content[0] = 1
	send(ErrDenied)
	p.Files[0].Content[0] = 0
	b.PersonalConsent = false
	send(ErrDenied)
	b.PersonalConsent = true
	if before != s.requests {
		t.Fatal("unapproved request sent")
	}
	s.head = rootID
	send(ErrStale)
	s.head = commitID
	good := s.installation
	s.installation = strings.Replace(good, `"contents":"write"`, `"contents":"read"`, 1)
	send(ErrDenied)
	s.installation = good
	s.onTarget = func() { b.Generation++ }
	send(ErrDenied)
	if s.mutations != 0 {
		t.Fatal("revoked before dispatch")
	}
	s.onTarget = func() { p.Files[0].Content[0] = 1 }
	s.onDispatch = func() { b.PersonalConsent = false }
	send(ErrDuplicate)
	if s.mutations != 1 {
		t.Fatal("missing mutation")
	}
	p.Files[0].Content[0] = 0
	b.PersonalConsent = true
	send(ErrDuplicate)
	s.onTarget = func() { b.Generation++ }
	obs, err := f.InspectPublication(ctx, b.Claim, b.RepositoryID, p)
	want(t, err, ErrDenied)
	if obs != (PublicationObservation{}) {
		t.Fatal("disclosed observation")
	}
}

func TestPublicationLimits(t *testing.T) {
	_, _, p, _ := publicationFixture(t, false, Push)
	for _, ref := range []string{"HEAD", "-c", "refs/heads/x", "a/../x", "a.lock", "a/.b", "a\tb", "a@{b", "x:y", "x..y", "a//b", "a."} {
		if validBranch(ref) {
			t.Fatal(ref)
		}
	}
	for _, path := range []string{"../secret", "/file", "a/.Git/config", ".GITHUB/workflows/run.yml", "old", "a\\b"} {
		p.Files[0].Path = path
		if p.valid() {
			t.Fatal(path)
		}
	}
	p.Files[0].Path = "binary"
	p.Files[0].Content = make([]byte, maxFileSize)
	if !p.valid() {
		t.Fatal("exact size")
	}
	p.Files = append(p.Files, FileChange{Path: "extra", Content: []byte{1}})
	if p.valid() {
		t.Fatal("aggregate size")
	}
}

func TestPublicationDraftMove(t *testing.T) {
	f, s, p, _ := publicationFixture(t, true, CreatePR)
	b := &f.binding
	s.onTarget = func() { s.head = dirID }
	_, err := f.Publish(t.Context(), b.Claim, b.RepositoryID, p)
	want(t, err, ErrStale)
	if s.releasedWrites != 1 {
		t.Fatal("stale draft retained the write token")
	}
	if s.mutations != 0 {
		t.Fatal("branch change detected too late")
	}
}

func TestPublicationPostDispatchWithdrawal(t *testing.T) {
	f, s, p, restart := publicationFixture(t, true, Push)
	b := &f.binding
	s.onDispatch = func() { b.OrganizationApproved = false }
	result, err := f.Publish(t.Context(), b.Claim, b.RepositoryID, p)
	want(t, err, ErrDuplicate)
	if s.releasedWrites != 1 {
		t.Fatal("withdrawal retained the write token")
	}
	if result != (PublicationResult{}) {
		t.Fatal("returned outcome after withdrawal")
	}
	restart()
	b.OrganizationApproved = true
	_, err = f.Publish(t.Context(), b.Claim, b.RepositoryID, p)
	want(t, err, ErrDuplicate)
	if s.mutations != 1 {
		t.Fatal("duplicate mutation")
	}
}

func TestPublicationCompletionStorageFailure(t *testing.T) {
	f, s, p, restart := publicationFixture(t, true, Push)
	b := &f.binding
	s.onDispatch = func() { want(t, f.local.root.Mkdir(tempName, 0700), nil) }
	_, err := f.Publish(t.Context(), b.Claim, b.RepositoryID, p)
	want(t, err, ErrUncertain)
	want(t, f.local.root.Remove(tempName), nil)
	restart()
	obs, err := f.InspectPublication(t.Context(), b.Claim, b.RepositoryID, p)
	want(t, err, nil)
	if obs.Confirmed || obs.ObservedHead != dirID {
		t.Fatal(obs)
	}
	_, err = f.Publish(t.Context(), b.Claim, b.RepositoryID, p)
	want(t, err, ErrUncertain)
	if s.mutations != 1 {
		t.Fatal("duplicate mutation")
	}
}

func TestPublicationDraftTracksRefsOnlyWithConsent(t *testing.T) {
	f, s, p, restart := publicationFixture(t, true, CreatePR)
	b := &f.binding
	p.TrackBranchUpdates = false
	_, err := p.Digest(*b)
	want(t, err, ErrDenied)
	p.TrackBranchUpdates = true
	s.fault = "moving head"
	_, err = f.Publish(t.Context(), b.Claim, b.RepositoryID, p)
	want(t, err, ErrUncertain)
	restart()
	obs, err := f.InspectPublication(t.Context(), b.Claim, b.RepositoryID, p)
	want(t, err, nil)
	if obs.DivergedDraft != 3 || obs.MatchingDraft != 0 || obs.Confirmed || obs.ObservedHead != dirID {
		t.Fatal(obs)
	}
	_, err = f.Publish(t.Context(), b.Claim, b.RepositoryID, p)
	want(t, err, ErrUncertain)
	if s.mutations != 1 {
		t.Fatal("repeated draft")
	}
}
