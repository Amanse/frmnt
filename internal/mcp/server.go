// Package mcp serves frmnt's scoped package API over local stdio.
package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"frmnt/internal/model"
	"frmnt/internal/packages"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type SearchInput struct {
	Query  string     `json:"query" jsonschema:"Package catalog query"`
	Kind   model.Kind `json:"kind,omitempty"`
	Limit  int        `json:"limit,omitempty"`
	Cursor string     `json:"cursor,omitempty"`
}

type SearchOutput struct {
	Scope      packages.Target `json:"scope"`
	Source     string          `json:"source"`
	Packages   []model.ID      `json:"packages"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

type ListInput struct {
	View   string     `json:"view,omitempty"`
	Kind   model.Kind `json:"kind,omitempty"`
	Limit  int        `json:"limit,omitempty"`
	Cursor string     `json:"cursor,omitempty"`
}

type ListOutput struct {
	packages.View
	NextCursor string `json:"next_cursor,omitempty"`
}

type InfoInput struct {
	Package model.ID `json:"package"`
}

type OperationInput struct {
	OperationID string `json:"operation_id"`
}

func Serve(ctx context.Context, in io.Reader, out io.Writer, version string, service packages.Service, write bool) error {
	reader, ok := in.(io.ReadCloser)
	if !ok {
		reader = io.NopCloser(in)
	}
	return newServer(version, service, write).Run(ctx, &sdk.IOTransport{
		Reader:        reader,
		Writer:        borrowedWriter{out},
		MaxLineLength: 256 << 10,
	})
}

type borrowedWriter struct{ io.Writer }

func (borrowedWriter) Close() error { return nil }

func newServer(version string, p packages.Service, write bool) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "frmnt_" + p.Name(), Version: version}, &sdk.ServerOptions{
		Logger: slog.New(slog.DiscardHandler),
	})
	var pager [16]byte
	rand.Read(pager[:])
	prefix := p.ToolPrefix()
	readTool(s, prefix+"search_packages", "Search the package catalog for this scope.", true,
		func(ctx context.Context, in SearchInput) (SearchOutput, error) {
			ids, err := p.Search(ctx, in.Query, in.Kind)
			if err != nil {
				return SearchOutput{}, err
			}
			slices.SortFunc(ids, compareID)
			items, next, err := page(pager, "search:"+string(in.Kind)+":"+strings.TrimSpace(in.Query), ids, in.Limit, in.Cursor)
			return SearchOutput{Scope: p.Target, Source: p.CatalogSource(), Packages: items, NextCursor: next}, err
		})
	readTool(s, prefix+"list_packages", "List declared packages, installed packages, or drift for this scope.", true,
		func(ctx context.Context, in ListInput) (ListOutput, error) {
			view, err := p.List(ctx, in.View, in.Kind)
			if err != nil {
				return ListOutput{}, err
			}
			slices.SortFunc(view.Packages, func(a, b packages.Package) int {
				if n := compareID(a.ID, b.ID); n != 0 {
					return n
				}
				return strings.Compare(a.Reason, b.Reason)
			})
			items, next, err := page(pager, "list:"+in.View+":"+string(in.Kind), view.Packages, in.Limit, in.Cursor)
			view.Packages = items
			return ListOutput{View: view, NextCursor: next}, err
		})
	readTool(s, prefix+"package_info", "Inspect a typed package and its declaration, installed versions, and available catalog metadata.", true,
		func(ctx context.Context, in InfoInput) (packages.DetailView, error) {
			return p.Info(ctx, in.Package)
		})
	readTool(s, prefix+"status", "Inspect the Brewfile and inventory health for this scope.", true,
		func(ctx context.Context, _ struct{}) (packages.Status, error) { return p.Status(ctx) })
	readTool(s, prefix+"operation_status", "Look up a frmnt operation for this Brewfile.", false,
		func(ctx context.Context, in OperationInput) (packages.Operation, error) {
			return p.Operation(ctx, in.OperationID)
		})
	registerChanges(s, p, write)
	return s
}

func readTool[In, Out any](s *sdk.Server, name, description string, openWorld bool, handle func(context.Context, In) (Out, error)) {
	tool := &sdk.Tool{
		Name: name, Description: description,
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &openWorld},
	}
	sdk.AddTool(s, tool, func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
		ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		out, err := handle(ctx, in)
		if err != nil {
			return toolError[Out](err)
		}
		return nil, out, nil
	})
}

func toolError[Out any](err error) (*sdk.CallToolResult, Out, error) {
	var zero Out
	var fault *packages.Fault
	if !errors.As(err, &fault) {
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			fault = &packages.Fault{Code: "interrupted", Message: "The package request was interrupted."}
		default:
			fault = &packages.Fault{Code: "scope_unavailable", Message: "The requested package scope is unavailable."}
		}
	}
	payload, _ := json.Marshal(fault)
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: string(payload)}}}, zero, nil
}

func compareID(a, b model.ID) int {
	if n := strings.Compare(string(a.Kind), string(b.Kind)); n != 0 {
		return n
	}
	return strings.Compare(a.Name, b.Name)
}

func page[T any](key [16]byte, request string, items []T, limit int, cursor string) ([]T, string, error) {
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 100 {
		return nil, "", packages.Fail("invalid_limit", "Use a limit from 1 to 100.")
	}
	wire, err := json.Marshal(items)
	if err != nil {
		return nil, "", err
	}
	digest := sha256.New()
	digest.Write(key[:])
	digest.Write([]byte(request))
	digest.Write([]byte{0})
	digest.Write(wire)
	stamp := base64.RawURLEncoding.EncodeToString(digest.Sum(nil))
	start := 0
	if cursor != "" {
		value, found, ok := strings.Cut(cursor, ".")
		start, err = strconv.Atoi(value)
		if !ok || err != nil || found != stamp || start < 1 || start >= len(items) {
			return nil, "", packages.Fail("stale_cursor", "The cursor does not match this result. Restart the listing.")
		}
	}
	if len(items) == 0 {
		return []T{}, "", nil
	}
	end := min(start+limit, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end) + "." + stamp
	}
	return items[start:end], next, nil
}
