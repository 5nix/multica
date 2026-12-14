//go:build unix

package agent

import (
	"log/slog"
	"path/filepath"
	"testing"
	"time"
)

func TestClaudeQuotaEvidence(t *testing.T) {
	const handshake = `IFS= read -r init
case "$init" in *multica-supplement-initialize*) ;; *) exit 2;; esac
echo '{"type":"control_response","response":{"subtype":"success","request_id":"multica-supplement-initialize","response":{}}}'
`
	const started = `id=$(printf '%s' "$prompt" | sed 's/.*"uuid":"\([^"]*\)".*/\1/')
printf '{"type":"command_lifecycle","command_uuid":"%s","state":"started"}\n' "$id"
echo '{"type":"system","subtype":"init","session_id":"s"}'
`
	for _, tc := range []struct {
		name               string
		pooled, supplement bool
		before, after      string
		opts               ExecOptions
		want               bool
	}{
		{name: "one shot", want: true},
		{name: "zero exit", after: "exit 0", want: true},
		{name: "incomplete final line", after: `printf ' '`},
		{name: "forced stop", pooled: true, before: "trap 'exit 1' TERM", after: "while :; do sleep 1; done"},
		{name: "warm pool", pooled: true, want: true},
		{name: "initialized", pooled: true, supplement: true, want: true},
		{name: "late tool after EOF", pooled: true, after: `cat >/dev/null
echo '{"type":"assistant","message":{"content":[{"type":"tool_use"}]}}'`},
		{name: "late invalid", after: "echo broken"},
		{name: "duplicate", after: "cat <<'JSON'\n" + quotaFrame + "\nJSON"},
		{name: "stderr", before: "echo unexpected >&2"},
		{name: "unknown", before: `echo '{"type":"other"}'`},
		{name: "resume", opts: ExecOptions{ResumeSessionID: "s"}},
		{name: "prior history", opts: ExecOptions{ResumeExpected: true}},
		{name: "child", after: "sleep 1 </dev/null >/dev/null 2>&1 &"},
		{name: "abnormal exit", after: "exit 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "fake-claude")
			cfg := Config{ExecutablePath: path, Logger: slog.Default(), Env: map[string]string{"CLAUDE_CONFIG_DIR": dir, "IS_SANDBOX": "1"}}
			if tc.pooled {
				cfg.WarmPool = NewWarmSessionPool(WarmSessionPoolConfig{})
				defer cfg.WarmPool.Close()
			}
			script := "#!/bin/sh\n"
			if tc.supplement {
				script += handshake
				cfg.CLIVersion = "2.1.346"
			}
			script += "IFS= read -r prompt\n"
			if tc.supplement {
				script += started
			}
			script += tc.before + "\ncat <<'JSON'\n" + quotaFrame + "\nJSON\n" + tc.after + "\nexit 1\n"
			writeTestExecutable(t, path, []byte(script))
			b, err := New("claude", cfg)
			if err != nil {
				t.Fatal(err)
			}
			opts := tc.opts
			opts.Cwd = dir
			opts.Timeout = 5 * time.Second
			opts.EnableTaskSupplement = tc.supplement
			s, err := b.Execute(t.Context(), "hello", opts)
			if err != nil {
				t.Fatal(err)
			}
			for range s.Messages {
			}
			r := <-s.Result
			if r.Status != "failed" || r.NoToolCallsStarted != tc.want || r.ProcessTreeStopped != tc.want {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}
