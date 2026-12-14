package teamrepos

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Publication describes one commit on an existing branch or one same-repo
// draft pull request. The controller must approve the exact bytes and target.
type Publication struct {
	Operation            Operation
	Branch, ExpectedHead string
	Base, ExpectedBase   string
	Title, Body          string
	Files                []FileChange
	// A draft follows mutable refs. Creation cannot atomically compare their
	// tips, so approval must explicitly allow this behavior.
	TrackBranchUpdates bool `json:",omitempty"`
}

type FileChange struct {
	Path    string
	Content []byte
	Delete  bool
}

func validBranch(name string) bool {
	if name == "" || len(name) > 255 || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "refs/") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.ContainsAny(name, " ~^:?*[\\") || name == "@" || name == "HEAD" || !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part[0] == '.' || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func (p Publication) valid() bool {
	if !validBranch(p.Branch) || !validObjectID(p.ExpectedHead) || len(p.Title) > 256 || strings.TrimSpace(p.Title) == "" || !utf8.ValidString(p.Title) || strings.IndexFunc(p.Title, unicode.IsControl) >= 0 || len(p.Body) > 32<<10 || !utf8.ValidString(p.Body) || strings.IndexByte(p.Body, 0) >= 0 {
		return false
	}
	if p.Operation == CreatePR {
		return p.TrackBranchUpdates && validBranch(p.Base) && p.Branch != p.Base && validObjectID(p.ExpectedBase) && p.ExpectedHead != p.ExpectedBase && len(p.Files) == 0
	}
	if p.TrackBranchUpdates || p.Operation != Push || p.Base != "" || p.ExpectedBase != "" || len(p.Files) == 0 || len(p.Files) > 100 {
		return false
	}
	seen := map[string]bool{}
	left := maxFileSize
	for _, f := range p.Files {
		parts := filePath(f.Path)
		if len(parts) == 0 || strings.EqualFold(parts[0], ".github") || seen[f.Path] || f.Delete && len(f.Content) > 0 || len(f.Content) > left {
			return false
		}
		seen[f.Path] = true
		left -= len(f.Content)
	}
	return true
}

