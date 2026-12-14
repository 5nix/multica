package teammanaged

import (
	"crypto/ed25519"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func machineClaim() Claim {
	return Claim{Workspace: "c45b7262-026b-417d-a8a0-320cf8aa4301", Task: "c45b7262-026b-417d-a8a0-320cf8aa4302", Runtime: "c45b7262-026b-417d-a8a0-320cf8aa4303", Owner: owner, Daemon: "worker:1", Provider: "provider", Generation: 1}
}

func machineKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func machineIdentity(t *testing.T, k ed25519.PrivateKey, isolated func(Claim) bool) *Identity {
	t.Helper()
	id, err := NewIdentity("test", func(Claim) (ed25519.PublicKey, bool) { return k.Public().(ed25519.PublicKey), true }, isolated)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func signed(t *testing.T, id *Identity, k ed25519.PrivateKey, c Claim) ([32]byte, []byte) {
	t.Helper()
	n, err := id.Challenge(c)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := SignChallenge(k, "test", c, n)
	if err != nil {
		t.Fatal(err)
	}
	return n, sig
}

func TestIdentityReplay(t *testing.T) {
	k, c := machineKey(t), machineClaim()
	id := machineIdentity(t, k, func(Claim) bool { return true })
	n, s := signed(t, id, k, c)
	results := make(chan *Permit, 32)
	var wg sync.WaitGroup
	for range cap(results) {
		wg.Go(func() {
			p, err := id.Verify(c, n, s)
			if (err == nil) != (p != nil) {
				t.Error("inconsistent verification result")
			}
			if p != nil {
				results <- p
			}
		})
	}
	wg.Wait()
	close(results)
	if len(results) != 1 {
		t.Fatalf("issued %d permits", len(results))
	}
	p := <-results
	clone := *p
	other := machineIdentity(t, k, func(Claim) bool { return true })
	if !p.Valid(c) || !id.Valid(p, c) || other.Valid(p, c) || clone.Valid(c) || new(Permit).Valid(c) || (*Permit)(nil).Valid(c) {
		t.Fatal("permit identity mismatch")
	}
	n, s = signed(t, id, k, c)
	if _, err := other.Verify(c, n, s); err == nil {
		t.Fatal("challenge survived restart")
	}
	id.Revoke(c.Owner, c.Daemon)
	id.Revoke(c.Owner, c.Daemon)
	if _, err := id.Verify(c, n, s); err == nil || p.Valid(c) {
		t.Fatal("revoked proof accepted")
	}
}

func TestIdentityExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, c := machineKey(t), machineClaim()
		id := machineIdentity(t, k, func(Claim) bool { return true })
		n, s := signed(t, id, k, c)
		p, err := id.Verify(c, n, s)
		if err != nil {
			t.Fatal(err)
		}
		n, s = signed(t, id, k, c)
		for range 1022 {
			if _, err := id.Challenge(c); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := id.Challenge(c); err == nil {
			t.Fatal("capacity exceeded")
		}
		time.Sleep(30 * time.Second)
		if _, err := id.Verify(c, n, s); err == nil || p.Valid(c) {
			t.Fatal("expired proof accepted")
		}
		signed(t, id, k, c)
	})
}

func TestIdentitySignatureScope(t *testing.T) {
	k, c := machineKey(t), machineClaim()
	isolated := false
	id := machineIdentity(t, k, func(Claim) bool { isolated = true; return true })
	n, s := signed(t, id, k, c)
	p, err := id.Verify(c, n, s)
	if err != nil {
		t.Fatal(err)
	}
	isolated = false
	for name, change := range map[string]func(*Claim){
		"workspace":   func(v *Claim) { v.Workspace = c.Task },
		"task":        func(v *Claim) { v.Task = c.Runtime },
		"runtime":     func(v *Claim) { v.Runtime = c.Owner },
		"owner":       func(v *Claim) { v.Owner = c.Workspace },
		"daemon":      func(v *Claim) { v.Daemon += "x" },
		"provider":    func(v *Claim) { v.Provider += "x" },
		"generation":  func(v *Claim) { v.Generation++ },
		"environment": func(*Claim) {},
		"nonce":       func(*Claim) {},
		"key":         func(*Claim) {},
	} {
		t.Run(name, func(t *testing.T) {
			v, env, key := c, "test", k
			change(&v)
			n, correct := signed(t, id, k, c)
			nonce := n
			switch name {
			case "environment":
				env = "other"
			case "nonce":
				nonce[0] ^= 1
			case "key":
				key = machineKey(t)
			default:
				if p.Valid(v) {
					t.Fatal("permit crossed claim boundary")
				}
			}
			sig, err := SignChallenge(key, env, v, nonce)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = id.Verify(c, n, sig); err == nil {
				t.Fatal("wrong signature accepted")
			}
			if _, err = id.Verify(c, n, correct); err == nil {
				t.Fatal("failed challenge reused")
			}
			if isolated {
				t.Fatal("unauthenticated request reached isolation check")
			}
		})
	}
}

