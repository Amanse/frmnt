// Package packages provides typed package catalog and scoped observations.
package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"frmnt/internal/backend/homebrew"
	"frmnt/internal/config"
	"frmnt/internal/model"
)

type Catalog struct {
	Runner model.Runner
	Strict bool
	Public *PublicCatalog
}

type Detail struct {
	ID          model.ID `json:"id"`
	Description string   `json:"description,omitempty"`
	Developer   string   `json:"developer,omitempty"`
	Homepage    string   `json:"homepage,omitempty"`
	Version     string   `json:"version,omitempty"`
	Tap         string   `json:"tap,omitempty"`
}

var ErrAmbiguous = errors.New("ambiguous package identity")

func catalogExecutable(c config.Config) (string, map[string]string) {
	if c.StoreSourceBrewExecutable != "" {
		return c.StoreSourceBrewExecutable, map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1"}
	}
	if c.Backend == model.Malt {
		return c.Malt.Executable, map[string]string{"MALT_PREFIX": c.Malt.Prefix, "MALT_BREW_PATH": c.Brew.Executable}
	}
	return c.Brew.Executable, map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1"}
}

// searchPackages performs read-only native package searches. Homebrew/Malt
// output is parsed per kind so formula and cask results retain typed IDs.
func (a Catalog) Search(ctx context.Context, cfg config.Config, query string, kind model.Kind) ([]model.ID, error) {
	query = strings.TrimSpace(query)
	if query == "" || strings.HasPrefix(query, "-") {
		return nil, nil
	}
	enabled := map[model.Kind]bool{model.Formula: cfg.Manage.Formulae, model.Cask: cfg.Manage.Casks}
	var kinds []model.Kind
	switch kind {
	case model.Formula:
		if enabled[model.Formula] {
			kinds = append(kinds, model.Formula)
		}
	case model.Cask:
		if enabled[model.Cask] {
			kinds = append(kinds, model.Cask)
		}
	case model.Tap:
		// Native search lists formulae/casks; installed taps remain locally
		// filterable without inventing remote tap search results.
		return nil, nil
	case "":
		if enabled[model.Formula] {
			kinds = append(kinds, model.Formula)
		}
		if enabled[model.Cask] {
			kinds = append(kinds, model.Cask)
		}
	default:
		// Extension kinds are not searched through native formula/cask search.
		return nil, nil
	}
	executable, env := catalogExecutable(cfg)
	var out []model.ID
	seen := map[model.ID]bool{}
	for _, searchKind := range kinds {
		if cfg.Backend == model.Malt && a.Public != nil {
			ids, err := a.Public.names(ctx, searchKind)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				if strings.Contains(id.Name, strings.ToLower(query)) {
					out = append(out, id)
				}
			}
			continue
		}
		args := []string{"search", query, "--" + string(searchKind)}
		r, err := a.Runner.Run(ctx, model.Command{Executable: executable, Args: args, Env: env})
		if err != nil {
			if ctx.Err() == nil && searchNoMatches(r) {
				continue
			}
			return nil, fmt.Errorf("%s search %q: %w", searchKind, query, err)
		}
		choices, parseErr := parseSearch(r.Stdout, searchKind, a.Strict)
		if parseErr != nil {
			return nil, parseErr
		}
		for _, choice := range choices {
			if !seen[choice] {
				seen[choice] = true
				out = append(out, choice)
			}
		}
	}
	return out, nil
}

func searchNoMatches(result model.Result) bool {
	text := strings.ToLower(string(result.Stderr) + "\n" + string(result.Stdout))
	return strings.Contains(text, "no formulae or casks found") ||
		strings.Contains(text, "no formula or cask found") ||
		strings.Contains(text, "no formulae found") ||
		strings.Contains(text, "no formula found") ||
		strings.Contains(text, "no casks found") ||
		strings.Contains(text, "no cask found") ||
		strings.Contains(text, "no packages found")
}

