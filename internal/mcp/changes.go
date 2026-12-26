package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	"frmnt/internal/model"
	"frmnt/internal/packages"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type ChangeInput struct {
	Packages []model.ID `json:"packages"`
}

type ApplyInput struct {
	PlanID string `json:"plan_id"`
}

type pending struct {
	change  packages.PreparedChange
	expires time.Time
	nonce   string
	running bool
	result  *packages.ChangeResult
}

type changeTools struct {
	service packages.Service
	mu      sync.Mutex
	plans   map[string]*pending
}

func registerChanges(s *sdk.Server, svc packages.Service, write bool) {
	c := &changeTools{service: svc, plans: map[string]*pending{}}
	for _, entry := range []struct {
		name, kind, description string
	}{
		{"add_packages", "install", "Preview adding packages to this Brewfile and installing needed packages."},
		{"remove_packages", "uninstall", "Preview removing declarations and any eligible uninstalls within this scope."},
	} {
		readTool(s, svc.ToolPrefix()+entry.name, entry.description, true,
			func(ctx context.Context, in ChangeInput) (packages.ChangePlan, error) {
				p, err := svc.PrepareChange(ctx, entry.kind, in.Packages)
				if err != nil || p.Plan.ID == "" {
					return p.Plan, err
				}
				if !write {
					p.Plan.ID = ""
					p.Plan.Status = "preview_only"
					return p.Plan, nil
				}
				return p.Plan, c.save(p)
			})
	}
	if !write {
		return
	}
	destructive, external := true, true
	sdk.AddTool(s, &sdk.Tool{
		Name:        svc.ToolPrefix() + "apply_changes",
		Description: "Ask the user to approve a specific preview and apply that reviewed Brewfile change.",
		Annotations: &sdk.ToolAnnotations{DestructiveHint: &destructive, OpenWorldHint: &external},
	}, c.apply)
}

func (c *changeTools) save(p packages.PreparedChange) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for id, existing := range c.plans {
		if !existing.running && now.After(existing.expires) {
			delete(c.plans, id)
		}
	}
	if len(c.plans) >= 32 {
		return packages.Fail("plan_limit", "Too many previews are pending. Wait for an existing preview to expire.")
	}
	c.plans[p.Plan.ID] = &pending{change: p, expires: now.Add(5 * time.Minute)}
	return nil
}

func (c *changeTools) apply(ctx context.Context, request *sdk.CallToolRequest, in ApplyInput) (*sdk.CallToolResult, packages.ChangeResult, error) {
	fail := toolError[packages.ChangeResult]
	var zero packages.ChangeResult
	c.mu.Lock()
	entry := c.plans[in.PlanID]
	switch {
	case entry != nil && entry.result != nil:
		out := *entry.result
		c.mu.Unlock()
		return nil, out, nil
	case entry != nil && entry.running:
		c.mu.Unlock()
		return nil, packages.ChangeResult{OperationID: in.PlanID, Status: "running"}, nil
	case entry == nil || time.Now().After(entry.expires):
		c.mu.Unlock()
		// A previously approved operation can be found after a restart, but
		// an expired or missing preview can never initiate a write.
		op, err := c.service.Operation(ctx, in.PlanID)
		if err == nil {
			status := op.Status
			if status == "failed" {
				status = "partial_failure"
			}
			return nil, packages.ChangeResult{OperationID: op.ID, Status: status, ManifestChanged: op.ManifestChanged, Installed: op.Installed, Removed: op.Removed, Retained: op.Retained, Unverified: op.Unverified}, nil
		}
		return fail(packages.Fail("plan_expired", "Preview the package change again, or check operation_status if it already started."))
	}
	approval, hasResponse := request.Params.InputResponses["approve"].(*sdk.ElicitResult)
	if !hasResponse || approval == nil {
		if params := request.Session.InitializeParams(); params != nil && (params.Capabilities == nil || params.Capabilities.Elicitation == nil ||
			params.Capabilities.Elicitation.Form == nil && params.Capabilities.Elicitation.URL != nil) {
			c.mu.Unlock()
			return fail(packages.Fail("approval_required", "This MCP client does not support form approval. Review the preview and use frmnt install or uninstall in your terminal."))
		}
		if entry.nonce == "" {
			var nonce [16]byte
			rand.Read(nonce[:])
			entry.nonce = hex.EncodeToString(nonce[:])
		}
		token := entry.nonce
		body, _ := json.MarshalIndent(entry.change.Plan, "", "  ")
		c.mu.Unlock()
		if len(body) > 32<<10 {
			return fail(packages.Fail("approval_required", "This preview is too large for an approval form. Use the frmnt CLI."))
		}
		return &sdk.CallToolResult{
			InputRequests: sdk.InputRequestMap{"approve": &sdk.ElicitParams{
				Mode:    "form",
				Message: "Approve the following frmnt package change?\n" + string(body),
				RequestedSchema: &jsonschema.Schema{
					Type: "object", Required: []string{"approve"},
					Properties: map[string]*jsonschema.Schema{"approve": {Type: "boolean", Description: "Approve this exact package change"}},
				},
			}},
			RequestState: token,
		}, zero, nil
	}
	if entry.nonce == "" || request.Params.RequestState != entry.nonce {
		c.mu.Unlock()
		return fail(packages.Fail("approval_required", "A fresh client approval is required for this preview."))
	}
	entry.nonce = ""
	yes, _ := approval.Content["approve"].(bool)
	if approval.Action != "accept" || !yes {
		c.mu.Unlock()
		return fail(packages.Fail("approval_declined", "The package change was declined."))
	}
	entry.running = true
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	out, err := c.service.ApplyChange(ctx, entry.change)
	c.mu.Lock()
	entry.running = false
	entry.change = packages.PreparedChange{}
	if err == nil {
		entry.result = &out
		entry.expires = time.Now().Add(5 * time.Minute)
	} else {
		delete(c.plans, in.PlanID)
	}
	c.mu.Unlock()
	if err != nil {
		return fail(err)
	}
	return nil, out, nil
}
