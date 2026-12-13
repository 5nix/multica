package execenv

import "testing"

func TestClaimEnvRootReleaseConfirmed(t *testing.T) {
	params := pruneParams(t.TempDir(), "5c57b65b-ee7a-4603-a72d-b659c34a1dc3")
	claim, err := ClaimEnvRoot(params)
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Release()
	if !claim.ReleaseConfirmed() || claim.ReleaseConfirmed() {
		t.Fatal("only the holder may confirm a release, exactly once")
	}
	next, err := ClaimEnvRoot(params)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Release()
	if err := next.lock.Close(); err != nil {
		t.Fatal(err)
	}
	if next.ReleaseConfirmed() {
		t.Fatal("a failed unlock cannot certify release")
	}
}