// Digest is for the trusted approval store. The binding omits the physical
// attempt so an authorized successor can inspect an earlier uncertain result.
func (p Publication) Digest(b Binding) (string, error) {
	if !p.valid() || b.Operation != p.Operation || b.RootTaskID == "" || b.EffectID == "" || b.Initiator.User == "" || b.Project == "" || b.Chat != "" || !validID(b.RepositoryID) {
		return "", ErrDenied
	}
	if len(p.Files) == 0 {
		p.Files = nil
	}
	encoded, err := json.Marshal([]any{"publication-v1", b.Scope, b.RepositoryID, b.Project, b.Agent, b.Initiator.User, b.RootTaskID, b.EffectID, p})
	if err != nil {
		return "", ErrDenied
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func (s *Service) publication(ctx context.Context, claim Claim, id int64, p Publication) (*GitHubCatalog, authorization, Publication, error) {
	c, ok := s.github.(*GitHubCatalog)
	if !ok || c == nil || s.local == nil || !p.valid() {
		return nil, authorization{}, Publication{}, ErrDenied
	}
	// Freeze all buffers before calling any potentially blocking resolver.
	p.Files = append([]FileChange(nil), p.Files...)
	for i := range p.Files {
		p.Files[i].Content = bytes.Clone(p.Files[i].Content)
	}
	a, err := s.resolveAuthorization(ctx, claim, id, p.Operation)
	if err != nil {
		return nil, authorization{}, Publication{}, err
	}
	digest, err := p.Digest(a.Binding)
	if err != nil || digest != a.ApprovedWrite {
		return nil, authorization{}, Publication{}, ErrDenied
	}
	return c, a, p, nil
}

type PublicationResult struct {
	Commit      string
	PullRequest int64
}

type writeTokens interface {
	ReleaseInstallationToken(string)
	WriteInstallationToken(context.Context, GitHubRegistration, int64, Operation) (string, error)
}

// Publish cannot be called through an ordinary read selection or chat grant.
// Only a failure known to precede the mutation may release its reservation.
func (s *Service) Publish(ctx context.Context, claim Claim, id int64, plan Publication) (PublicationResult, error) {
	var empty PublicationResult
	c, a, p, err := s.publication(ctx, claim, id, plan)
	if err != nil {
		return empty, err
	}
	key := effectKey(claim.Workspace, a.RootTaskID, a.EffectID)
	if err = s.reserve(key, a); err != nil {
		return empty, err
	}
	defer s.inFlight.Done()
	abort := func(err error) (PublicationResult, error) { return empty, s.abortUndispatched(key, err) }
	if err = s.confirm(ctx, a); err != nil {
		return abort(err)
	}
	repo, err := c.publicationTarget(ctx, a, p)
	if err != nil {
		return abort(err)
	}
	if repo.Head.Target.OID != p.ExpectedHead || p.Operation == CreatePR && repo.Base.Target.OID != p.ExpectedBase {
		return abort(ErrStale)
	}
	if err = s.confirm(ctx, a); err != nil {
		return abort(err)
	}
	install, token, err := c.verifyOperation(ctx, a.principal, p.Operation)
	if err != nil {
		return abort(err)
	}
	if a.all && !install.All {
		return abort(ErrDenied)
	}
	if a.Scope.Source == Organization {
		tokens, ok := c.tokens.(writeTokens)
		if !ok {
			return abort(ErrDenied)
		}
		token, err = tokens.WriteInstallationToken(ctx, c.entries[a.Scope.InstallationID], id, p.Operation)
		if err != nil {
			return abort(tokenError(err))
		}
		defer tokens.ReleaseInstallationToken(token)
	}
	// A token may have rotated while resolving refs. Recheck membership in
	// this installation with precisely the credential used for the mutation.
	if err = c.checkTarget(ctx, a, token, repo); err != nil {
		return abort(err)
	}
	if p.Operation == CreatePR {
		// Narrow the window after token issuance. A change during the mutation
		// itself is detectable only in the receipt and must not trigger replay.
		latest, err := c.resolveRefs(ctx, token, repo.ID, repo.NameWithOwner, p)
		if err != nil {
			return abort(err)
		}
		if latest != repo {
			return abort(ErrStale)
		}
	}
	if err = s.confirm(ctx, a); err != nil {
		return abort(err)
	}
	result, err := c.mutate(ctx, token, repo, p)
	if err != nil {
		return empty, ErrUncertain
	}
	if err = s.complete(key); err != nil {
		return empty, err
	}
	if err = s.confirm(ctx, a); err != nil {
		// Never disclose the receipt after withdrawal. The operation did
		// complete, so a caller must not interpret this as a preflight denial.
		return empty, ErrDuplicate
	}
	return result, nil
}

// PublicationObservation describes current provider state. A matching branch
// or draft alone cannot prove which request produced it. Inspection never
// clears a pending reservation or authorizes a second mutation.
type PublicationObservation struct {
	Confirmed     bool
	ObservedHead  string
	MatchingDraft int64
	DivergedDraft int64
}

func (s *Service) InspectPublication(ctx context.Context, claim Claim, id int64, plan Publication) (PublicationObservation, error) {
	var empty PublicationObservation
	c, a, p, err := s.publication(ctx, claim, id, plan)
	if err != nil {
		return empty, err
	}
	key := effectKey(claim.Workspace, a.RootTaskID, a.EffectID)
	s.mu.Lock()
	state, found := s.writes[key]
	s.mu.Unlock()
	if !found || state.digest != a.ApprovedWrite {
		return empty, ErrDenied
	}
	repo, err := c.publicationTarget(ctx, a, p)
	if err != nil {
		return empty, err
	}
	observed := PublicationObservation{Confirmed: state.status == ErrDuplicate, ObservedHead: repo.Head.Target.OID}
	if p.Operation == CreatePR {
		draft, err := c.findDraft(ctx, a, p, repo)
		if err != nil {
			return empty, err
		}
		if draft.matches(repo, p) {
			observed.MatchingDraft = draft.Number
		} else {
			observed.DivergedDraft = draft.Number
		}
	}
	if err = c.recheckPublication(ctx, a, repo); err != nil {
		return empty, err
	}
	if err = s.confirm(ctx, a); err != nil {
		return empty, err
	}
	return observed, nil
}

func (c *GitHubCatalog) recheckPublication(ctx context.Context, a authorization, repo publicationTarget) error {
	install, token, err := c.access(ctx, a.principal)
	if err != nil {
		return err
	}
	defer c.releaseRead(a.principal, token)
	if a.all && !install.All {
		return ErrDenied
	}
	return c.checkTarget(ctx, a, token, repo)
}
