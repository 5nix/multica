package teamrepos

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const targetQuery = `query Target($id: ID!, $head: String!, $base: String!) {
 node(id:$id) { ... on Repository {
  id nameWithOwner
  head:ref(qualifiedName:$head) { id name target { oid } }
  base:ref(qualifiedName:$base) { id name target { oid } }
 } }
}`
const commitMutation = `mutation Commit($input: CreateCommitOnBranchInput!) {
 createCommitOnBranch(input:$input) { clientMutationId ref { id name } commit { oid repository { id } parents(first:2) { nodes { oid } } } }
}`
const prFields = `number isDraft headRefName baseRefName headRefOid baseRefOid headRepository { id } repository { id }`
const draftMutation = `mutation Draft($input: CreatePullRequestInput!) {
 createPullRequest(input:$input) { clientMutationId pullRequest { ` + prFields + ` } }
}`
const draftsQuery = `query Drafts($id:ID!, $head:String!, $base:String!) {
 node(id:$id) { ... on Repository { id pullRequests(first:2, states:[OPEN], headRefName:$head, baseRefName:$base) {
 nodes { ` + prFields + ` }
 } } }
}`

type gitRef struct {
	ID, Name string
	Target   struct{ OID string }
}
type publicationTarget struct {
	ID, NameWithOwner string
	Head, Base        gitRef
}
type nodeIdentity struct{ ID string }
type draftPR struct {
	Number                                           int64
	IsDraft                                          bool
	HeadRefName, BaseRefName, HeadRefOID, BaseRefOID string
	HeadRepository, Repository                       nodeIdentity
}

func (pr draftPR) matches(repo publicationTarget, p Publication) bool {
	return validID(pr.Number) && pr.IsDraft && pr.Repository.ID == repo.ID && pr.HeadRepository.ID == repo.ID && pr.HeadRefName == p.Branch && pr.BaseRefName == p.Base && pr.HeadRefOID == p.ExpectedHead && pr.BaseRefOID == p.ExpectedBase
}

// Only fixed operations can reach this endpoint. Do not send a replayable
// request body or return provider messages containing private input.
func (c *GitHubCatalog) graph(ctx context.Context, token, query string, vars map[string]any, out any) error {
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return ErrDenied
	}
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return ErrDenied
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.github.com/graphql", bytes.NewReader(body))
	if err != nil {
		return ErrUnavailable
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ErrUnavailable
	}
	const max = 128 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	var envelope struct {
		Data   json.RawMessage
		Errors json.RawMessage
	}
	if err != nil || len(data) > max || !unambiguousJSON(data) || json.Unmarshal(data, &envelope) != nil || len(envelope.Errors) != 0 || len(envelope.Data) == 0 || envelope.Data[0] != '{' || json.Unmarshal(envelope.Data, out) != nil {
		return ErrUnavailable
	}
	return nil
}

func (c *GitHubCatalog) publicationTarget(ctx context.Context, a authorization, p Publication) (publicationTarget, error) {
	var empty publicationTarget
	install, token, err := c.access(ctx, a.principal)
	if err != nil {
		return empty, err
	}
	defer c.releaseRead(a.principal, token)
	if a.all && !install.All {
		return empty, ErrDenied
	}
	r, err := c.repositoryWithToken(ctx, a.principal, a.RepositoryID, token)
	if err != nil {
		return empty, err
	}
	if r.NodeID == "" || r.Permissions == nil || a.Scope.Source == Personal && !r.Permissions.Push {
		return empty, ErrDenied
	}
	return c.resolveRefs(ctx, token, r.NodeID, r.FullName, p)
}

func (c *GitHubCatalog) resolveRefs(ctx context.Context, token, id, fullName string, p Publication) (publicationTarget, error) {
	var empty publicationTarget
	base := p.Base
	if base == "" {
		base = p.Branch
	}
	var response struct{ Node publicationTarget }
	if err := c.graph(ctx, token, targetQuery, map[string]any{"id": id, "head": "refs/heads/" + p.Branch, "base": "refs/heads/" + base}, &response); err != nil {
		return empty, err
	}
	repo := response.Node
	if repo.ID != id || repo.NameWithOwner != fullName || repo.Head.ID == "" || repo.Head.Name != p.Branch || !validObjectID(repo.Head.Target.OID) ||
		repo.Base.ID == "" || repo.Base.Name != base || !validObjectID(repo.Base.Target.OID) || (repo.Head.ID == repo.Base.ID) != (p.Operation == Push) {
		return empty, ErrDenied
	}
	return repo, nil
}

