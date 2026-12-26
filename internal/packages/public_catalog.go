package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"frmnt/internal/backend/homebrew"
	"frmnt/internal/model"
)

const publicAPI = "https://formulae.brew.sh/api/"

// PublicCatalog reads the official catalog used upstream by Malt. It avoids
// Malt's info and JSON search commands, which can initialize its installed DB.
type PublicCatalog struct {
	client http.Client
	mu     sync.Mutex
	index  map[model.Kind]catalogIndex
}

type catalogIndex struct {
	ids     []model.ID
	expires time.Time
}

func NewPublicCatalog() *PublicCatalog {
	return &PublicCatalog{
		client: http.Client{
			Timeout: 35 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 4 || req.URL.Scheme != "https" || req.URL.Host != "formulae.brew.sh" || !strings.HasPrefix(req.URL.Path, "/api/") {
					return errors.New("unexpected catalog redirect")
				}
				return nil
			},
		},
		index: make(map[model.Kind]catalogIndex),
	}
}

var errCatalogMissing = errors.New("catalog record not found")

func (p *PublicCatalog) get(ctx context.Context, path string, limit int64, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, publicAPI+path, nil)
	if err != nil {
		return err
	}
	r, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode == http.StatusNotFound {
		return errCatalogMissing
	}
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("catalog HTTP status %d", r.StatusCode)
	}
	body := &io.LimitedReader{R: r.Body, N: limit + 1}
	dec := json.NewDecoder(body)
	if err := dec.Decode(out); err != nil {
		return err
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF || body.N == 0 {
		return errors.New("invalid or oversized catalog response")
	}
	return nil
}

func (p *PublicCatalog) names(ctx context.Context, kind model.Kind) ([]model.ID, error) {
	p.mu.Lock()
	cached := p.index[kind]
	p.mu.Unlock()
	if time.Now().Before(cached.expires) {
		return cached.ids, nil
	}
	var rows []struct {
		Name  json.RawMessage
		Token string
	}
	if err := p.get(ctx, string(kind)+".json", 64<<20, &rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("empty public package index")
	}
	ids := make([]model.ID, 0, len(rows))
	seen := make(map[model.ID]bool, len(rows))
	for _, row := range rows {
		name := row.Token
		if kind == model.Formula {
			if err := json.Unmarshal(row.Name, &name); err != nil {
				return nil, err
			}
		}
		id := model.ID{Kind: kind, Name: name}
		if !model.IsCanonical(id) || strings.Contains(name, "/") || seen[id] {
			return nil, errors.New("invalid package in public catalog index")
		}
		seen[id] = true
		ids = append(ids, id)
	}
	p.mu.Lock()
	p.index[kind] = catalogIndex{ids: ids, expires: time.Now().Add(5 * time.Minute)}
	p.mu.Unlock()
	return ids, nil
}

func (p *PublicCatalog) describe(ctx context.Context, id model.ID) (Detail, error) {
	if strings.Contains(id.Name, "/") {
		return Detail{}, nil
	}
	path := string(id.Kind) + "/" + url.PathEscape(id.Name) + ".json"
	if id.Kind == model.Cask {
		var c CaskInfo
		if err := p.get(ctx, path, 2<<20, &c); err != nil {
			return Detail{}, err
		}
		d := CaskDetail(c)
		canonical, err := homebrew.CanonicalPackageID(id.Kind, c.Token, c.FullToken, c.Tap)
		if err != nil {
			return Detail{}, err
		}
		d.ID = canonical
		return d, nil
	}
	var f formulaInfo
	if err := p.get(ctx, path, 2<<20, &f); err != nil {
		return Detail{}, err
	}
	canonical, err := homebrew.CanonicalPackageID(id.Kind, f.Name, f.FullName, f.Tap)
	if err != nil {
		return Detail{}, err
	}
	return f.detail(canonical), nil
}

// RuntimeDependencies walks the published official package metadata without
// opening a native installed-package database.
func (p *PublicCatalog) RuntimeDependencies(ctx context.Context, root model.ID) ([]model.ID, bool, error) {
	seen := map[model.ID]bool{root: true}
	queue := []model.ID{root}
	for i := 0; i < len(queue); i++ {
		id := queue[i]
		if !model.IsCanonical(id) || strings.Contains(id.Name, "/") || len(queue) > 150 {
			return nil, false, errors.New("unsupported public dependency graph")
		}
		var row struct {
			Name         string    `json:"token"`
			Dependencies *[]string `json:"dependencies"`
			DependsOn    *struct {
				Formula []string `json:"formula"`
				Cask    []string `json:"cask"`
			} `json:"depends_on"`
		}
		path := string(id.Kind) + "/" + url.PathEscape(id.Name) + ".json"
		if err := p.get(ctx, path, 2<<20, &row); err != nil {
			return nil, false, err
		}
		var formulae, casks []string
		switch id.Kind {
		case model.Formula:
			if row.Dependencies == nil {
				return nil, false, errors.New("missing formula dependencies")
			}
			formulae = *row.Dependencies
		case model.Cask:
			if row.Name != id.Name || row.DependsOn == nil {
				return nil, false, errors.New("missing cask dependencies")
			}
			formulae, casks = row.DependsOn.Formula, row.DependsOn.Cask
		default:
			return nil, false, errors.New("unsupported dependency type")
		}
		for _, group := range []struct {
			kind  model.Kind
			names []string
		}{{model.Formula, formulae}, {model.Cask, casks}} {
			for _, name := range group.names {
				dep, err := model.Canonical(model.ID{Kind: group.kind, Name: name})
				if err != nil {
					return nil, false, err
				}
				if !seen[dep] {
					seen[dep] = true
					queue = append(queue, dep)
				}
			}
		}
	}
	return queue[1:], true, nil
}
