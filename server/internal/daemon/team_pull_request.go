package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type taskPullRef struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

type taskPull struct {
	Number int         `json:"number"`
	State  string      `json:"state"`
	Head   taskPullRef `json:"head"`
	Base   taskPullRef `json:"base"`
}

type taskPullClient struct {
	client   *http.Client
	token    string
	endpoint string
}

func (c taskPullClient) call(ctx context.Context, method, path string, body any, out any) error {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client.Do(req)
	if err != nil {
		return errors.New("GitHub request not confirmed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		return fmt.Errorf("GitHub returned HTTP %d", res.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(out) != nil {
		return errors.New("invalid GitHub response")
	}
	return nil
}

// Only the server-selected repository and task branch can be published.
// A retry reuses the open PR. Never merge a different head, even if someone
// updates the task branch between the lookup and the merge.
func publishTaskPR(ctx context.Context, transport http.RoundTripper, repoURL, branch, sha, token, title string, merge bool) (string, error) {
	fullName, ok := strings.CutPrefix(repoURL, "https://github.com/")
	owner, repo, split := strings.Cut(fullName, "/")
	if !ok || !split || owner == "" || repo == "" || strings.ContainsAny(repo, "/?#") {
		return "", errors.New("invalid GitHub repository")
	}
	client := taskPullClient{
		client:   &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		endpoint: "https://api.github.com/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/pulls",
		token:    token,
	}
	query := url.Values{"head": {owner + ":" + branch}, "base": {"main"}, "state": {"open"}}
	var pulls []taskPull
	if err := client.call(ctx, http.MethodGet, "?"+query.Encode(), nil, &pulls); err != nil {
		return "", fmt.Errorf("cannot check existing pull requests: %w", err)
	}
	var pr taskPull
	switch len(pulls) {
	case 0:
		if title == "" {
			title = "Update from " + branch
		}
		if err := client.call(ctx, http.MethodPost, "", map[string]string{"base": "main", "head": branch, "title": title}, &pr); err != nil {
			return "", fmt.Errorf("PR creation not confirmed; check main, existing PRs and differences: %w", err)
		}
	case 1:
		pr = pulls[0]
	default:
		return "", errors.New("multiple matching pull requests")
	}
	if pr.Number <= 0 || pr.State != "open" || pr.Head.Ref != branch || pr.Base.Ref != "main" ||
		!strings.EqualFold(pr.Head.Repo.FullName, fullName) || !strings.EqualFold(pr.Base.Repo.FullName, fullName) || pr.Head.SHA != sha {
		return "", errors.New("pull request does not match the pushed commit and destination")
	}
	link := fmt.Sprintf("%s/pull/%d", repoURL, pr.Number)
	if merge {
		var result struct {
			Merged bool `json:"merged"`
		}
		err := client.call(ctx, http.MethodPut, fmt.Sprintf("/%d/merge", pr.Number), map[string]string{"sha": sha}, &result)
		if err != nil || !result.Merged {
			return link, errors.New("merge not confirmed; check the PR status, required reviews, checks and conflicts")
		}
	}
	return link, nil
}
