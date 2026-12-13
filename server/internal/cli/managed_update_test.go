//go:build teammanaged

package cli

import "testing"

func TestTeamManagedInstallers(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv(releaseAPIBaseURLEnv, "://invalid")
	if _, err := UpdateViaBrew(); err != ErrManagedUpdate {
		t.Fatalf("brew: %v", err)
	}
	if _, err := UpdateViaDownload("v1.0.0"); err != ErrManagedUpdate {
		t.Fatalf("download: %v", err)
	}
}
