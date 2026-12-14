package repocache

import (
	"context"
	"encoding/base64"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

type gitHubReadKey struct{}
type gitHubRead struct{ url, token string }

// WithGitHubRead scopes authentication to Git's remote operations. The token
// is never part of a command line, repository config, remote URL or agent env.
func WithGitHubRead(ctx context.Context, url, token string) context.Context {
	return context.WithValue(ctx, gitHubReadKey{}, gitHubRead{url, token})
}

func applyGitHubRead(ctx context.Context, cmd *exec.Cmd, args []string) {
	read, ok := ctx.Value(gitHubReadKey{}).(gitHubRead)
	if !ok {
		return
	}
	clone := slices.Contains(args, "clone") && slices.Contains(args, "--bare") && slices.Contains(args, read.url)
	remote := slices.Contains(args, "origin") && (slices.Contains(args, "fetch") || slices.Contains(args, "set-head"))
	if !clone && !remote {
		return
	}
	applyGitHubAuth(cmd, read.url, read.token)
}

func applyGitHubAuth(cmd *exec.Cmd, url, token string) {
	count := 0
	env := cmd.Env[:0]
	for _, v := range cmd.Env {
		if strings.HasPrefix(v, "GIT_CONFIG_COUNT=") {
			count, _ = strconv.Atoi(strings.TrimPrefix(v, "GIT_CONFIG_COUNT="))
			continue
		}
		if strings.HasPrefix(v, "GIT_TRACE") || strings.HasPrefix(v, "GIT_CURL_VERBOSE=") || strings.HasPrefix(v, "GIT_ASKPASS=") {
			continue
		}
		env = append(env, v)
	}
	add := func(k, v string) {
		i := strconv.Itoa(count)
		env = append(env, "GIT_CONFIG_KEY_"+i+"="+k, "GIT_CONFIG_VALUE_"+i+"="+v)
		count++
	}
	add("credential.helper", "")
	add("http.followRedirects", "false")
	key := "http." + url + ".extraHeader"
	add(key, "")
	add(key, "Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)))
	cmd.Env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(count))
}
