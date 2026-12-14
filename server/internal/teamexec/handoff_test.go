//go:build darwin || linux

package teamexec

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func buildIsolatedWorker(t *testing.T, source string) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "isolated-worker")
	build := exec.CommandContext(t.Context(), "go", "build", "-race=false", "-o", exe, source)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build isolated worker: %v: %s", err, output)
	}

	return exe
}

func TestIsolatedHandoff(t *testing.T) {
	exe := buildIsolatedWorker(t, "./testdata/isolated-worker")
	if runtime.GOOS == "linux" {
		for _, helper := range []string{"/usr/bin/bwrap", "/usr/bin/prlimit"} {
			if _, err := os.Stat(helper); errors.Is(err, fs.ErrNotExist) {
				b := openBroker(t, t.TempDir())
				check(t, b.provision(alice))
				reject(t, b.runIsolated(t.Context(), alice, first, 1, exe, "prepare"))
				t.Skipf("verified refusal without %s", helper)
			}
		}
	}
	t.Run("persistence and separation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		path := t.TempDir()
		b := openBroker(t, path)
		check(t, b.provision(alice))
		check(t, b.runIsolated(ctx, alice, first, 1, exe, "prepare"))

		reopened := openBroker(t, path)
		check(t, reopened.runIsolated(ctx, alice, second, 2, exe, "handoff"))
		peer := binding{"workspace", "B", "v1", "repo", "task-b"}
		check(t, reopened.provision(peer))
		check(t, reopened.runIsolated(ctx, peer, first, 1, exe, "peer"))
		check(t, reopened.runIsolated(ctx, alice, first, 3, exe, "resume"))
	})

	for _, scenario := range []string{"hold", "fail", "silent", "trailing", "lost", "revoked"} {
		t.Run(scenario, func(t *testing.T) {
			path := t.TempDir()
			b := openBroker(t, path)
			check(t, b.provision(alice))
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				defer close(done)
				done <- b.runIsolated(ctx, alice, first, 1, exe, scenario)
			}()
			defer func() {
				cancel()
				<-done
			}()

			// Wait for a tool write, not just admission or process launch.
			marker := record{Binding: alice}.scope("write") + "/sample"
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				data, err := b.root.ReadFile(marker)
				if err == nil && string(data) == "started" {
					break
				}
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("unexpected worker marker: %q, %v", data, err)
				}
				select {
				case <-ctx.Done():
					t.Fatal("worker did not write start marker")
				case <-ticker.C:
				}
			}
			switch scenario {
			case "revoked":
				check(t, openBroker(t, path).revoke(alice))
			case "lost":
				check(t, openBroker(t, path).update(alice, func(r *record) error {
					if r.Status != "active" {
						return denied
					}
					r.Status = "lost"
					return nil
				}))
			case "hold":
				reject(t, openBroker(t, path).runIsolated(ctx, alice, second, 2, exe, "prepare"))
				check(t, ctx.Err())
				select {
				case err := <-done:
					t.Fatalf("worker returned before cancellation: %v", err)
				default:
				}
				cancel()
			}
			err := <-done
			if err == nil {
				t.Fatal("interrupted worker reported success")
			}
			if scenario == "revoked" || scenario == "lost" {
				var exitErr *exec.ExitError
				if !errors.Is(err, denied) || errors.As(err, &exitErr) {
					t.Fatalf("expected refusal after clean exit: %v", err)
				}
			}
			if data, err := b.root.ReadFile(marker); err != nil || string(data) != "started" {
				t.Fatalf("late write after interruption: %q, %v", data, err)
			}
			if scenario != "hold" {
				check(t, ctx.Err())
			}
			next, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			reject(t, openBroker(t, path).runIsolated(next, alice, second, 2, exe, "prepare"))
		})
	}
}
