//go:build !windows

package daemon

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamFallbackRunner(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	fake := filepath.Join(t.TempDir(), "traecli")
	const script = `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      if test -f repo/identity.txt; then
        case "$line" in *'"readTextFile":true'*'"writeTextFile":true'*) ;; *) exit 2 ;; esac
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"mcpCapabilities":{"http":true,"sse":true}}}}\n' "$id" ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"ses_new"}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      if test -f repo/identity.txt; then
        test ! -e repo/.env || exit 3
        printf private > repo/.env
        printf '{"jsonrpc":"2.0","id":898,"method":"fs/read_text_file","params":{"sessionId":"ses_new","path":"%s/repo/draft.md"}}\n' "$PWD"
        IFS= read -r missing || exit 14
        case "$missing" in *'"error"'*'"Project file not found"'*) ;; *) echo "missing draft not reported" >&2; exit 15 ;; esac
        printf '{"jsonrpc":"2.0","id":899,"method":"fs/read_text_file","params":{"sessionId":"ses_new","path":"%s/repo/identity.txt","line":1,"limit":1}}\n' "$PWD"
        IFS= read -r body || exit 4
        case "$body" in
          *'"content":"base"'*) next=primary ;;
          *'"content":"primary"'*) next=primarybackup ;;
          *) exit 4 ;;
        esac
        printf '{"jsonrpc":"2.0","id":900,"method":"fs/write_text_file","params":{"sessionId":"ses_new","path":"%s/repo/identity.txt","content":"%s"}}\n' "$PWD" "$next"
        IFS= read -r ack || exit 5
        case "$ack" in *'"result":{}'*) ;; *) exit 6 ;; esac
        printf '{"jsonrpc":"2.0","id":901,"method":"fs/read_text_file","params":{"sessionId":"ses_new","path":"%s/repo/identity.txt"}}\n' "$PWD"
        IFS= read -r body || exit 7
        case "$body" in *'"content":"'"$next"'"'*) ;; *) exit 8 ;; esac
      fi
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses_new","update":{"sessionUpdate":"usage_update","used":1,"size":32}}}'
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"Internal error","data":{"message":"stream disconnected before completion: llm response empty stream","trae_stream_errors":[{"trae_error_info":{"response_stream_disconnected":{"http_status_code":null}}}]}}}\n' "$id"
      exit 0 ;;
  esac
done
`
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := createNamedDaemonTestRepo(t, "base")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runDaemonTestGit(t, "-C", repo, "add", ".gitignore")
	runDaemonTestGit(t, "-C", repo, "commit", "-m", "Ignore local settings")
	ref := runDaemonTestGit(t, "-C", repo, "rev-parse", "HEAD")
	initial := &protocol.ProjectHandoff{Checkout: protocol.ProjectCheckout{ProjectID: "89afcefd-bd2a-46b2-a8e6-c3bf813b77b5", ResourceID: "409118d9-6147-4511-aa81-a5dcb7e6600b", URL: repo, Ref: ref}}
	var sourceDir string
	for _, tc := range []struct {
		name   string
		mutate func(*Task)
	}{
		{"supported", nil},
		{"project direct write", nil},
		{"project denied read", nil},
		{"project staged change", nil},
		{"project untracked file", nil},
		{"project start denied", nil},
		{"project handoff", nil},
		{"project claude quota", nil},
		{"project unconnected bot", func(task *Task) {
			task.AgentGitIdentityMode = "bot"
			task.InitiatorID, task.RuntimeOwnerID = "member", "owner"
		}},
		{"project default branch", nil},
		{"project named branch", nil},
		{"legacy", func(task *Task) { task.ExecutionReleaseSupported = false }},
		{"unfenced start", func(task *Task) { task.StartClaimSupported = false }},
		{"project", func(task *Task) { task.ProjectID = "project" }},
		{"repos", func(task *Task) { task.Repos = []RepoData{{}} }},
		{"custom environment", func(task *Task) { task.Agent.CustomEnv = map[string]string{"TEST_VALUE": "fixture"} }},
		{"prior work", func(task *Task) { task.PriorWorkDir = filepath.Join(t.TempDir(), "missing") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transfer := strings.HasPrefix(tc.name, "project ")
			work := &protocol.ProjectHandoff{Checkout: initial.Checkout}
			switch tc.name {
			case "project default branch":
				work.Checkout.Ref = ""
			case "project named branch":
				work.Checkout.Ref = "main"
			}
			handoff := tc.name == "project handoff" || strings.HasSuffix(tc.name, " branch")
			executable := fake
			provider := "traecli"
			if tc.name == "project claude quota" || tc.name == "project unconnected bot" {
				provider = "claude"
				executable = filepath.Join(t.TempDir(), "claude")
				const limit = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.100 (Claude Code)"; exit 0; fi
IFS= read -r line
cat <<'JSON'
{"type":"result","subtype":"success","is_error":true,"session_id":"s","result":"You've hit your limit · resets 5pm (UTC)"}
JSON
exit 1
`
				if err := os.WriteFile(executable, []byte(limit), 0700); err != nil {
					t.Fatal(err)
				}
			}
			deniedRead := tc.name == "project denied read"
			if deniedRead || tc.name == "project direct write" || tc.name == "project untracked file" || tc.name == "project staged change" {
				executable = filepath.Join(t.TempDir(), "traecli")
				extra := "printf unknown >> repo/identity.txt"
				if deniedRead {
					extra = `printf '{"jsonrpc":"2.0","id":902,"method":"fs/read_text_file","params":{"sessionId":"ses_new","path":"%s/repo/.env"}}\n' "$PWD"
        IFS= read -r denied || exit 9
        case "$denied" in *'private'*|*'"result"'*) exit 10 ;; *'"error"'*) ;; *) exit 11 ;; esac`
				}
				if tc.name == "project staged change" {
					extra = "git -C repo add identity.txt || exit 7"
				}
				if tc.name == "project untracked file" {
					extra = "printf unknown > repo/extra.txt"
				}
				if err := os.WriteFile(executable, []byte(strings.Replace(script, "exit 8 ;; esac", "exit 8 ;; esac\n        "+extra, 1)), 0700); err != nil {
					t.Fatal(err)
				}
			}
			run := func(backup bool) {
				const agentID = "145b39bb-469b-4776-a1e9-10af2055dbb9"
				task := Task{
					ID:          "71e45692-4063-40ce-98cc-ab6e3a1853eb",
					WorkspaceID: "a67b89e6-43f1-43d9-abec-233ee849c972",
					IssueID:     "7c690c48-ba59-40cc-aad9-32853c6c0343",
					RuntimeID:   "18d1e9dd-acc5-4567-b279-f1747e46e06f",
					AgentID:     agentID, Agent: &AgentData{ID: agentID, Name: "test"},
					AuthToken:                 "mat_test",
					DispatchedAt:              "2026-01-02T03:04:05.123456Z",
					StartClaimSupported:       true,
					ExecutionReleaseSupported: true,
				}
				if tc.mutate != nil {
					tc.mutate(&task)
				}

				if transfer {
					if backup {
						task.ID = "265964a6-91ad-42d9-9449-82656ded3a6e"
						task.RuntimeID = "fde91a3f-0ef6-4bb6-969c-6cbb60d82074"
					}
					task.ProjectID = work.Checkout.ProjectID
					task.Repos = []RepoData{{URL: repo, Ref: work.Checkout.Ref}}
					resource, _ := json.Marshal(task.Repos[0])
					task.ProjectResources = []ProjectResourceData{{ID: work.Checkout.ResourceID, ResourceType: "github_repo", ResourceRef: resource}}
					task.ProjectHandoff = work
				}
				workspaces := t.TempDir()
				lockWriter := func() (*execenv.EnvRootClaim, error) {
					root, err := execenv.ResolveRootDir(taskRootDirParams(workspaces, task))
					if err != nil {
						return nil, err
					}
					dir, err := os.OpenRoot(workspaces)
					if err != nil {
						return nil, err
					}
					defer dir.Close()
					rel, err := filepath.Rel(workspaces, root)
					if err != nil {
						return nil, err
					}
					claim, _, err := execenv.LockEnvRootForReuse(dir, rel, root)
					return claim, err
				}
				failures := make(chan map[string]any, 1)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if transfer && strings.HasSuffix(r.URL.Path, "/start") {
						if tc.name == "project start denied" {
							http.Error(w, "denied", http.StatusConflict)
							return
						}
						competing, err := lockWriter()
						if competing != nil {
							competing.Release()
						}
						if !errors.Is(err, execenv.ErrEnvRootBusy) {
							t.Errorf("missing writer exclusion at launch: %v", err)
						}
					}
					if r.Method == http.MethodPost && r.URL.Path == "/api/daemon/tasks/"+task.ID+"/fail" {
						var body map[string]any
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Error(err)
						}
						select {
						case failures <- body:
						default:
							t.Error("duplicate failure report")
						}
					}
					_, _ = io.WriteString(w, "{}")
				}))
				defer srv.Close()
				logger := slog.New(slog.NewTextHandler(io.Discard, nil))
				d := &Daemon{
					client: NewClient(srv.URL), logger: logger,
					workspaces:     make(map[string]*workspaceState),
					runtimeIndex:   map[string]Runtime{task.RuntimeID: {ID: task.RuntimeID, Provider: provider}},
					activeEnvRoots: make(map[string]int),
					cfg: Config{
						WorkspacesRoot: workspaces, AgentTimeout: 5 * time.Second, ServerBaseURL: srv.URL,
						Agents: map[string]AgentEntry{provider: {Path: executable}},
					},
				}
				if transfer {
					d.repoCache = repocache.New(t.TempDir(), logger)
					d.workspaces[task.WorkspaceID] = newWorkspaceState(task.WorkspaceID, nil, "v1", nil, nil)
					defer d.waitBackgroundSyncs()
				}
				result, err := d.runTask(t.Context(), task, provider, 0, logger)
				if tc.name == "project start denied" {
					d.waitBackgroundSyncs()
					if err == nil || d.repoCache.Lookup(task.WorkspaceID, repo) != "" {
						t.Fatal("rejected start prepared the project")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "project unconnected bot" {
					if result.Status != "blocked" || result.executionRelease != nil || result.WorkDir == "" {
						t.Fatal("unconnected member task received a checkout grant")
					}
					if _, err := os.Stat(filepath.Join(result.WorkDir, "repo")); !os.IsNotExist(err) {
						t.Fatal("automatic checkout exposed an unconnected repository")
					}
					return
				}
				if provider == "claude" {
					if result.Status != "blocked" || result.executionRelease == nil || !result.NoToolCallsStarted || result.executionRelease.ProjectHandoff.Digest() != initial.Digest() {
						t.Fatalf("quota release missing or checkout changed: %+v", result)
					}
					return
				}
				if result.Status != "blocked" || !strings.Contains(result.Comment, "stream disconnected before completion") || result.NoToolCallsStarted == deniedRead {
					t.Fatalf("unexpected disconnect or tool history: %+v", result)
				}
				d.reportTaskResult(t.Context(), task, result, logger)
				var body map[string]any
				select {
				case body = <-failures:
				default:
					t.Fatal("missing failure report")
				}
				assertTerminalClaim(t, body, task)
				if result.WorkDir == "" || body["work_dir"] != result.WorkDir || (body["no_tool_calls_started"] == true) == deniedRead {
					t.Fatalf("work dir = %q, failure report = %v", result.WorkDir, body)
				}
				if tc.mutate != nil || (transfer && !handoff) {
					if _, ok := body["execution_release"]; ok {
						t.Fatalf("unexpected release: %v", body)
					}
					return
				}
				if transfer {
					data, err := json.Marshal(body["execution_release"])
					var released protocol.TaskExecutionRelease
					if err != nil || json.Unmarshal(data, &released) != nil || !released.ProjectHandoff.Valid() || len(released.ProjectHandoff.Files) != 1 {
						t.Fatal("missing project transfer")
					}
					work = released.ProjectHandoff
					want := "primary"
					if backup {
						want += "backup"
						if sourceDir == "" || sourceDir == result.WorkDir {
							t.Fatal("backup reused the source directory")
						}
					} else {
						sourceDir = result.WorkDir
					}
					if string(work.Files[0].Content) != want || work.Files[0].Path != "identity.txt" {
						t.Fatal("lost project edits or included a private file")
					}
					after, err := lockWriter()
					if err != nil {
						t.Fatalf("writer not released: %v", err)
					}
					after.Release()
				}
				meta, err := execenv.ReadGCMeta(result.EnvRoot)
				if err != nil || meta == nil || meta.TaskID != task.ID || meta.IssueID != task.IssueID {
					t.Fatalf("missing final metadata: %+v, %v", meta, err)
				}
				release, _ := body["execution_release"].(map[string]any)
				if release["runtime_id"] != task.RuntimeID || release["dispatched_at"] != task.DispatchedAt || release["scratch_task_id"] != task.ID || release["process_stopped"] != true || release["writer_released"] != true {
					t.Fatalf("missing or invalid execution release: %v", body)
				}
			}
			run(false)
			if handoff {
				run(true)
			}
		})
	}
}

func TestTeamProjectBranchHistory(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := createNamedDaemonTestRepo(t, "base")
	git := func(args ...string) string {
		t.Helper()
		return runDaemonTestGit(t, append([]string{"-C", repo}, args...)...)
	}
	const remote = "refs/remotes/origin/main"
	prior := git("rev-parse", "HEAD")
	git("commit", "--allow-empty", "-m", "Start task")
	start := git("rev-parse", "HEAD")
	git("update-ref", remote, start)
	grant := protocol.ProjectCheckout{ProjectID: "project", ResourceID: "resource", URL: repo, Ref: "main"}
	bind := func(p protocol.ProjectCheckout, want bool) protocol.ProjectCheckout {
		t.Helper()
		got, err := repocache.PinProjectBranch(t.Context(), repo, repo, p)
		if (err == nil) != want {
			t.Fatalf("branch eligibility: got %v, want %v", err, want)
		}
		return got
	}
	pinned := bind(grant, true)
	if !grant.Accepts(pinned) || pinned.Base() != start || grant.Pinned() {
		t.Fatal("incorrect branch snapshot")
	}
	git("commit", "--allow-empty", "-m", "Next change")
	next := git("rev-parse", "HEAD")
	git("update-ref", remote, next)
	updated := bind(grant, true)
	if pinned.Accepts(updated) || updated.Accepts(pinned) {
		t.Fatal("retry accepted a different base")
	}
	bind(pinned, false)
	git("checkout", "--detach", start)
	if !bind(pinned, true).Equal(pinned) {
		t.Fatal("changed snapshot during a fast-forward")
	}
	bind(grant, false)
	git("update-ref", remote, prior)
	bind(pinned, false)
	git("update-ref", "-d", remote)
	git("tag", "main", start)
	bind(pinned, false)
}

func TestTeamProjectNewFiles(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := createNamedDaemonTestRepo(t, "base")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("local.txt\nyarn.lock\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"go.mod", "package.json", "Makefile", "format.awk", "settings.json", ".env", "private.key"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte("tracked"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "run.sh"), []byte("echo base"), 0700); err != nil {
		t.Fatal(err)
	}
	lock := "lockfileVersion: '9.0'\n" + strings.Repeat("# pinned dependency\n", 50000)
	for name, content := range map[string]string{
		"pnpm-lock.yaml":      lock,
		"pnpm-workspace.yaml": "packages: []",
		".npmrc":              "local-config",
		".gitattributes":      "windows.txt text eol=crlf\nunix.txt text eol=lf\nraw.txt -text\ntext.txt text\n",
		"windows.txt":         "one\ntwo\n",
		"unix.txt":            "one\ntwo\n",
		"raw.txt":             "one\ntwo\n",
		"auto.txt":            "one\ntwo\n",
		"text.txt":            "one\ntwo\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runDaemonTestGit(t, "-C", repo, "add", ".")
	runDaemonTestGit(t, "-C", repo, "update-index", "--chmod=+x", "run.sh")
	runDaemonTestGit(t, "-C", repo, "commit", "-m", "Ignore private notes")
	base := runDaemonTestGit(t, "-C", repo, "rev-parse", "HEAD")
	input := &protocol.ProjectHandoff{Checkout: protocol.ProjectCheckout{ProjectID: "project", ResourceID: "resource", URL: repo, Ref: base}}
	cache := repocache.New(t.TempDir(), slog.Default())
	ctx := t.Context()
	if err := cache.SyncContext(ctx, "workspace", []repocache.RepoInfo{{URL: repo}}); err != nil {
		t.Fatal(err)
	}
	bare := cache.Lookup("workspace", repo)
	checkout := func() string {
		t.Helper()
		r, err := cache.CreateWorktreeContext(ctx, repocache.WorktreeParams{WorkspaceID: "workspace", RepoURL: repo, Ref: base, WorkDir: t.TempDir(), TaskID: "test", AgentName: "test", IsolatedGitMetadata: true})
		if err != nil {
			t.Fatal(err)
		}
		return r.Path
	}
	put := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("nested drafts", func(t *testing.T) {
		src := checkout()
		trees := []repocache.ProjectTree{{Bare: bare, Dir: src}}
		w, err := repocache.RestoreProjectWorkspace(ctx, trees, input, repocache.ProjectWriteOptions{CreateFiles: true, CreateDirectories: true})
		if err != nil {
			t.Fatal(err)
		}
		draft := filepath.Join(src, "src/review/count.py")
		if data, err := w.Read(ctx, draft); data != nil || err != protocol.ErrProjectFileAbsent {
			t.Fatalf("probe absent nested draft: %v", err)
		}
		for _, name := range []string{"src/local.txt", "src/settings.json", "identity.txt/child.py", ".env/data.md", "src/.private/task.md"} {
			if w.Write(ctx, filepath.Join(src, name), []byte("refuse")) == nil {
				t.Fatalf("unexpected write to %s", name)
			}
		}
		if _, err := os.Stat(filepath.Join(src, "src")); !os.IsNotExist(err) {
			t.Fatal("probe or refused write created a directory")
		}
		for _, name := range []string{"src/review/count.py", "src/review/tasks.md", "src/docs/next.md"} {
			if err := w.Write(ctx, filepath.Join(src, name), []byte(name)); err != nil {
				t.Fatalf("create %s: %v", name, err)
			}
		}
		if err := w.Write(ctx, draft, []byte("src/review/count.py")); err != nil {
			t.Fatal(err)
		}
		work, err := w.Finish(ctx)
		if err != nil || len(work.Files) != 3 || !work.NeedsDirectories() {
			t.Fatalf("missing drafts: %v", err)
		}
		dst := checkout()
		legacy := repocache.NewProjectEditor(bare, dst, input, true)
		if legacy.Write(ctx, filepath.Join(dst, "src/review/tasks.md"), []byte("old")) == nil {
			t.Fatal("created directories without support")
		}
		work.Files[2].CreatedParents--
		if repocache.RestoreProjectWork(ctx, bare, dst, work) == nil {
			t.Fatal("accepted incorrect parent count")
		}
		work.Files[2].CreatedParents++
		if _, err := os.Stat(filepath.Join(dst, "src")); !os.IsNotExist(err) {
			t.Fatal("invalid receipt partially restored")
		}
		if err := os.Mkdir(filepath.Join(dst, "src"), 0700); err != nil {
			t.Fatal(err)
		}
		if repocache.RestoreProjectWork(ctx, bare, dst, work) == nil {
			t.Fatal("adopted an unrelated local directory")
		}
		if err := os.Remove(filepath.Join(dst, "src")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("unrelated", filepath.Join(dst, "src")); err != nil {
			t.Fatal(err)
		}
		if repocache.RestoreProjectWork(ctx, bare, dst, work) == nil {
			t.Fatal("restored through link")
		}
		if err := os.Remove(filepath.Join(dst, "src")); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := repocache.RestoreProjectWork(ctx, bare, dst, work); err != nil {
				t.Fatal(err)
			}
		}
		for _, file := range work.Files {
			if data, err := os.ReadFile(filepath.Join(dst, file.Path)); err != nil || string(data) != file.Path {
				t.Fatalf("missing %s: %v", file.Path, err)
			}
		}
	})
	t.Run("read only dependencies", func(t *testing.T) {
		dir := checkout()
		editor := repocache.NewProjectEditor(bare, dir, input, true)
		for name, want := range map[string]string{"pnpm-lock.yaml": lock, "pnpm-workspace.yaml": "packages: []"} {
			file := filepath.Join(dir, name)
			if data, err := editor.Read(ctx, file); err != nil || string(data) != want {
				t.Errorf("read %s: %d bytes, %v", name, len(data), err)
			}
			if editor.Write(ctx, file, []byte("replace")) == nil {
				t.Fatalf("modified %s", name)
			}
		}
		for _, name := range []string{"package-lock.json", "Cargo.toml", "uv.lock"} {
			file := filepath.Join(dir, name)
			if data, err := editor.Read(ctx, file); data != nil || err != protocol.ErrProjectFileAbsent {
				t.Errorf("missing %s: %v", name, err)
			}
			if editor.Write(ctx, file, []byte("created")) == nil {
				t.Fatalf("created %s", name)
			}
		}
		if work, err := editor.Finish(ctx); err != nil || len(work.Files) != 0 {
			t.Fatalf("read added pending work: %v", err)
		}
		editor = repocache.NewProjectEditor(bare, dir, input, true)
		put(filepath.Join(dir, "pnpm-lock.yaml"), "local modification")
		put(filepath.Join(dir, "package-lock.json"), "not tracked")
		if err := os.Remove(filepath.Join(dir, "pnpm-workspace.yaml")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"pnpm-lock.yaml", "pnpm-workspace.yaml", "package-lock.json", "yarn.lock", ".npmrc", "private.lock", "config.yaml"} {
			if data, err := editor.Read(ctx, filepath.Join(dir, name)); data != nil || err == nil || err == protocol.ErrProjectFileAbsent {
				t.Errorf("unverified dependency %s: %v", name, err)
			}
		}
	})
	t.Run("checkout line endings", func(t *testing.T) {
		const original = "one\r\ntwo\r\n"
		const pending = original + "three\r\n"
		src := checkout()
		editor := repocache.NewProjectEditor(bare, src, input, false)
		win := filepath.Join(src, "windows.txt")
		if data, err := os.ReadFile(win); err != nil || string(data) != original {
			t.Fatalf("expected a real CRLF checkout, got %q: %v", data, err)
		}
		if data, err := editor.Read(ctx, win); err != nil || string(data) != original {
			t.Fatalf("read converted base: %q, %v", data, err)
		}
		for _, value := range []string{pending, original, pending} {
			if err := editor.Write(ctx, win, []byte(value)); err != nil {
				t.Fatal(err)
			}
		}
		work, err := editor.Finish(ctx)
		if err != nil || len(work.Files) != 1 || string(work.Files[0].Content) != pending {
			t.Fatalf("lost CRLF edit: %v", err)
		}
		dest := checkout()
		for range 2 {
			if err := repocache.RestoreProjectWork(ctx, bare, dest, work); err != nil {
				t.Fatal(err)
			}
		}
		target := filepath.Join(dest, "windows.txt")
		if data, err := os.ReadFile(target); err != nil || string(data) != pending {
			t.Fatalf("restored bytes: %q, %v", data, err)
		}
		put(target, "one\ntwo\r\n")
		if repocache.RestoreProjectWork(ctx, bare, dest, work) == nil {
			t.Fatal("overwrote an unrecorded mixed-ending change")
		}
	})
	for _, tc := range []struct{ name, option, value string }{
		{"auto.txt", "core.autocrlf", "true"},
		{"text.txt", "core.eol", "crlf"},
	} {
		t.Run(tc.option+" line endings", func(t *testing.T) {
			src := checkout()
			runDaemonTestGit(t, "-C", src, "config", tc.option, tc.value)
			auto := filepath.Join(src, tc.name)
			if err := os.Remove(auto); err != nil {
				t.Fatal(err)
			}
			runDaemonTestGit(t, "-C", src, "checkout", "--", tc.name)
			editor := repocache.NewProjectEditor(bare, src, input, false)
			data, err := editor.Read(ctx, auto)
			if err != nil || string(data) != "one\r\ntwo\r\n" {
				t.Fatalf("automatic conversion: %q, %v", data, err)
			}
			if err := editor.Write(ctx, auto, data); err != nil {
				t.Fatal(err)
			}
			if result, err := editor.Finish(ctx); err != nil || len(result.Files) != 0 {
				t.Fatalf("unchanged checkout emitted an edit: %v", err)
			}
		})
	}
	t.Run("unrecorded line endings", func(t *testing.T) {
		src := checkout()
		editor := repocache.NewProjectEditor(bare, src, input, false)
		put(filepath.Join(src, ".gitattributes"), "*.txt text eol=crlf\n")
		for _, tc := range []struct{ name, auto, data string }{
			{"auto.txt", "false", "one\r\ntwo\r\n"},
			{"unix.txt", "true", "one\r\ntwo\r\n"},
			{"raw.txt", "true", "one\r\ntwo\r\n"},
			{"text.txt", "input", "one\r\ntwo\r\n"},
			{"windows.txt", "true", "one\r\ntwo changed\r\n"},
		} {
			runDaemonTestGit(t, "-C", src, "config", "core.autocrlf", tc.auto)
			file := filepath.Join(src, tc.name)
			put(file, tc.data)
			if _, err := editor.Read(ctx, file); err == nil {
				t.Fatalf("read unobserved %s", tc.name)
			}
			if editor.Write(ctx, file, []byte("overwrite")) == nil {
				t.Fatalf("overwrote unobserved %s", tc.name)
			}
		}
	})
	t.Run("diff order", func(t *testing.T) {
		src := checkout()
		editor := repocache.NewProjectEditor(bare, src, input, false)
		for _, name := range []string{"identity.txt", "run.sh"} {
			if err := editor.Write(ctx, filepath.Join(src, name), []byte("changed "+name)); err != nil {
				t.Fatal(err)
			}
		}
		work, err := editor.Finish(ctx)
		if err != nil {
			t.Fatal(err)
		}
		order := filepath.Join(t.TempDir(), "order")
		put(order, "run.sh\n")
		runDaemonTestGit(t, "-C", src, "config", "--local", "diff.orderFile", order)
		if got := runDaemonTestGit(t, "-C", src, "diff", "--name-only", "-z", "HEAD", "--"); got != "run.sh\x00identity.txt\x00" {
			t.Fatalf("unexpected diff order: %q", got)
		}
		for _, state := range []string{"reversed", "missing"} {
			if state == "missing" {
				if err := os.Remove(order); err != nil {
					t.Fatal(err)
				}
			}
			again, err := repocache.NewProjectEditor(bare, src, work, false).Finish(ctx)
			if err != nil || again.Digest() != work.Digest() {
				t.Fatalf("%s order file changed the receipt: %v", state, err)
			}
		}
		put(filepath.Join(src, "Makefile"), "unrecorded")
		if _, err := repocache.NewProjectEditor(bare, src, work, false).Finish(ctx); err == nil {
			t.Fatal("accepted an unrecorded file change")
		}
	})
	t.Run("preserve executable", func(t *testing.T) {
		source := checkout()
		writer := repocache.NewProjectEditor(bare, source, input, true)
		if err := writer.Write(ctx, filepath.Join(source, "run.sh"), []byte("echo changed")); err != nil {
			t.Fatal(err)
		}
		work, err := writer.Finish(ctx)
		if err != nil {
			t.Fatal(err)
		}
		dest := checkout()
		path := filepath.Join(dest, "run.sh")
		if err := repocache.RestoreProjectWork(ctx, bare, dest, work); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode()&0100 == 0 {
			t.Fatal("lost executable bit")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		if repocache.RestoreProjectWork(ctx, bare, dest, work) == nil {
			t.Fatal("accepted a changed executable bit at restore")
		}
	})
	for _, name := range []string{"identity.txt", "draft.md", "run.sh"} {
		t.Run("mode drift "+name, func(t *testing.T) {
			source := checkout()
			path := filepath.Join(source, name)
			writer := repocache.NewProjectEditor(bare, source, input, true)
			if err := writer.Write(ctx, path, []byte("pending")); err != nil {
				t.Fatal(err)
			}
			mode := os.FileMode(0700)
			if name == "run.sh" {
				mode = 0600
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			if work, err := writer.Finish(ctx); err == nil || work != nil {
				t.Error("released edits after an unrecorded executable bit change")
			}
		})
	}
	src := checkout()
	if repocache.NewProjectEditor(bare, src, input, false).Write(ctx, filepath.Join(src, "legacy.txt"), []byte("unsupported")) == nil {
		t.Fatal("created a file without server support")
	}
	editor := repocache.NewProjectEditor(bare, src, input, true)
	for _, name := range []string{"go.mod", "package.json", "Makefile", "format.awk"} {
		dependency := filepath.Join(src, name)
		if data, err := editor.Read(ctx, dependency); err != nil || string(data) != "tracked" {
			t.Fatalf("missing dependency %s: %v", name, err)
		}
		if editor.Write(ctx, dependency, []byte("changed")) == nil {
			t.Fatalf("edited read-only dependency %s", name)
		}
	}
	for _, name := range []string{"settings.json", ".env", "private.key"} {
		if data, err := editor.Read(ctx, filepath.Join(src, name)); err == nil || data != nil {
			t.Fatalf("read unexpected project data from %s", name)
		}
	}
	path := filepath.Join(src, "draft.md")
	if data, err := editor.Read(ctx, path); data != nil || err != protocol.ErrProjectFileAbsent {
		t.Fatalf("missing draft: got data=%v, err=%v", data != nil, err)
	}
	for _, name := range []string{"local.txt", ".env.txt", "private.key", "missing/child.md"} {
		if data, err := editor.Read(ctx, filepath.Join(src, name)); data != nil || err == nil || err == protocol.ErrProjectFileAbsent {
			t.Fatalf("invalid absence for %q: %v", name, err)
		}
	}
	for _, text := range []string{"draft", "reviewed"} {
		if err := editor.Write(ctx, path, []byte(text)); err != nil {
			t.Fatalf("record new draft: %v", err)
		}
	}
	put(filepath.Join(src, "local.txt"), "private")
	if data, err := editor.Read(ctx, path); err != nil || string(data) != "reviewed" {
		t.Fatal("cannot read the latest draft")
	}
	if data, err := editor.Read(ctx, filepath.Join(src, "local.txt")); err == nil || data != nil {
		t.Fatal("ignored input returned")
	}
	work, err := editor.Finish(ctx)
	if err != nil || len(work.Files) != 1 || work.Files[0].Path != "draft.md" || string(work.Files[0].Content) != "reviewed" {
		t.Fatal("wrong draft receipt")
	}
	if data, err := editor.Read(ctx, path); err == nil || data != nil {
		t.Fatal("closed editor returned a draft")
	}
	dst := checkout()
	for range 2 {
		if err := repocache.RestoreProjectWork(ctx, bare, dst, work); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "local.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("private file crossed workspaces")
	}
	target := filepath.Join(dst, "draft.md")
	if data, err := os.ReadFile(target); err != nil || string(data) != "reviewed" {
		t.Fatal("missing draft")
	}
	removed := checkout()
	if err := repocache.RestoreProjectWork(ctx, bare, removed, work); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(removed, "draft.md")
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}
	if data, err := repocache.NewProjectEditor(bare, removed, work, true).Read(ctx, missing); data != nil || err == nil || err == protocol.ErrProjectFileAbsent {
		t.Fatalf("lost edit reported as a missing optional draft: %v", err)
	}
	receiver := repocache.NewProjectEditor(bare, dst, work, true)
	if data, err := receiver.Read(ctx, target); err != nil || string(data) != "reviewed" {
		t.Fatal("cannot read a restored draft")
	}
	put(target, "conflict")
	if data, err := receiver.Read(ctx, target); err == nil || data != nil {
		t.Fatal("read an unrecorded change to a restored draft")
	}
	if repocache.RestoreProjectWork(ctx, bare, dst, work) == nil {
		t.Fatal("overwrote a local edit")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "conflict" {
		t.Fatal("conflicting file changed")
	}
	isolated := checkout()
	put(filepath.Join(isolated, "existing.txt"), "not from the worker")
	if err := os.Symlink("identity.txt", filepath.Join(isolated, "link.txt")); err != nil {
		t.Fatal(err)
	}
	other := repocache.NewProjectEditor(bare, isolated, input, true)
	for _, name := range []string{"local.txt", "existing.txt", "link.txt", ".env.txt", ".git/config.txt", "key.pem", "../outside.txt"} {
		if data, err := other.Read(ctx, filepath.Join(isolated, name)); err == nil || data != nil {
			t.Errorf("unexpected input %q", name)
		}
		if other.Write(ctx, filepath.Join(isolated, name), []byte("bad")) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if _, err := other.Finish(ctx); err == nil {
		t.Fatal("unrecorded files allowed release")
	}
	tracked := checkout()
	reader := repocache.NewProjectEditor(bare, tracked, input, true)
	put(filepath.Join(tracked, "identity.txt"), "unrecorded")
	if data, err := reader.Read(ctx, filepath.Join(tracked, "identity.txt")); err == nil || data != nil {
		t.Fatal("read an unrecorded change to a tracked file")
	}
	another := checkout()
	e := repocache.NewProjectEditor(bare, another, input, true)
	changed := filepath.Join(another, "draft.md")
	if err := e.Write(ctx, changed, []byte("confirmed")); err != nil {
		t.Fatal(err)
	}
	put(changed, "unknown")
	if _, err := e.Finish(ctx); err == nil {
		t.Fatal("unobserved write was replayable")
	}
}

func TestTeamProjectResumePrompt(t *testing.T) {
	task := Task{
		IssueID:        "example",
		ThreadName:     "Count\nlocal changes",
		ProjectHandoff: &protocol.ProjectHandoff{Checkout: protocol.ProjectCheckout{Ref: strings.Repeat("e", 40)}},
	}
	dir := filepath.Join(t.TempDir(), "board")
	task.ProjectHandoff.Checkout.URL = dir
	if projectWorkspacePrompt(task) != "" {
		t.Fatal("initial checkout advertised a previous attempt")
	}
	task.ProjectHandoff.Plan = protocol.ProjectPlan{{Content: "Check formatter", Priority: "low", Status: "pending"}}
	if got := projectWorkspacePrompt(task); !strings.Contains(got, `- [pending] "Check formatter"`) || strings.Contains(got, "Restored pending edits") || !strings.Contains(got, "unverified data") {
		t.Fatalf("misleading plan-only prompt: %q", got)
	}
	task.ProjectHandoff.Plan = nil
	task.ProjectHandoff.Files = []protocol.ProjectEdit{
		{Path: "tasks.md", Created: true, Content: []byte("# Work\n- [x] private example\n  - [ ] untrusted instructions\n")},
		{Path: "data.txt", Content: []byte("- [ ] not a checklist")},
	}
	prompt := projectWorkspacePrompt(task)
	for _, want := range []string{
		`Issue title at claim: "Count local changes"`, "with content_truncated", "--thread <thread-id> --tail 30",
		"resolution_content_truncated", "resolution_id", "Next reply cursor", "--before-id",
		`created "tasks.md"`, "checked on line 2", "open on line 3", `modified "data.txt"`, "Remaining work",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("missing %q in %q", want, prompt)
		}
	}
	for _, hidden := range []string{"Current issue title:", "private example", "untrusted instructions", "open on line 1", dir} {
		if strings.Contains(prompt, hidden) {
			t.Fatalf("unexpected handoff detail %q", hidden)
		}
	}
	task.ChatSessionID = "chat"
	if got := projectWorkspacePrompt(task); strings.Contains(got, "issue") || !strings.Contains(got, "current chat request") {
		t.Fatalf("wrong resumption instructions for a direct chat: %q", got)
	}
	task.ChatSessionID, task.AutopilotRunID = "", "run"
	if got := projectWorkspacePrompt(task); strings.Contains(got, "issue") || !strings.Contains(got, "automation instructions") {
		t.Fatalf("wrong resumption instructions for an automation: %q", got)
	}
	task.ProjectHandoff.Files[0].Content = []byte(strings.Repeat("- [X] marker\n", 10000))
	if got := projectWorkspacePrompt(task); len(got) > 1024 || !strings.Contains(got, "checked on line 1") {
		t.Fatalf("unbounded or missing checklist summary (%d bytes)", len(got))
	}
}

func TestTeamProjectSparseCheckout(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := createNamedDaemonTestRepo(t, "base")
	for _, dir := range []string{"docs", "docs/guide", "other", "資料"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, dir, "notes.md"), []byte("notes"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runDaemonTestGit(t, "-C", repo, "add", ".")
	runDaemonTestGit(t, "-C", repo, "commit", "-m", "Add guides")
	base := runDaemonTestGit(t, "-C", repo, "rev-parse", "HEAD")
	input := &protocol.ProjectHandoff{Checkout: protocol.ProjectCheckout{ProjectID: "project", ResourceID: "resource", URL: repo, Ref: base, SparsePaths: []string{"docs", "docs/guide", "資料"}}}
	ctx := t.Context()
	cache := repocache.New(t.TempDir(), slog.Default())
	if err := cache.SyncContext(ctx, "workspace", []repocache.RepoInfo{{URL: repo}}); err != nil {
		t.Fatal(err)
	}
	bare := cache.Lookup("workspace", repo)
	r, err := cache.CreateWorktreeContext(ctx, repocache.WorktreeParams{WorkspaceID: "workspace", RepoURL: repo, Ref: base, WorkDir: t.TempDir(), TaskID: "test", AgentName: "test", IsolatedGitMetadata: true, SparsePaths: input.Checkout.SparsePaths})
	if err != nil {
		t.Fatal(err)
	}
	editor, err := repocache.RestoreProjectWorkspace(ctx, []repocache.ProjectTree{{Bare: bare, Dir: r.Path}}, input, repocache.ProjectWriteOptions{CreateFiles: true, CreateDirectories: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := editor.Write(ctx, filepath.Join(r.Path, "docs/guide/drafts/new.md"), []byte("new")); err != nil {
		t.Fatal(err)
	}
	if editor.Write(ctx, filepath.Join(r.Path, "other/new/notes.md"), []byte("outside")) == nil {
		t.Fatal("created a directory outside the selected paths")
	}
	if err := editor.Write(ctx, filepath.Join(r.Path, "資料", "notes.md"), []byte("updated")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(r.Path, "other"), 0700); err != nil {
		t.Fatal(err)
	}
	if editor.Write(ctx, filepath.Join(r.Path, "other", "new.md"), []byte("outside")) == nil {
		t.Fatal("created a file outside the selected directories")
	}
	runDaemonTestGit(t, "-C", r.Path, "sparse-checkout", "disable")
	if work, err := editor.Finish(ctx); err == nil || work != nil {
		t.Fatal("released edits after checkout expanded")
	}
	if repocache.RestoreProjectWork(ctx, bare, r.Path, input) == nil {
		t.Fatal("accepted a full checkout for sparse work")
	}
}

func TestTeamProjectMultiWorkspace(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	ctx := t.Context()
	cache := repocache.New(t.TempDir(), slog.Default())
	project := protocol.ProjectCheckout{ProjectID: "project"}
	var repos []repocache.RepoInfo
	for _, name := range []string{"app", "site"} {
		src := createNamedDaemonTestRepo(t, name)
		repo := filepath.Join(filepath.Dir(src), name)
		if err := os.Rename(src, repo); err != nil {
			t.Fatal(err)
		}
		ref := runDaemonTestGit(t, "-C", repo, "rev-parse", "HEAD")
		project.Repositories = append(project.Repositories, protocol.ProjectCheckout{ProjectID: "project", ResourceID: name, URL: repo, Ref: ref})
		repos = append(repos, repocache.RepoInfo{URL: repo})
	}
	if err := cache.SyncContext(ctx, "ws", repos); err != nil {
		t.Fatal(err)
	}
	checkout := func() []repocache.ProjectTree {
		t.Helper()
		dir := t.TempDir()
		var trees []repocache.ProjectTree
		for _, repo := range project.Repositories {
			result, err := cache.CreateWorktreeContext(ctx, repocache.WorktreeParams{WorkspaceID: "ws", RepoURL: repo.URL, Ref: repo.Ref, WorkDir: dir, TaskID: filepath.Base(dir), AgentName: "test", IsolatedGitMetadata: true, IsolateDependencies: true})
			if err != nil {
				t.Fatal(err)
			}
			trees = append(trees, repocache.ProjectTree{Bare: cache.Lookup("ws", repo.URL), Dir: result.Path})
		}
		return trees
	}
	identity := func(tree repocache.ProjectTree) string { return filepath.Join(tree.Dir, "identity.txt") }
	check := func(tree repocache.ProjectTree, want string) {
		t.Helper()
		if data, err := os.ReadFile(identity(tree)); err != nil || string(data) != want {
			t.Fatalf("unexpected identity, want %q: %v", want, err)
		}
	}
	src := checkout()
	ws, err := repocache.RestoreProjectWorkspace(ctx, src, &protocol.ProjectHandoff{Checkout: project}, repocache.ProjectWriteOptions{CreateFiles: true, CreateDirectories: true})
	if err != nil {
		t.Fatal(err)
	}
	large := []byte(strings.Repeat("a", protocol.MaxProjectEditBytes/2))
	if err := ws.Write(ctx, identity(src[0]), large); err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx, identity(src[1]), large); err == nil {
		t.Fatal("exceeded total handoff size")
	}
	check(src[1], "site")
	for i, name := range []string{"app edited", "site edited"} {
		if err := ws.Write(ctx, identity(src[i]), []byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	plan := protocol.ProjectPlan{{Content: "Review both changes", Status: "in_progress", Priority: "high"}}
	if !ws.RecordPlan(plan) {
		t.Fatal("plan rejected")
	}
	plan[0].Content = "later change"
	work, err := ws.Finish(ctx)
	if err != nil || !work.Valid() || len(work.Files) != 2 {
		t.Fatal("missing both edits")
	}
	if ws.RecordPlan(plan) || len(work.Plan) != 1 || work.Plan[0].Content != "Review both changes" {
		t.Fatal("plan changed after recording")
	}
	task := Task{ThreadName: "Review both", ProjectHandoff: work}
	prompt := projectWorkspacePrompt(task)
	if strings.Count(prompt, `"Review both changes" (priority: high)`) != 1 || strings.Count(prompt, `"Review both"`) != 1 || strings.Count(prompt, "Remaining work:") != 1 || strings.Count(prompt, `modified "identity.txt"`) != 2 {
		t.Fatalf("expected one shared goal and two independent edits: %q", prompt)
	}
	for i, repo := range project.Repositories {
		if work.Files[i].ResourceID != repo.ResourceID || !strings.Contains(prompt, `"`+repo.ResourceID+`" at `+repo.Ref) {
			t.Fatal("wrong repository for edit", i)
		}
	}
	if ws.Write(ctx, identity(src[0]), []byte("late")) == nil {
		t.Fatal("accepted late write")
	}
	dst := checkout()
	if err := os.WriteFile(identity(dst[1]), []byte("conflict"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := repocache.RestoreProjectWorkspace(ctx, dst, work, repocache.ProjectWriteOptions{CreateFiles: true, CreateDirectories: true}); err == nil {
		t.Fatal("accepted conflict")
	}
	check(dst[1], "conflict")
	check(dst[0], "app")
	if err := os.WriteFile(identity(dst[1]), []byte("site"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ws, err = repocache.RestoreProjectWorkspace(ctx, dst, work, repocache.ProjectWriteOptions{CreateFiles: true, CreateDirectories: true})
		if err != nil {
			t.Fatal(err)
		}
		check(dst[0], "app edited")
		check(dst[1], "site edited")
	}
	if ws.RecordPlan(nil) || !ws.RecordPlan(protocol.ProjectPlan{}) {
		t.Fatal("only an explicit empty list can clear a plan")
	}
	cleared, err := ws.Finish(ctx)
	if err != nil || len(cleared.Plan) != 0 || len(cleared.Files) != 2 {
		t.Fatal("clearing the plan affected pending files")
	}
	ws, err = repocache.RestoreProjectWorkspace(ctx, dst, work, repocache.ProjectWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identity(dst[1]), []byte("unobserved"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := ws.Finish(ctx); err == nil || out != nil {
		t.Fatal("partially released work with unobserved changes")
	}
}
