//go:build darwin || linux

package main

import (
	"crypto/ed25519"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/teammanaged"
)

func TestTeamControllerListener(t *testing.T) {
	// Keep the socket path independent of the source checkout depth.
	dir, err := os.MkdirTemp("", "ctl-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	root, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := func() ed25519.PublicKey {
		k, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	e := teammanaged.Enrollment{Workspace: uuid.NewString(), Runtime: uuid.NewString(), Owner: uuid.NewString(), Daemon: "local", Provider: "test", Machine: key(), Isolation: key()}
	cfg := controllerConfig{Directory: root, Environment: "fixture", Enrollments: []teammanaged.Enrollment{e}}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := &handler.Handler{}
	reject := func(uploads string) {
		t.Helper()
		if stop, err := openTeamController(h, string(raw), uploads, "", "", ""); err == nil {
			stop()
			t.Fatal("admitted unsafe listener")
		}
	}
	reject("")
	h.TeamManaged, err = teammanaged.Parse(e.Owner + ":" + e.Daemon)
	if err != nil {
		t.Fatal(err)
	}
	original := raw
	raw = []byte(strings.Replace(string(original), `"Machine":`, `"machine":"AA==","Machine":`, 1))
	reject("")
	raw = []byte(strings.Replace(string(original), `"environment":`, `"environment":"different","environment":`, 1))
	reject("")
	raw = original
	reject(root)
	if err := os.Chmod(root, 0750); err != nil {
		t.Fatal(err)
	}
	reject("")
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "controller.sock")
	if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	reject("")
	if b, err := os.ReadFile(path); err != nil || string(b) != "existing" {
		t.Fatal("replaced existing socket path")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	stop, err := openTeamController(h, string(raw), "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatal("socket permissions")
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.Write([]byte{0, 0}); err != nil {
		t.Fatal(err)
	}
	stop()
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("socket survived shutdown")
	}
}