func TestIdentityLiveChecks(t *testing.T) {
	k, c := machineKey(t), machineClaim()
	pub := k.Public().(ed25519.PublicKey)
	generation := c.Generation
	isolated := false
	lookup := func(v Claim) (ed25519.PublicKey, bool) { return pub, v.Generation == generation }
	check := func(Claim) bool { return isolated }
	if _, err := NewIdentity("test", nil, check); err == nil {
		t.Fatal("missing registration check")
	}
	if _, err := NewIdentity("test", lookup, nil); err == nil {
		t.Fatal("missing isolation check")
	}
	if _, err := NewIdentity("", lookup, check); err == nil {
		t.Fatal("missing environment")
	}
	id, err := NewIdentity("test", lookup, check)
	if err != nil {
		t.Fatal(err)
	}
	n, s := signed(t, id, k, c)
	if _, err = id.Verify(c, n, s); err == nil {
		t.Fatal("signature alone authorized execution")
	}
	isolated = true
	for _, cause := range []string{"rotation", "generation", "isolation"} {
		n, s = signed(t, id, k, c)
		p, err := id.Verify(c, n, s)
		if err != nil || !p.Valid(c) {
			t.Fatal("valid proof rejected", err)
		}
		switch cause {
		case "rotation":
			pub[0] ^= 1
		case "generation":
			generation++
		case "isolation":
			isolated = false
		}
		if p.Valid(c) {
			t.Fatal("permit survived", cause)
		}
		pub, generation, isolated = k.Public().(ed25519.PublicKey), c.Generation, true
		if p.Valid(c) {
			t.Fatal("permit revived", cause)
		}
	}
	generation++
	if _, err := id.Challenge(c); err == nil {
		t.Fatal("unregistered assignment accepted")
	}
}

func TestIdentityChangeDuringIsolation(t *testing.T) {
	for _, cause := range []string{"revoke", "generation"} {
		t.Run(cause, func(t *testing.T) {
			k, c := machineKey(t), machineClaim()
			generation := c.Generation
			started, release := make(chan struct{}), make(chan struct{})
			id, err := NewIdentity("test", func(v Claim) (ed25519.PublicKey, bool) {
				return k.Public().(ed25519.PublicKey), v.Generation == generation
			}, func(Claim) bool { close(started); <-release; return true })
			if err != nil {
				t.Fatal(err)
			}
			n, s := signed(t, id, k, c)
			result := make(chan error, 1)
			go func() { _, err := id.Verify(c, n, s); result <- err }()
			<-started
			if cause == "revoke" {
				id.Revoke(c.Owner, c.Daemon)
			} else {
				generation++
			}
			close(release)
			if <-result == nil {
				t.Fatal("authorization changed while checking isolation")
			}
		})
	}
}

