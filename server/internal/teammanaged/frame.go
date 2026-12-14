package teammanaged

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"unicode/utf8"
)

// Frame is the private, length-delimited controller protocol. It never
// transports signing keys, provider credentials, host paths or task tokens.
type Frame struct {
	Op           string `json:"op"`
	Claim        *Claim `json:"claim,omitempty"`
	Version      int64  `json:"version,omitempty"`
	Nonce        []byte `json:"nonce,omitempty"`
	Proof        []byte `json:"proof,omitempty"`
	Witness      []byte `json:"witness,omitempty"`
	Data         []byte `json:"data,omitempty"`
	File         string `json:"file,omitempty"`
	Installation int64  `json:"installation,omitempty"`
	Repository   int64  `json:"repository,omitempty"`
	Commit       string `json:"commit,omitempty"`
	Path         string `json:"path,omitempty"`
}

// One MiB of base64-encoded input plus a bounded envelope.
const maxFrame = 1400 << 10

func ReadFrame(r *bufio.Reader) (Frame, error) {
	return readFrame(r, maxFrame)
}

func readFrame(r *bufio.Reader, limit uint32) (Frame, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n == 0 || n > limit {
		return Frame{}, errProof
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return Frame{}, err
	}
	var f Frame
	if !utf8.Valid(b) || json.Unmarshal(b, &f) != nil || f.Op == "" {
		return Frame{}, errProof
	}
	// The protocol has one encoder. Reject unknown, duplicate and aliased fields.
	if expected, err := json.Marshal(f); err != nil || !bytes.Equal(expected, b) {
		return Frame{}, errProof
	}
	return f, nil
}

func WriteFrame(w io.Writer, f Frame) error {
	if f.Op == "" || len(f.Data) > 1<<20 {
		return errProof
	}
	b, err := json.Marshal(f)
	if err != nil || len(b) > maxFrame {
		return errProof
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(b)))
	for _, part := range [][]byte{size[:], b} {
		if n, err := w.Write(part); err != nil {
			return err
		} else if n != len(part) {
			return io.ErrShortWrite
		}
	}
	return nil
}
