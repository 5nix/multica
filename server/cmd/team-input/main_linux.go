// Command team-input runs a single pinned read-only helper for a trusted local
// launcher. It inherits private socket pairs and never loads provider secrets.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"time"
	"unicode"

	"github.com/multica-ai/multica/server/internal/teamexec"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	"golang.org/x/sys/unix"
)

type assignment struct {
	Environment string
	Claim       teammanaged.Claim
	Version     int64
	Executable  string
	Digest      string
	Selection   teamexec.Selection
}

var denied = errors.New("private assignment denied")

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := execute(ctx)
	cancel()
	if err != nil {
		os.Exit(1)
	}
}

func execute(ctx context.Context) error {
	if len(os.Args) != 1 || os.Geteuid() == 0 {
		return denied
	}
	// A private supervisor processes selected bytes. Do not expose them in a
	// crash dump or allow another process of the same uid to trace this one.
	if unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) != nil {
		return denied
	}
	// Check all inherited descriptors before a socket conversion can reuse
	// a missing descriptor. The child must not inherit any of the originals.
	var sockets [3]*net.UnixConn
	seen := map[uint64]bool{}
	for fd := 3; fd <= 5; fd++ {
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || seen[st.Ino] {
			return denied
		}
		seen[st.Ino] = true
		kind, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
		if err != nil || kind != unix.SOCK_STREAM {
			return denied
		}
		if _, ok := unixPeer(fd).(*unix.SockaddrUnix); !ok {
			return denied
		}
		unix.CloseOnExec(fd)
	}
	for i := range sockets {
		f := os.NewFile(uintptr(3+i), "private")
		if f == nil {
			return denied
		}
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			return denied
		}
		defer c.Close()
		var ok bool
		if sockets[i], ok = c.(*net.UnixConn); !ok {
			return denied
		}
	}
	// An inherited pipe can be blocking and ignore file deadlines. This
	// single-use process must exit even if the launcher never closes stdin.
	type request struct {
		a   assignment
		sum [sha256.Size]byte
		err error
	}
	loaded := make(chan request, 1)
	go func() {
		a, sum, err := parseAssignment(os.Stdin)
		loaded <- request{a, sum, err}
	}()
	var j assignment
	var digest [sha256.Size]byte
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r := <-loaded:
		if r.err != nil {
			return r.err
		}
		j, digest = r.a, r.sum
	}
	job := teamexec.WitnessedInput{
		Executable: j.Executable, Digest: digest, Claim: j.Claim, Version: j.Version, Selection: j.Selection,
		Machine: j.signer("machine", sockets[1]), Isolation: j.signer("isolation", sockets[2]),
	}
	return job.Run(ctx, sockets[0])
}

func unixPeer(fd int) unix.Sockaddr {
	peer, _ := unix.Getpeername(fd)
	return peer
}

func parseAssignment(r io.Reader) (assignment, [sha256.Size]byte, error) {
	var j assignment
	var digest [sha256.Size]byte
	raw, err := io.ReadAll(io.LimitReader(r, 8193))
	if err != nil || len(raw) > 8192 || json.Unmarshal(raw, &j) != nil || j.Version < 0 || j.Environment == "" ||
		len(j.Environment) > 200 || strings.TrimSpace(j.Environment) != j.Environment || strings.HasPrefix(j.Environment, "isolation/") || strings.IndexFunc(j.Environment, unicode.IsControl) >= 0 {
		return assignment{}, digest, denied
	}
	expected, err := json.Marshal(j)
	if err != nil || !bytes.Equal(raw, expected) {
		return assignment{}, digest, denied
	}
	b, err := hex.DecodeString(j.Digest)
	if err != nil || len(b) != len(digest) || hex.EncodeToString(b) != j.Digest {
		return assignment{}, digest, denied
	}
	copy(digest[:], b)
	return j, digest, nil
}

// Each signer must independently pin its role, environment, exact assignment
// and review version. A signature is never an assertion by the helper.
func (j assignment) signer(op string, c net.Conn) teammanaged.Prover {
	// Both signers compare this digest against independently provisioned
	// metadata before signing. It covers the exact helper and selection.
	b, err := json.Marshal(j)
	binding := sha256.Sum256(b)
	reader := bufio.NewReader(c)
	return func(ctx context.Context, claim teammanaged.Claim, n [32]byte) ([]byte, error) {
		if err != nil || ctx.Err() != nil || claim != j.Claim || n == [32]byte{} {
			return nil, denied
		}
		interrupt := context.AfterFunc(ctx, func() { _ = c.Close() })
		defer interrupt()
		if c.SetDeadline(time.Now().Add(2*time.Second)) != nil || teammanaged.WriteFrame(c, teammanaged.Frame{Op: op, Claim: &claim, Nonce: n[:], Version: j.Version, Data: binding[:]}) != nil {
			return nil, denied
		}
		f, err := teammanaged.ReadFrame(reader)
		if err != nil || ctx.Err() != nil || len(f.Proof) != ed25519.SignatureSize || !reflect.DeepEqual(f, teammanaged.Frame{Op: "proof", Nonce: n[:], Proof: f.Proof, Data: binding[:]}) {
			return nil, denied
		}
		return f.Proof, nil
	}
}
