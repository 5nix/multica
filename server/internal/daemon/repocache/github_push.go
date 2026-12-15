package repocache

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/processtree"
)

var taskBranch = regexp.MustCompile(`^multica/[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

// PushTaskBranch publishes exactly the committed HEAD. The authenticated
// process must never run with hooks, remotes or configuration from the
// editable checkout. Only the object database is shared with the publisher.
func PushTaskBranch(ctx context.Context, dir, url, branch, token string) (string, error) {
	if !taskBranch.MatchString(branch) {
		return "", errors.New("expected a task branch")
	}
	return pushCommit(ctx, dir, url, branch, token)
}

// PushMain updates only an existing main branch, using a normal fast-forward
// push. Never replace a teammate's commit or bypass repository rules.
func PushMain(ctx context.Context, dir, url, token string) (string, error) {
	return pushCommit(ctx, dir, url, "main", token)
}

func pushCommit(ctx context.Context, dir, url, branch, token string) (string, error) {
	if token == "" || !isIsolatedCheckoutContext(ctx, dir) {
		return "", errors.New("expected an isolated task checkout")
	}
	raw, err := runGitOutputContext(ctx, "-C", dir, "rev-parse", "--verify", "HEAD^{commit}")
	sha := strings.TrimSpace(string(raw))
	if err != nil || len(sha) != 40 || strings.Trim(sha, "0123456789abcdef") != "" {
		return "", errors.New("commit the changes before pushing")
	}
	scratch, err := os.MkdirTemp("", "multica-publish-")
	if err != nil {
		return "", errors.New("could not prepare Git publisher")
	}
	defer os.RemoveAll(scratch)
	env := make([]string, 0)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "GIT_") {
			env = append(env, kv)
		}
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1")
	git := func(remote bool, args ...string) ([]byte, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = scratch, append([]string(nil), env...)
		if remote {
			applyGitHubAuth(cmd, url, token)
		}
		return processtree.Output(ctx, cmd, 5*time.Second)
	}
	if _, err := git(false, "init", "--bare", "--template="); err != nil {
		return "", errors.New("could not initialize Git publisher")
	}
	objects := filepath.Join(dir, ".git", "objects")
	if strings.ContainsRune(objects, os.PathListSeparator) {
		return "", errors.New("unsupported checkout path")
	}
	env = append(env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+objects)
	if _, err := os.Stat(filepath.Join(dir, ".git", "shallow")); err == nil {
		env = append(env, "GIT_SHALLOW_FILE="+filepath.Join(dir, ".git", "shallow"))
	}
	target := "refs/heads/" + branch
	refs, err := git(true, "ls-remote", "--symref", url, "HEAD", "refs/heads/main")
	head, _, ok := strings.Cut(string(refs), "\tHEAD\n")
	if branch == "main" {
		if err != nil || !strings.Contains(string(refs), "\trefs/heads/main\n") {
			return "", errors.New("cannot verify the existing main branch")
		}
	} else if err != nil || !ok || !strings.HasPrefix(head, "ref: refs/heads/") || head == "ref: "+target {
		return "", errors.New("cannot verify a non-default destination branch")
	}
	if _, err := git(true, "push", "--no-follow-tags", "--recurse-submodules=no", url, sha+":"+target); err != nil {
		if branch == "main" {
			return "", errors.New("main push not confirmed; check the remote commit, concurrent updates and branch protection before retrying or proposing a PR")
		}
		return "", errors.New("push not confirmed; check the task branch and GitHub permissions before retrying")
	}
	return sha, nil
}

// A fresh worker may have no user identity. Fill missing fields only inside
// the isolated checkout, preserving configured host and managed identities.
func ensureTaskCommitIdentity(ctx context.Context, dir string) error {
	for _, field := range [][2]string{{"user.name", "Multica Agent"}, {"user.email", "agent@multica.invalid"}} {
		existing, err := runGitOutputContext(ctx, "-C", dir, "config", "--get", field[0])
		var exit *exec.ExitError
		if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
			return errors.New("cannot read checkout identity")
		}
		if strings.TrimSpace(string(existing)) == "" {
			if err := runGitContext(ctx, "-C", dir, "config", "--local", field[0], field[1]); err != nil {
				return errors.New("cannot set checkout identity")
			}
		}
	}
	return nil
}
