package teamrepos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/multica-ai/multica/server/internal/util"
)

type Candidate struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type registration struct {
	Workspace    string      `json:"workspace_id"`
	Owner        string      `json:"owner_id"`
	AccountID    int64       `json:"account_id"`
	ID           int64       `json:"id"`
	Account      string      `json:"account"`
	Source       Source      `json:"source"`
	All          bool        `json:"installation_all"`
	Repositories []Candidate `json:"repositories"`
}

type entry struct {
	principal    Principal
	account      string
	all          bool
	repositories []Candidate
	names        map[int64]string
}

// Synthetic is an immutable local catalog. No operation contacts a provider.
type Synthetic struct {
	entries map[int64]entry
	order   []int64
}

var ErrCursor = errors.New("invalid repository cursor")

func validUUID(s string) bool {
	u, err := util.ParseUUID(s)
	return err == nil && u.Bytes != [16]byte{} && util.UUIDToString(u) == s
}

func validID(id int64) bool { return id > 0 && id < 1<<53 }

func NewSynthetic(raw []byte) (*Synthetic, error) {
	var config struct {
		Installations []registration `json:"installations"`
	}
	invalid := errors.New("invalid synthetic installation catalog")
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&config) != nil || d.Decode(new(any)) != io.EOF || config.Installations == nil {
		return nil, invalid
	}
	c := &Synthetic{entries: make(map[int64]entry)}
	accounts := make(map[int64]bool)
	repos := make(map[int64]bool)
	for _, r := range config.Installations {
		if !validUUID(r.Workspace) || !validID(r.ID) || !validID(r.AccountID) || strings.TrimSpace(r.Account) == "" || accounts[r.AccountID] || c.entries[r.ID].account != "" {
			return nil, invalid
		}
		if !(r.Source == Personal && validUUID(r.Owner) || r.Source == Organization && r.Owner == "") {
			return nil, invalid
		}
		accounts[r.AccountID] = true
		names := make(map[int64]string)
		for _, repo := range r.Repositories {
			if !validID(repo.ID) || repos[repo.ID] || strings.TrimSpace(repo.Name) == "" {
				return nil, invalid
			}
			repos[repo.ID] = true
			names[repo.ID] = repo.Name
		}
		p := Principal{Scope: Scope{Workspace: r.Workspace, Source: r.Source, AccountID: r.AccountID, InstallationID: r.ID}, User: r.Owner}
		c.entries[r.ID] = entry{p, r.Account, r.All, r.Repositories, names}
		c.order = append(c.order, r.ID)
	}
	return c, nil
}

// Manager binds a live workspace member to the registered synthetic account.
func (c *Synthetic) Manager(a Actor, id int64) (Actor, Scope, string, bool) {
	e, ok := c.entries[id]
	if e.principal.Source == Personal {
		a.GitHubID = e.principal.AccountID
	}
	p, _, err := principalFor(e.principal.Scope, a, true)
	if !ok || err != nil || p != e.principal {
		return Actor{}, Scope{}, "", false
	}
	return a, p.Scope, e.account, true
}

func (c *Synthetic) IDs() []int64 { return append([]int64(nil), c.order...) }

func (c *Synthetic) Installation(_ context.Context, p Principal) (Installation, error) {
	e, ok := c.entries[p.InstallationID]
	if !ok || e.principal != p {
		return Installation{}, ErrDenied
	}
	return Installation{Scope: p.Scope, Active: true, All: e.all}, nil
}

func (c *Synthetic) Repository(_ context.Context, p Principal, id int64, op Operation) (Repository, error) {
	e := c.entries[p.InstallationID]
	name, ok := e.names[id]
	if !ok || e.principal != p || op != Read {
		return Repository{}, ErrDenied
	}
	return Repository{Scope: p.Scope, ID: id, Name: name}, nil
}

func (c *Synthetic) Search(_ context.Context, p Principal, q, cursor string) ([]Repository, string, error) {
	e, ok := c.entries[p.InstallationID]
	if !ok || e.principal != p {
		return nil, "", ErrDenied
	}
	start := 0
	if cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err != nil || n <= 0 || n >= len(e.repositories) || strconv.Itoa(n) != cursor {
			return nil, "", ErrCursor
		}
		start = n
	}
	q = strings.ToLower(strings.TrimSpace(q))
	var page []Repository
	for i := start; i < len(e.repositories); i++ {
		r := e.repositories[i]
		if !strings.Contains(strings.ToLower(r.Name), q) {
			continue
		}
		if len(page) == 30 {
			return page, strconv.Itoa(i), nil
		}
		page = append(page, Repository{Scope: p.Scope, ID: r.ID, Name: r.Name})
	}
	return page, "", nil
}

func (*Synthetic) Write(context.Context, Binding, Operation) error { return ErrDenied }
