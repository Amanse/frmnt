package packages

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"frmnt/internal/config"
	"frmnt/internal/model"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMaltReadOnlyPublicCatalog(t *testing.T) {
	ctx := context.Background()
	var cfg config.Config
	cfg.Backend = model.Malt
	cfg.Manage.Formulae, cfg.Manage.Casks = true, true
	public := NewPublicCatalog()
	calls := 0
	public.client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "formulae.brew.sh" || r.Method != http.MethodGet {
			t.Fatalf("unexpected catalog request: %s %s", r.Method, r.URL)
		}
		var body string
		switch r.URL.Path {
		case "/api/formula.json":
			body = `[{"name":"ripgrep"},{"name":"zstd"}]`
		case "/api/cask.json":
			body = `[{"token":"ripgrep-viewer","name":["A viewer"]}]`
		case "/api/formula/ripgrep.json":
			body = `{"name":"ripgrep","full_name":"ripgrep","tap":"homebrew/core","desc":"Text search","versions":{"stable":"1.0"}}`
		default:
			return nil, errors.New("unexpected catalog path")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	catalog := Catalog{Public: public, Strict: true}
	for range 2 {
		ids, err := catalog.Search(ctx, cfg, "grep", "")
		if err != nil || len(ids) != 2 || ids[0].Kind != model.Formula || ids[1].Kind != model.Cask {
			t.Fatalf("catalog search: %+v %v", ids, err)
		}
	}
	if calls != 2 {
		t.Fatalf("list requests for both kinds should be cached, got %d", calls)
	}
	detail, err := catalog.Describe(ctx, cfg, model.ID{Kind: model.Formula, Name: "ripgrep"}, false)
	if err != nil || detail.Version != "1.0" || detail.Description != "Text search" {
		t.Fatalf("catalog detail: %+v %v", detail, err)
	}
	public.client.Transport = testTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("catalog offline")
	})
	public.index = nil
	if _, err := catalog.Search(ctx, cfg, "grep", model.Formula); err == nil {
		t.Fatal("catalog failure was treated as an empty hit list")
	}
}
