//go:build darwin || linux

package teamexec

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	toolCompletion  = `{"done":true}` + "\n"
	maxToolLine     = 64 << 10 // Includes the terminating LF.
	maxPipeBytes    = 1 << 20  // Per direction, including JSON framing.
	maxToolRequests = 256
)

var errToolProtocol = errors.New("invalid tool stream")

type toolReply struct {
	OK   bool   `json:"ok"`
	Data string `json:"data,omitempty"`
}

// The caller closes the pipes on cancellation to unblock pending I/O.
func (a *attempt) serveTools(ctx context.Context, in io.Reader, out io.Writer) error {
	reader := bufio.NewReaderSize(in, maxToolLine)
	received, sent := 0, 0
	for count := 0; ; count++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := reader.ReadSlice('\n')
		// A clean process exit alone cannot distinguish completion from a
		// stream cut at a request boundary. No tool may follow this frame.
		if err == nil && string(line) == toolCompletion {
			if _, err := reader.ReadByte(); err != io.EOF {
				return errToolProtocol
			}
			return ctx.Err()
		}
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
		received += len(line)
		if count >= maxToolRequests || received > maxPipeBytes {
			return errToolProtocol
		}
		q, ok := decodeToolRequest(line)
		if !ok {
			return errToolProtocol
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := a.tool(q)
		reply := toolReply{}
		switch {
		case err == nil:
			if len(data) > maxPipeBytes-sent || !utf8.ValidString(data) {
				return errToolProtocol
			}
			reply = toolReply{OK: true, Data: data}
		case errors.Is(err, denied), errors.Is(err, fs.ErrNotExist):
			// Missing files and denied operations are indistinguishable.
		default:
			return err
		}
		payload, err := json.Marshal(reply)
		if err != nil {
			return err
		}
		payload = append(payload, '\n')
		sent += len(payload)
		if sent > maxPipeBytes {
			return errToolProtocol
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := out.Write(payload)
		if err != nil {
			return err
		}
		if n != len(payload) {
			return io.ErrShortWrite
		}
	}
}

func decodeToolRequest(line []byte) (request, bool) {
	var q request
	fields := map[string]*string{"op": &q.Op, "name": &q.Name, "data": &q.Data}
	ok := decodeStringFields(line, fields)
	return q, ok && fields["op"] == nil && fields["name"] == nil
}

func decodeStringFields(line []byte, fields map[string]*string) bool {
	if !utf8.Valid(line) || !validToolEscapes(line) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(line))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	for d.More() {
		tok, err := d.Token()
		key, ok := tok.(string)
		if err != nil || !ok || fields[key] == nil {
			return false
		}
		tok, err = d.Token()
		value, ok := tok.(string)
		if err != nil || !ok {
			return false
		}
		*fields[key] = value
		delete(fields, key)
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

// encoding/json silently replaces unpaired UTF-16 escapes with U+FFFD.
func validToolEscapes(line []byte) bool {
	for len(line) > 0 {
		i := bytes.IndexByte(line, '\\')
		if i < 0 {
			return true
		}
		line = line[i:]
		if len(line) < 2 {
			return false
		}
		if line[1] != 'u' {
			line = line[2:]
			continue
		}
		if len(line) < 6 {
			return false
		}
		code, err := strconv.ParseUint(string(line[2:6]), 16, 16)
		if err != nil {
			return false
		}
		line = line[6:]
		if utf16.IsSurrogate(rune(code)) {
			if len(line) < 6 || !bytes.HasPrefix(line, []byte(`\u`)) {
				return false
			}
			low, err := strconv.ParseUint(string(line[2:6]), 16, 16)
			if err != nil || utf16.DecodeRune(rune(code), rune(low)) == utf8.RuneError {
				return false
			}
			line = line[6:]
		}
	}
	return true
}