func (c *GitHubCatalog) mutate(ctx context.Context, token string, repo publicationTarget, p Publication) (PublicationResult, error) {
	var empty PublicationResult
	nonce := rand.Text()
	input := map[string]any{"clientMutationId": nonce}
	vars := map[string]any{"input": input}
	if p.Operation == CreatePR {
		input["repositoryId"], input["headRepositoryId"] = repo.ID, repo.ID
		input["title"], input["body"], input["draft"] = p.Title, p.Body, true
		input["headRefName"], input["baseRefName"] = p.Branch, p.Base
		var response struct {
			CreatePullRequest struct {
				ClientMutationID string
				PullRequest      draftPR
			}
		}
		if err := c.graph(ctx, token, draftMutation, vars, &response); err != nil {
			return empty, err
		}
		created := response.CreatePullRequest
		if created.ClientMutationID != nonce || !created.PullRequest.matches(repo, p) {
			return empty, ErrUncertain
		}
		return PublicationResult{PullRequest: created.PullRequest.Number}, nil
	}
	if p.Operation != Push {
		return empty, ErrDenied
	}
	changes := map[string][]map[string]string{}
	for _, f := range p.Files {
		if f.Delete {
			changes["deletions"] = append(changes["deletions"], map[string]string{"path": f.Path})
		} else {
			changes["additions"] = append(changes["additions"], map[string]string{"path": f.Path, "contents": base64.StdEncoding.EncodeToString(f.Content)})
		}
	}
	input["branch"] = map[string]string{"id": repo.Head.ID}
	input["message"] = map[string]string{"headline": p.Title, "body": p.Body}
	input["expectedHeadOid"], input["fileChanges"] = p.ExpectedHead, changes
	var response struct {
		CreateCommitOnBranch struct {
			ClientMutationID string
			Ref              gitRef
			Commit           struct {
				OID        string
				Repository nodeIdentity
				Parents    struct{ Nodes []struct{ OID string } }
			}
		}
	}
	if err := c.graph(ctx, token, commitMutation, vars, &response); err != nil {
		return empty, err
	}
	created := response.CreateCommitOnBranch
	commit := created.Commit
	if created.ClientMutationID != nonce || created.Ref.ID != repo.Head.ID || created.Ref.Name != p.Branch ||
		commit.Repository.ID != repo.ID || !validObjectID(commit.OID) || commit.OID == p.ExpectedHead || len(commit.Parents.Nodes) != 1 || commit.Parents.Nodes[0].OID != p.ExpectedHead {
		return empty, ErrUncertain
	}
	return PublicationResult{Commit: commit.OID}, nil
}

func (c *GitHubCatalog) checkTarget(ctx context.Context, a authorization, token string, repo publicationTarget) error {
	r, err := c.repositoryWithToken(ctx, a.principal, a.RepositoryID, token)
	if err != nil {
		return err
	}
	if r.NodeID != repo.ID || r.FullName != repo.NameWithOwner || a.Scope.Source == Personal && !r.Permissions.Push {
		return ErrDenied
	}
	return nil
}

type pullRequestReader interface {
	ReleaseInstallationToken(string)
	PullRequestReadToken(context.Context, GitHubRegistration, int64) (string, error)
}

func (c *GitHubCatalog) findDraft(ctx context.Context, a authorization, p Publication, repo publicationTarget) (draftPR, error) {
	install, token, err := c.verify(ctx, a.principal)
	if err != nil {
		return draftPR{}, err
	}
	if a.all && !install.All {
		return draftPR{}, ErrDenied
	}
	if a.Scope.Source == Organization {
		issuer, ok := c.tokens.(pullRequestReader)
		if !ok {
			return draftPR{}, ErrDenied
		}
		token, err = issuer.PullRequestReadToken(ctx, c.entries[a.Scope.InstallationID], a.RepositoryID)
		if err != nil {
			return draftPR{}, tokenError(err)
		}
		defer issuer.ReleaseInstallationToken(token)
	}
	var data struct {
		Node struct {
			ID           string
			PullRequests *struct{ Nodes []draftPR }
		}
	}
	if err = c.graph(ctx, token, draftsQuery, map[string]any{"id": repo.ID, "head": p.Branch, "base": p.Base}, &data); err != nil {
		return draftPR{}, err
	}
	if data.Node.ID != repo.ID || data.Node.PullRequests == nil || data.Node.PullRequests.Nodes == nil {
		return draftPR{}, ErrUnavailable
	}
	prs := data.Node.PullRequests.Nodes
	if len(prs) == 1 {
		pr := prs[0]
		if validID(pr.Number) && pr.IsDraft && pr.Repository.ID == repo.ID && pr.HeadRepository.ID == repo.ID && pr.HeadRefName == p.Branch && pr.BaseRefName == p.Base && validObjectID(pr.HeadRefOID) && validObjectID(pr.BaseRefOID) {
			return pr, nil
		}
	}
	return draftPR{}, nil
}