// describePackage reads optional short metadata from Homebrew's local
// formula/cask JSON. Details are best-effort UI hints and never block browsing.
func (a Catalog) Describe(ctx context.Context, cfg config.Config, id model.ID, exact bool) (Detail, error) {
	if !model.IsCanonical(id) || (id.Kind != model.Formula && id.Kind != model.Cask) {
		return Detail{}, nil
	}
	if cfg.Backend == model.Malt && cfg.StoreSourceBrewExecutable == "" {
		if a.Public != nil {
			detail, err := a.Public.describe(ctx, id)
			if errors.Is(err, errCatalogMissing) || err == nil && exact && detail.ID != id {
				return Detail{}, nil
			}
			return detail, err
		}
		return Detail{}, nil
	}
	if a.Runner == nil {
		return Detail{}, nil
	}
	executable := cfg.Brew.Executable
	if cfg.StoreSourceBrewExecutable != "" {
		executable = cfg.StoreSourceBrewExecutable
	}
	env := map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1", "HOMEBREW_NO_REQUIRE_TAP_TRUST": ""}
	r, err := a.Runner.Run(ctx, model.Command{
		Executable: executable,
		Args:       []string{"info", "--json=v2", "--" + string(id.Kind), id.Name},
		Env:        env,
	})
	if err != nil {
		return Detail{}, err
	}
	var data InfoPayload
	if err = json.Unmarshal(r.Stdout, &data); err != nil {
		return Detail{}, err
	}
	var detail Detail
	if id.Kind == model.Formula {
		for _, formula := range data.Formulae {
			candidate, err := homebrew.CanonicalPackageID(model.Formula, formula.Name, formula.FullName, formula.Tap)
			if err != nil || candidate != id && (exact || strings.Contains(id.Name, "/")) {
				continue
			}
			if detail.ID != (model.ID{}) {
				return Detail{}, ErrAmbiguous
			}
			detail = formula.detail(candidate)
		}
	} else {
		for _, cask := range data.Casks {
			candidate, err := homebrew.CanonicalPackageID(model.Cask, cask.Token, cask.FullToken, cask.Tap)
			if err != nil || candidate != id && (exact || strings.Contains(id.Name, "/")) {
				continue
			}
			if detail.ID != (model.ID{}) {
				return Detail{}, ErrAmbiguous
			}
			detail = CaskDetail(cask)
			detail.ID = candidate
		}
	}
	return detail, nil
}

type InfoPayload struct {
	Formulae []formulaInfo `json:"formulae"`
	Casks    []CaskInfo    `json:"casks"`
}

type formulaInfo struct {
	FullName string `json:"full_name"`
	Name     string `json:"name"`
	Desc     string `json:"desc"`
	Homepage string `json:"homepage"`
	Tap      string `json:"tap"`
	Versions struct {
		Stable string `json:"stable"`
	} `json:"versions"`
}

func (f formulaInfo) detail(id model.ID) Detail {
	return Detail{ID: id, Description: strings.TrimSpace(f.Desc), Homepage: f.Homepage, Version: f.Versions.Stable, Tap: f.Tap, Developer: homebrewDeveloper(f.Tap, f.Homepage)}
}

type CaskInfo struct {
	FullToken string   `json:"full_token"`
	Token     string   `json:"token"`
	Desc      string   `json:"desc"`
	Homepage  string   `json:"homepage"`
	Tap       string   `json:"tap"`
	Version   string   `json:"version"`
	Name      []string `json:"name"`
}

func CaskDetail(cask CaskInfo) Detail {
	developer := homebrewDeveloper(cask.Tap, cask.Homepage)
	if developer == "" && len(cask.Name) > 0 {
		developer = strings.TrimSpace(cask.Name[0])
	}
	return Detail{
		Description: strings.TrimSpace(cask.Desc), Homepage: cask.Homepage, Version: cask.Version, Tap: cask.Tap,
		Developer: developer,
	}
}

// homebrewDeveloper derives a concise publisher label. Homebrew metadata has
// no dedicated developer field, so third-party tap owners are used directly
// and official taps fall back to the project homepage host.
func homebrewDeveloper(tap, homepage string) string {
	owner := ""
	if before, _, ok := strings.Cut(tap, "/"); ok {
		owner = strings.TrimSpace(before)
	}
	if owner != "" && !strings.EqualFold(owner, "homebrew") {
		return owner
	}
	if homepage != "" {
		if parsed, err := url.Parse(homepage); err == nil && parsed.Host != "" {
			host := strings.ToLower(parsed.Hostname())
			if host == "github.com" || host == "www.github.com" {
				if parts := strings.Split(strings.Trim(parsed.Path, "/"), "/"); len(parts) > 0 && parts[0] != "" {
					return parts[0]
				}
			}
			host = strings.TrimPrefix(host, "www.")
			if label, _, ok := strings.Cut(host, "."); ok && label != "" && label != "github" && label != "homebrew" {
				return label
			}
		}
	}
	return owner
}

func ParseSearch(stdout []byte, kind model.Kind) []model.ID {
	ids, _ := parseSearch(stdout, kind, false)
	return ids
}

func parseSearch(stdout []byte, kind model.Kind, strict bool) ([]model.ID, error) {
	var out []model.ID
	seen := map[model.ID]bool{}
	for _, raw := range strings.Split(string(stdout), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "==>") || strings.HasPrefix(strings.ToLower(line), "error:") || strings.HasPrefix(strings.ToLower(line), "warning:") {
			continue
		}
		if strict {
			line = strings.TrimSpace(strings.TrimSuffix(line, "✔"))
		}
		id, err := model.Canonical(model.ID{Kind: kind, Name: line})
		if err != nil {
			if strict {
				return nil, errors.New("invalid package catalog result")
			}
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}