func TestIdentityInvalidInputs(t *testing.T) {
	k, c := machineKey(t), machineClaim()
	id := machineIdentity(t, k, func(Claim) bool { return true })
	n, err := id.Challenge(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Claim){
		func(v *Claim) { v.Workspace = "invalid" },
		func(v *Claim) { v.Task = "00000000-0000-0000-0000-000000000000" },
		func(v *Claim) { v.Runtime = "" },
		func(v *Claim) { v.Owner = "invalid" },
		func(v *Claim) { v.Daemon = " " },
		func(v *Claim) { v.Provider = "one\x00two" },
		func(v *Claim) { v.Generation = 0 },
	} {
		v := c
		change(&v)
		if _, err := id.Challenge(v); err == nil {
			t.Error("invalid challenge", v)
		}
		if _, err := SignChallenge(k, "test", v, n); err == nil {
			t.Error("signed invalid claim", v)
		}
	}
	if _, err := SignChallenge(nil, "test", c, n); err == nil {
		t.Fatal("missing private key")
	}
	for _, key := range []ed25519.PublicKey{nil, {1}, make([]byte, 32)} {
		bad, err := NewIdentity("test", func(Claim) (ed25519.PublicKey, bool) { return key, true }, func(Claim) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bad.Challenge(c); err == nil {
			t.Fatal("invalid public key")
		}
	}
}

func TestIdentityRevokeDuringLookup(t *testing.T) {
	k, c := machineKey(t), machineClaim()
	var id *Identity
	revoke := false
	id, err := NewIdentity("test", func(Claim) (ed25519.PublicKey, bool) {
		if revoke {
			id.Revoke(c.Owner, c.Daemon)
		}
		return k.Public().(ed25519.PublicKey), true
	}, func(Claim) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	n, s := signed(t, id, k, c)
	p, err := id.Verify(c, n, s)
	if err != nil {
		t.Fatal(err)
	}
	revoke = true
	if p.Valid(c) {
		t.Fatal("permit survived concurrent revocation")
	}
	if _, err := id.Challenge(c); err == nil {
		t.Fatal("challenge survived concurrent revocation")
	}
}

func TestPermitEndWithoutSubsequentReads(t *testing.T) {
	for _, reason := range []string{"expires", "revoke", "isolation lost"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k, c := machineKey(t), machineClaim()
				live := true
				id := machineIdentity(t, k, func(Claim) bool { return live })
				n, s := signed(t, id, k, c)
				time.Sleep(proofLifetime / 2)
				p, err := id.Verify(c, n, s)
				if err != nil {
					t.Fatal(err)
				}
				ended := make(chan struct{})
				stop := p.OnEnd(func() { close(ended) })
				defer stop()
				detached := p.OnEnd(func() { t.Error("stopped watcher called") })
				if !detached() {
					t.Fatal("ended too early")
				}
				switch reason {
				case "expires":
					time.Sleep(proofLifetime / 2)
				case "revoke":
					id.Revoke(c.Owner, c.Daemon)
				case "isolation lost":
					live = false
					if p.Valid(c) {
						t.Fatal("unexpected authorization")
					}
				}
				synctest.Wait()
				select {
				case <-ended:
				default:
					t.Fatal("missing withdrawal notification")
				}
				id.Revoke(c.Owner, c.Daemon)
				if p.Valid(c) {
					t.Fatal("retired permit remained valid")
				}
			})
		})
	}
}

func TestIdentityLiveChecksOnlyLocalProofs(t *testing.T) {
	k, c := machineKey(t), machineClaim()
	external := true
	id := machineIdentity(t, k, func(Claim) bool {
		if !external {
			t.Fatal("local check invoked isolation callback")
		}
		return true
	})
	n, s := signed(t, id, k, c)
	p, err := id.Verify(c, n, s)
	if err != nil {
		t.Fatal(err)
	}
	external = false
	other := c
	other.Generation++
	copied := *p
	if !id.Live(c, p) || id.Live(c) || id.Live(c, nil) || id.Live(other, p) || id.Live(c, p, &copied) || machineIdentity(t, k, func(Claim) bool { return true }).Live(c, p) {
		t.Fatal("local proof check did not enforce issuer, claim and permit identity")
	}
	id.Revoke(c.Owner, c.Daemon)
	if id.Live(c, p) {
		t.Fatal("revoked proof remained live")
	}
}

func TestIdentitySingleAttachment(t *testing.T) {
	c, k := machineClaim(), machineKey(t)
	id := machineIdentity(t, k, func(Claim) bool { return true })
	issue := func() *Permit {
		t.Helper()
		n, sig := signed(t, id, k, c)
		p, err := id.Verify(c, n, sig)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first, next := issue(), issue()
	copy := *first
	if id.Attach(c, &copy, nil) || id.Attach(c, next, first) {
		t.Fatal("accepted copy or renewal without a live owner")
	}
	results := make(chan bool, 16)
	for range cap(results) {
		go func() { results <- id.Attach(c, first, nil) }()
	}
	count := 0
	for range cap(results) {
		if <-results {
			count++
		}
	}
	if count != 1 || !id.Valid(first, c) || !id.Attach(c, next, first) {
		t.Fatalf("expected one owner and continuous renewal, got %d owners", count)
	}
	first.Release()
	first.Release()
	if id.Valid(first, c) || !id.Valid(next, c) || id.Attach(c, next, nil) {
		t.Fatal("release or attachment crossed permits")
	}
	next.Release()
	if next.Valid(c) {
		t.Fatal("released permit still valid")
	}
}
