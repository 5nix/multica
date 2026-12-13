package teamrepos

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

const (
	commitID = "1111111111111111111111111111111111111111"
	rootID   = "2222222222222222222222222222222222222222"
	dirID    = "3333333333333333333333333333333333333333"
	blobID   = "ce013625030ba8dba906f756967f9e9ca394464a"
)

type fileTransport struct {
	*githubStub
	prefix, token string
	objects       map[string]string
	onBlob        func()
	status        int
}

func (s *fileTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(r.URL.Path, "/repos/") {
		return s.githubStub.RoundTrip(r)
	}
	key := strings.TrimPrefix(r.URL.RequestURI(), s.prefix)
	body, ok := s.objects[key]
	if !ok || r.Method != "GET" || r.URL.Scheme != "https" || r.URL.Host != "api.github.com" || r.URL.User != nil || r.Header.Get("Authorization") != "Bearer "+s.token || r.Header.Get("X-GitHub-Api-Version") != "2026-03-10" || r.Header.Get("Accept") != "application/vnd.github+json" {
		s.t.Fatal("unexpected content request")
	}
	status := 200
	if strings.HasPrefix(key, "/git/blobs/") {
		if s.onBlob != nil {
			s.onBlob()
		}
		status = s.status
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Location": {"https://example.invalid/"}}}, nil
}

func fileFixture(t *testing.T, org bool) (*fixture, *fileTransport, Principal) {
	c, s, p, o := githubFixture(t)
	f := setup()
	f.actor.User, f.actor.Workspace = p.User, p.Workspace
	id, prefix, token, detail := int64(2), "/repos/alice/First", "fixture-user", s.detail
	if org {
		p = o
		id, prefix, token, detail = 42, "/repos/acme/Shared", "fixture-install", sharedRepo
		f.actor.Admin = true
	}
	f.install.Scope = p.Scope
	f.binding.Workspace, f.binding.Scope, f.binding.Initiator = p.Workspace, p.Scope, f.actor
	f.binding.RepositoryID, f.binding.PersonalConsent, f.binding.OrganizationApproved = id, !org, org
	f.Service = New(f, c)
	f.change(t, 0, Select, id)
	tr := &fileTransport{githubStub: s, prefix: prefix, token: token, status: 200, objects: map[string]string{
		"":                         detail,
		"/git/commits/" + commitID: `{"sha":"` + commitID + `","tree":{"sha":"` + rootID + `"}}`,
		"/git/trees/" + rootID:     `{"sha":"` + rootID + `","truncated":false,"tree":[{"path":"dir","type":"tree","mode":"040000","sha":"` + dirID + `"}]}`,
		"/git/trees/" + dirID:      `{"sha":"` + dirID + `","truncated":false,"tree":[{"path":"file","type":"blob","mode":"100644","sha":"` + blobID + `","size":6}]}`,
		"/git/blobs/" + blobID:     `{"sha":"` + blobID + `","size":6,"encoding":"base64","content":"aGVsbG8K\n"}`,
	}}
	c.client.Transport = tr
	return f, tr, p.Principal
}

type readGrantTracker struct {
	GitHubTokens
	released []string
}

func (g *readGrantTracker) ReleaseInstallationToken(token string) {
	g.released = append(g.released, token)
}

func TestReadFileGrantLifetime(t *testing.T) {
	for _, org := range []bool{false, true} {
		for _, status := range []int{200, 503} {
			t.Run(fmt.Sprintf("org=%t/status=%d", org, status), func(t *testing.T) {
				f, tr, _ := fileFixture(t, org)
				c := f.github.(*GitHubCatalog)
				g := &readGrantTracker{GitHubTokens: c.tokens}
				c.tokens = g
				tr.status = status
				tr.onBlob = func() {
					if len(g.released) != 0 {
						t.Fatal("grant expired before the blob request")
					}
				}
				data, err := f.ReadFile(t.Context(), f.binding.Claim, f.binding.RepositoryID, commitID, "dir/file")
				if (err == nil) != (status == 200) || (data != nil) != (status == 200) {
					t.Fatalf("unexpected read result: %v", err)
				}
				expected := 0
				if org {
					expected = 1
					if status == 200 {
						expected++ // The final authorization check mints its own token.
					}
				}
				if len(g.released) != expected {
					t.Fatalf("released %d grants, want %d", len(g.released), expected)
				}
				for _, token := range g.released {
					if token != "fixture-install" {
						t.Fatal("released a non-installation credential")
					}
				}
			})
		}
	}
}

func TestReadFile(t *testing.T) {
	for _, org := range []bool{false, true} {
		f, _, _ := fileFixture(t, org)
		data, err := f.ReadFile(t.Context(), f.binding.Claim, f.binding.RepositoryID, commitID, "dir/file")
		want(t, err, nil)
		if string(data) != "hello\n" {
			t.Fatal("wrong bytes")
		}
	}
}

func TestReadFileRevoked(t *testing.T) {
	f, tr, p := fileFixture(t, false)
	tr.onBlob = func() {
		done := make(chan error, 1)
		go func() { done <- f.ChangeGrant(p, func() error { return nil }) }()
		want(t, <-done, nil)
	}
	data, err := f.ReadFile(t.Context(), f.binding.Claim, 2, commitID, "dir/file")
	want(t, err, ErrDenied)
	if data != nil {
		t.Fatal("revoked read escaped")
	}
}

func TestReadFileBindingAndProviderChanges(t *testing.T) {
	for name, change := range map[string]func(*fixture, *fileTransport){
		"initiator":          func(f *fixture, _ *fileTransport) { f.binding.Initiator.Session = "other" },
		"generation":         func(f *fixture, _ *fileTransport) { f.binding.Generation++ },
		"consent":            func(f *fixture, _ *fileTransport) { f.binding.PersonalConsent = false },
		"policy reselection": func(f *fixture, tr *fileTransport) { f.change(tr.t, 1, Select, 2) },
		"user":               func(_ *fixture, tr *fileTransport) { tr.user = `{"id":2,"type":"User"}` },
		"installation": func(_ *fixture, tr *fileTransport) {
			tr.installation = strings.Replace(tr.installation, `"all"`, `"selected"`, 1)
		},
		"permission": func(_ *fixture, tr *fileTransport) {
			tr.installation = strings.Replace(tr.installation, `"read"`, `"none"`, 1)
		},
		"selection": func(_ *fixture, tr *fileTransport) { tr.repos = `{"total_count":0,"repositories":[]}` },
		"rename": func(_ *fixture, tr *fileTransport) {
			tr.repos = strings.ReplaceAll(tr.repos, "First", "New")
			tr.prefix = "/repos/alice/New"
			tr.objects[""] = repoJSON(2, "New")
		},
		"reuse": func(_ *fixture, tr *fileTransport) { tr.objects[""] = repoJSON(8, "First") },
		"pull": func(_ *fixture, tr *fileTransport) {
			tr.objects[""] = strings.Replace(tr.objects[""], "true", "false", 1)
		},
		"transfer": func(_ *fixture, tr *fileTransport) { tr.objects[""] = `{"id":2,"owner":{"id":2,"type":"User"}}` },
	} {
		t.Run(name, func(t *testing.T) {
			f, tr, _ := fileFixture(t, false)
			called := false
			tr.onBlob = func() { called = true; change(f, tr) }
			data, err := f.ReadFile(t.Context(), f.binding.Claim, 2, commitID, "dir/file")
			if !called || err != ErrDenied || data != nil {
				t.Fatal("changed access was not rejected")
			}
		})
	}
}

func TestReadFileInputs(t *testing.T) {
	f, tr, _ := fileFixture(t, false)
	before := tr.requests
	reject := func(commit, path string) {
		t.Helper()
		data, err := f.ReadFile(t.Context(), f.binding.Claim, 2, commit, path)
		if data != nil || err != ErrDenied || tr.requests != before {
			t.Fatal("unsafe input reached provider")
		}
	}
	for _, path := range []string{"", "/file", "dir/", "dir//file", "dir/../file", "./file", "dir\\file", "https://example.invalid", "a?b", "a#b", "a%2fb", "a\x00b", "a\nb", ".GiT/config", strings.Repeat("a/", 65) + "b"} {
		reject(commitID, path)
	}
	for _, commit := range []string{"main", "1234", strings.Repeat("0", 40), strings.Repeat("g", 40), commitID + "?x"} {
		reject(commit, "dir/file")
	}
	f.binding.PersonalConsent = false
	reject(commitID, "dir/file")
}

func TestReadFileWrongObjects(t *testing.T) {
	const (
		root = "/git/trees/" + rootID
		dir  = "/git/trees/" + dirID
		blob = "/git/blobs/" + blobID
	)
	for _, tc := range []struct{ name, key, from, to string }{
		{"repository", "", `"id":2`, `"id":3`},
		{"pull revoked", "", `"pull":true`, `"pull":false`},
		{"missing permission", "", `,"permissions":{"pull":true}`, ""},
		{"renamed", "", "First", "Other"},
		{"owner changed", "", "alice", "different"},
		{"commit", "/git/commits/" + commitID, commitID, dirID},
		{"tree", root, rootID, dirID},
		{"truncated", dir, "false", "true"},
		{"uncertain", dir, "false", "null"},
		{"parent symlink", root, "040000", "120000"},
		{"symlink", dir, "100644", "120000"},
		{"submodule", dir, "100644", "160000"},
		{"directory", dir, `"blob"`, `"tree"`},
		{"ambiguous", dir, `"tree":[`, `"tree":[{"path":"file"},`},
		{"wrong name", dir, `"file"`, `"other"`},
		{"large", dir, `"size":6`, `"size":1048577`},
		{"negative", dir, `"size":6`, `"size":-1`},
		{"blob id", blob, blobID, dirID},
		{"encoding", blob, "base64", "utf-8"},
		{"blob size", blob, `"size":6`, `"size":7`},
		{"bytes", blob, "aGVsbG8K", "aGVsbG8h"},
		{"base64", blob, "aGVsbG8K", "aGVsbG8!"},
		{"duplicate key", dir, `"mode":"100644"`, `"mode":"120000","mode":"100644"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, tr, _ := fileFixture(t, false)
			tr.objects[tc.key] = strings.Replace(tr.objects[tc.key], tc.from, tc.to, 1)
			if tc.key != blob {
				tr.onBlob = func() { t.Fatal("unexpected blob fetch") }
			}
			data, err := f.ReadFile(t.Context(), f.binding.Claim, 2, commitID, "dir/file")
			if data != nil || err == nil {
				t.Fatal("returned unverified data")
			}
		})
	}
}

func TestReadFileRedirect(t *testing.T) {
	f, tr, _ := fileFixture(t, false)
	tr.status = 302
	data, err := f.ReadFile(t.Context(), f.binding.Claim, 2, commitID, "dir/file")
	if data != nil || err != ErrUnavailable {
		t.Fatal("trusted redirect")
	}
}

func TestReadFileSizeBoundary(t *testing.T) {
	for size, sha := range map[int]string{0: "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391", 1048576: "9e0f96a2a253b173cb45b41868209a5d043e1437"} {
		f, tr, _ := fileFixture(t, false)
		dir := "/git/trees/" + dirID
		tr.objects[dir] = strings.NewReplacer(blobID, sha, `"size":6`, fmt.Sprintf(`"size":%d`, size), "100644", "100755").Replace(tr.objects[dir])
		tr.objects["/git/blobs/"+sha] = fmt.Sprintf(`{"sha":"%s","size":%d,"encoding":"base64","content":"%s"}`, sha, size, base64.StdEncoding.EncodeToString(make([]byte, size)))
		data, err := f.ReadFile(t.Context(), f.binding.Claim, 2, commitID, "dir/file")
		if err != nil || len(data) != size {
			t.Fatal("rejected valid file")
		}
	}
}

func TestReadFileOrganizationRevocation(t *testing.T) {
	f, tr, _ := fileFixture(t, true)
	f.binding.Initiator.Admin = false
	called := false
	tr.onBlob = func() {
		called = true
		tr.org = strings.Replace(tr.org, `"suspended_at":null`, `"suspended_at":"suspended"`, 1)
	}
	data, err := f.ReadFile(t.Context(), f.binding.Claim, 42, commitID, "dir/file")
	if !called || data != nil || err != ErrDenied {
		t.Fatal("installation suspension ignored")
	}
}

func TestReadFileAll(t *testing.T) {
	f, tr, _ := fileFixture(t, false)
	f.change(t, 1, Enable)
	f.binding.RepositoryID = 3
	tr.prefix = "/repos/alice/Second"
	tr.objects[""] = repoJSON(3, "Second")
	data, err := f.ReadFile(t.Context(), f.binding.Claim, 3, commitID, "dir/file")
	if err != nil || string(data) != "hello\n" {
		t.Fatal("new repository unavailable")
	}
	tr.installation = strings.Replace(tr.installation, `"all"`, `"selected"`, 1)
	tr.onBlob = func() { t.Fatal("read after selection narrowed") }
	data, err = f.ReadFile(t.Context(), f.binding.Claim, 3, commitID, "dir/file")
	if err != ErrDenied || data != nil {
		t.Fatal("selection narrowing ignored")
	}
}

func TestReadFileRecheckUnavailable(t *testing.T) {
	for _, status := range []int{302, 429, 503, -1} {
		f, tr, _ := fileFixture(t, false)
		tr.onBlob = func() { tr.githubStub.status = status }
		data, err := f.ReadFile(t.Context(), f.binding.Claim, 2, commitID, "dir/file")
		if err != ErrUnavailable || data != nil {
			t.Fatal("file released without a complete recheck")
		}
	}
}

func TestReadFileListingWithoutPermissions(t *testing.T) {
	f, tr, _ := fileFixture(t, false)
	tr.repos = strings.ReplaceAll(tr.repos, `,"permissions":{"pull":true}`, "")
	data, err := f.ReadFile(t.Context(), f.binding.Claim, 2, commitID, "dir/file")
	if err != nil || string(data) != "hello\n" {
		t.Fatal("missing optional listing permissions blocked verified read")
	}
}
