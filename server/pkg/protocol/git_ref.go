package protocol

import (
	"errors"
	"fmt"
	"strings"
)

// GitRefMaxLength caps the stored checkout ref. Git's own limit is the
// filesystem's, but a loose ref has to fit in a file name, so 255 is the
// conservative ceiling every platform honors — far past any real branch name.
// The cap exists to stop a pasted document from reaching the database, not to
// police naming.
const GitRefMaxLength = 255

// ValidateGitRef rejects input git itself could never resolve, and nothing
// more. It mirrors the subset of `git check-ref-format` that applies to a ref a
// user types, so every branch, tag and commit SHA we advertise stays
// acceptable — the check is about SHAPE only.
//
// Whether the ref exists on the remote is a different question, answered at
// checkout time by the daemon. It must not gate saving project config: the
// daemon may be offline, the repository may be private, and the server cannot
// inspect the repository at all. An empty ref is valid and means "use the
// repository's default branch".
//
// Keep in sync with validateGitRef in packages/core/github/repo-ref.ts, which
// gives the same verdict in the UI before the request is sent.
func ValidateGitRef(ref string) error {
	if ref == "" {
		return nil
	}
	if len(ref) > GitRefMaxLength {
		return fmt.Errorf("ref must be at most %d characters", GitRefMaxLength)
	}
	// ASCII control characters, DEL, space, and the characters git reserves
	// for its own revision syntax.
	for _, r := range ref {
		if r <= ' ' || r == '\x7f' || strings.ContainsRune("~^:?*[\\", r) {
			return errors.New("ref must not contain spaces, control characters, or any of ~ ^ : ? * [ \\")
		}
	}
	// Path-shape rules. "@{" is reflog syntax, a lone "@" is shorthand for
	// HEAD, ".." would read as a range, and ".lock" is what git names its own
	// lock files.
	if strings.Contains(ref, "..") ||
		strings.Contains(ref, "@{") ||
		ref == "@" ||
		strings.HasPrefix(ref, "/") ||
		strings.HasSuffix(ref, "/") ||
		strings.Contains(ref, "//") ||
		strings.HasSuffix(ref, ".") {
		return errors.New("ref is not a valid branch, tag, or commit")
	}
	for _, segment := range strings.Split(ref, "/") {
		if strings.HasPrefix(segment, ".") || strings.HasSuffix(segment, ".lock") {
			return errors.New("ref is not a valid branch, tag, or commit")
		}
	}
	return nil
}
