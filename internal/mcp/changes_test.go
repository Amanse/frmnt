package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"frmnt/internal/backend/mutate"
	"frmnt/internal/config"
	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/packages"
	"frmnt/internal/reconcile"
	"frmnt/internal/state"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func formula(name string) model.ID { return model.ID{Kind: model.Formula, Name: name} }

type storeFixture struct {
	packages  []model.Package
	removed   []model.ID
	installed []model.ID
	fail      model.ID
	onRemove  func(model.ID)
}

func (s *storeFixture) observe(context.Context) ([]model.Package, error) {
	return slices.Clone(s.packages), nil
}

func (s *storeFixture) Install(_ context.Context, id model.ID, _ mutate.Options) error {
	if id == s.fail {
		return errors.New("test installation failure")
	}
	pinned := false
	s.installed = append(s.installed, id)
	s.packages = append(s.packages, model.Package{ID: id, Pinned: &pinned, DependenciesComplete: true, Versions: []string{"1"}})
	return nil
}

func (s *storeFixture) Remove(_ context.Context, id model.ID) error {
	if id == s.fail {
		return errors.New("test removal failure")
	}
	s.removed = append(s.removed, id)
	s.packages = slices.DeleteFunc(s.packages, func(p model.Package) bool { return p.ID == id })
	if s.onRemove != nil {
		s.onRemove(id)
	}
	return nil
}

type catalogFixture struct{}

func (catalogFixture) Run(_ context.Context, cmd model.Command) (model.Result, error) {
	if len(cmd.Args) != 4 || cmd.Args[0] != "info" || cmd.Args[2] != "--formula" {
		return model.Result{}, errors.New("unexpected catalog command")
	}
	name := cmd.Args[3]
	body, _ := json.Marshal(map[string]any{"formulae": []map[string]any{{
		"name": name, "full_name": name, "tap": "homebrew/core", "versions": map[string]string{"stable": "1"},
	}}})
	return model.Result{Stdout: body}, nil
}

func changeFixture(t *testing.T, contents string, native model.Backend, installed ...model.ID) (packages.Service, *storeFixture) {
	t.Helper()
	temp := t.TempDir()
	prefix := filepath.Join(temp, "prefix")
	path := filepath.Join(temp, "Brewfile")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Backend: native}
	cfg.Paths.State = filepath.Join(temp, "state")
	cfg.Paths.Brewfile = path
	cfg.Brew.Prefix = filepath.Join(temp, "brew")
	cfg.Malt.Prefix = filepath.Join(temp, "malt")
	if native == model.Malt {
		cfg.Malt.Prefix = prefix
	} else {
		cfg.Brew.Prefix = prefix
	}
	cfg.Manage.Formulae = true
	pinned := false
	store := &storeFixture{}
	for _, id := range installed {
		store.packages = append(store.packages, model.Package{ID: id, Pinned: &pinned, DependenciesComplete: true, Versions: []string{"1"}})
	}
	e := reconcile.Engine{
		Config: cfg, Mutator: store,
		Inventory: func(ctx context.Context) (model.Snapshot, error) {
			pkgs, err := store.observe(ctx)
			return model.Snapshot{Backend: native, Prefix: prefix, Packages: pkgs, Verified: err == nil}, err
		},
		Dependencies: func(context.Context, model.ID) ([]model.ID, bool, error) { return nil, true, nil },
	}
	return packages.Service{
		Target:  packages.Target{Manifest: path, Backend: native, Prefix: prefix},
		Catalog: packages.Catalog{Runner: catalogFixture{}}, CatalogConfig: cfg,
		Engine: e, Validate: func(context.Context) error { return nil },
		CheckTarget:  func(context.Context) error { return nil },
		ReadManifest: func() (manifest.Document, error) { return manifest.Load(path) },
		StoreStatus:  func() string { return "available" },
	}, store
}

func connect(t *testing.T, service packages.Service, write bool, clientOptions *sdk.ClientOptions) *sdk.ClientSession {
	t.Helper()
	ctx := t.Context()
	st, ct := sdk.NewInMemoryTransports()
	server := newServer("fixture", service, write)
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	client := sdk.NewClient(&sdk.Implementation{Name: "test-host", Version: "1"}, clientOptions)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func callChange(t *testing.T, cs *sdk.ClientSession, name string, args any) *sdk.CallToolResult {
	t.Helper()
	r, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func unpack[Out any](t *testing.T, r *sdk.CallToolResult) Out {
	t.Helper()
	if r.IsError {
		t.Fatalf("tool error: %s", r.Content[0].(*sdk.TextContent).Text)
	}
	wire, err := json.Marshal(r.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out Out
	if err := json.Unmarshal(wire, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestApprovedMultiRemoveAndReplay(t *testing.T) {
	for _, backend := range []model.Backend{model.Homebrew, model.Malt} {
		t.Run(string(backend), func(t *testing.T) {
			s, store := changeFixture(t, "brew 'stow'\nbrew 'zstd'\nbrew 'deno'\nbrew 'dependant'\n",
				backend, formula("stow"), formula("zstd"), formula("deno"), formula("dependant"))
			store.packages[3].Dependencies = []model.ID{formula("zstd")}
			approvals := 0
			clientOptions := &sdk.ClientOptions{
				ElicitationHandler: func(_ context.Context, r *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
					approvals++
					for _, value := range []string{"stow", "deno", "zstd", s.Manifest, s.Prefix} {
						if !strings.Contains(r.Params.Message, value) {
							t.Errorf("approval missing %s: %s", value, r.Params.Message)
						}
					}
					return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
				},
			}
			cs := connect(t, s, true, clientOptions)
			preview := unpack[packages.ChangePlan](t, callChange(t, cs, "frmnt_system_remove_packages", ChangeInput{
				Packages: []model.ID{formula("stow"), formula("zstd"), formula("deno")},
			}))
			if preview.ID == "" || len(preview.Remove) != 2 || len(preview.Retain) != 1 || preview.Retain[0].ID != formula("zstd") || !strings.Contains(preview.DeclarationDiff, "zstd") {
				t.Fatalf("preview: %+v", preview)
			}
			if _, err := os.Stat(s.Engine.StatePath()); !os.IsNotExist(err) || len(store.removed) != 0 {
				t.Fatalf("preview altered state: %v %v", err, store.removed)
			}
			result := unpack[packages.ChangeResult](t, callChange(t, cs, "frmnt_system_apply_changes", ApplyInput{PlanID: preview.ID}))
			if result.Status != "complete" || len(result.Removed) != 2 || len(result.Retained) != 1 || !result.ManifestChanged {
				t.Fatalf("apply: %+v", result)
			}
			reconnected := connect(t, s, true, nil)
			replay := unpack[packages.ChangeResult](t, callChange(t, reconnected, "frmnt_system_apply_changes", ApplyInput{PlanID: preview.ID}))
			if approvals != 1 || replay.OperationID != result.OperationID || !slices.Equal(replay.Removed, result.Removed) || len(store.removed) != 2 {
				t.Fatalf("replay: %+v approvals=%d removed=%v", replay, approvals, store.removed)
			}
			b, err := os.ReadFile(s.Manifest)
			if err != nil || string(b) != "brew 'dependant'\n" {
				t.Fatalf("unexpected committed Brewfile: %q %v", b, err)
			}
		})
	}
}

func TestApprovalDenialAndStaleBrewfile(t *testing.T) {
	for _, mode := range []string{"no_client_approval", "declined", "modified"} {
		t.Run(mode, func(t *testing.T) {
			s, store := changeFixture(t, "brew 'stow'\n", model.Homebrew, formula("stow"))
			var options *sdk.ClientOptions
			if mode != "no_client_approval" {
				options = &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
					if mode == "declined" {
						return &sdk.ElicitResult{Action: "decline"}, nil
					}
					if err := os.WriteFile(s.Manifest, []byte("brew 'stow'\n# concurrent change\n"), 0600); err != nil {
						return nil, err
					}
					return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
				}}
			}
			cs := connect(t, s, true, options)
			preview := unpack[packages.ChangePlan](t, callChange(t, cs, "frmnt_system_remove_packages", ChangeInput{Packages: []model.ID{formula("stow")}}))
			var apply any = ApplyInput{PlanID: preview.ID}
			if mode == "no_client_approval" {
				apply = map[string]any{"plan_id": preview.ID, "confirm": true}
			}
			result, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "frmnt_system_apply_changes", Arguments: apply})
			if result != nil && !result.IsError && !result.NeedsInput() {
				t.Fatalf("approval was bypassed: %+v %v", result, err)
			}
			if mode == "declined" || mode == "modified" {
				code := "approval_declined"
				if mode == "modified" {
					code = "plan_changed"
				}
				if err != nil || result == nil || !result.IsError || !strings.Contains(result.Content[0].(*sdk.TextContent).Text, code) {
					t.Fatalf("expected %s from the review flow: %+v %v", code, result, err)
				}
			}
			if len(store.removed) != 0 {
				t.Fatalf("approval failure changed native store: %v", store.removed)
			}
			if _, err := os.Stat(s.Engine.StatePath()); !os.IsNotExist(err) {
				t.Fatalf("approval failure created operation state: %v", err)
			}
		})
	}
}

func TestProjectRemovalPreservesOtherProjectRoots(t *testing.T) {
	s, store := changeFixture(t, "brew 'stow'\nbrew 'zstd'\n", model.Homebrew, formula("stow"), formula("zstd"))
	s.Project = true
	s.Engine.IsolatedProjectStore = true
	s.Engine.Config.StoreSourceBrewExecutable = "/fixture/bin/brew"
	s.StoreStatus = func() string { return "ready" }
	registry := s.Engine
	registry.Config.Backend = model.Malt
	registry.Config.Paths.Brewfile = filepath.Join(filepath.Dir(s.Manifest), "SystemBrewfile")
	systemBrewfile := "brew 'never-edit-me'\n"
	if err := os.WriteFile(registry.Config.Paths.Brewfile, []byte(systemBrewfile), 0600); err != nil {
		t.Fatal(err)
	}
	scope := registry.Scope()
	s.ProjectRegistry = &scope
	other := filepath.Join(filepath.Dir(s.Manifest), "OtherProjectBrewfile")
	if err := os.WriteFile(other, []byte("brew 'zstd'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{s.Manifest, other} {
		if err := registry.RegisterProject(t.Context(), path); err != nil {
			t.Fatal(err)
		}
	}
	cs := connect(t, s, true, &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
	}})
	preview := unpack[packages.ChangePlan](t, callChange(t, cs, "frmnt_project_remove_packages", ChangeInput{Packages: []model.ID{formula("stow"), formula("zstd")}}))
	if len(preview.Remove) != 1 || len(preview.Retain) != 1 {
		t.Fatalf("project plan: %+v", preview)
	}
	result := unpack[packages.ChangeResult](t, callChange(t, cs, "frmnt_project_apply_changes", ApplyInput{PlanID: preview.ID}))
	if !slices.Equal(store.removed, []model.ID{formula("stow")}) || !result.ManifestChanged || result.Status != "complete" {
		t.Fatalf("project result: %+v removed %v", result, store.removed)
	}
	b, err := os.ReadFile(registry.Config.Paths.Brewfile)
	if err != nil || string(b) != systemBrewfile {
		t.Fatalf("global Brewfile changed: %q %v", b, err)
	}
	if _, err := state.OperationReadOnly(t.Context(), s.Engine.StatePath(), s.Engine.Scope(), result.OperationID); err != nil {
		t.Fatal(err)
	}
	s.Manifest = other
	s.ReadManifest = func() (manifest.Document, error) { return manifest.Load(other) }
	last, err := s.PrepareChange(t.Context(), "uninstall", []model.ID{formula("zstd")})
	if err != nil || len(last.Plan.Remove) != 1 || len(last.Plan.Retain) != 0 {
		t.Fatalf("stale project roots blocked final removal: %+v %v", last.Plan, err)
	}
}

func TestAddInstallsOnlySelectedRoots(t *testing.T) {
	s, store := changeFixture(t, "brew 'missing-before'\n", model.Homebrew)
	cs := connect(t, s, true, &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
	}})
	p := unpack[packages.ChangePlan](t, callChange(t, cs, "frmnt_system_add_packages", ChangeInput{
		Packages: []model.ID{formula("jq"), formula("jq")},
	}))
	if p.ID == "" || len(p.Install) != 1 || p.Install[0].ID != formula("jq") || len(p.RecipeVersions) != 1 {
		t.Fatalf("add preview: %+v", p)
	}
	result := unpack[packages.ChangeResult](t, callChange(t, cs, "frmnt_system_apply_changes", ApplyInput{PlanID: p.ID}))
	if result.Status != "complete" || !slices.Equal(store.installed, []model.ID{formula("jq")}) {
		t.Fatalf("unexpected add: %+v %v", result, store.installed)
	}
}

func TestSystemApplyPreservesManagedSymlink(t *testing.T) {
	for _, switchOnApproval := range []bool{false, true} {
		name := "preserve"
		if switchOnApproval {
			name = "refuse_retarget"
		}
		t.Run(name, func(t *testing.T) {
			s, store := changeFixture(t, "brew 'stow'\n", model.Homebrew, formula("stow"))
			physical := s.Manifest
			other := filepath.Join(filepath.Dir(physical), "OtherBrewfile")
			if err := os.WriteFile(other, []byte("brew 'stow'\n"), 0600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(filepath.Dir(physical), "BrewfileLink")
			if err := os.Symlink(physical, link); err != nil {
				t.Fatal(err)
			}
			s.Manifest, s.Engine.Config.Paths.Brewfile = link, link
			cs := connect(t, s, true, &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
				if switchOnApproval {
					if err := os.Remove(link); err != nil {
						return nil, err
					}
					if err := os.Symlink(other, link); err != nil {
						return nil, err
					}
				}
				return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
			}})
			preview := unpack[packages.ChangePlan](t, callChange(t, cs, "frmnt_system_remove_packages", ChangeInput{Packages: []model.ID{formula("stow")}}))
			r := callChange(t, cs, "frmnt_system_apply_changes", ApplyInput{PlanID: preview.ID})
			linked, err := os.Readlink(link)
			if err != nil {
				t.Fatal(err)
			}
			if switchOnApproval {
				if !r.IsError || len(store.removed) != 0 || linked != other {
					t.Fatalf("retargeted apply: %+v %s", r, linked)
				}
				return
			}
			result := unpack[packages.ChangeResult](t, r)
			if result.Status != "complete" || len(store.removed) != 1 || linked != physical {
				t.Fatalf("symlinked apply: %+v %s", result, linked)
			}
		})
	}
}

func TestPartialFailureRecordsVerifiedActions(t *testing.T) {
	s, store := changeFixture(t, "brew 'a'\nbrew 'b'\nbrew 'c'\n", model.Homebrew, formula("a"), formula("b"), formula("c"))
	store.fail = formula("b")
	cs := connect(t, s, true, &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
	}})
	p := unpack[packages.ChangePlan](t, callChange(t, cs, "frmnt_system_remove_packages", ChangeInput{Packages: []model.ID{formula("a"), formula("b"), formula("c")}}))
	r := unpack[packages.ChangeResult](t, callChange(t, cs, "frmnt_system_apply_changes", ApplyInput{PlanID: p.ID}))
	if r.Status != "partial_failure" || !r.ManifestChanged || !slices.Equal(r.Removed, []model.ID{formula("a")}) || len(r.Unverified) != 2 {
		t.Fatalf("partial result: %+v", r)
	}
	op := unpack[packages.Operation](t, callChange(t, cs, "frmnt_system_operation_status", OperationInput{OperationID: r.OperationID}))
	if op.Status != "failed" || !op.ManifestChanged || !slices.Equal(op.Removed, r.Removed) || !slices.Equal(op.Unverified, r.Unverified) {
		t.Fatalf("journal result: %+v", op)
	}
}

func TestRemovalStopsWhenApprovedVersionChangesMidBatch(t *testing.T) {
	s, store := changeFixture(t, "brew 'deno'\nbrew 'zstd'\n", model.Homebrew, formula("deno"), formula("zstd"))
	store.onRemove = func(id model.ID) {
		if id != formula("deno") {
			t.Error("replaced zstd version was removed")
			return
		}
		store.packages[0].Versions = []string{"2"}
	}
	cs := connect(t, s, true, &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
	}})
	p := unpack[packages.ChangePlan](t, callChange(t, cs, "frmnt_system_remove_packages", ChangeInput{Packages: []model.ID{formula("deno"), formula("zstd")}}))
	r := unpack[packages.ChangeResult](t, callChange(t, cs, "frmnt_system_apply_changes", ApplyInput{PlanID: p.ID}))
	if r.Status != "partial_failure" || !slices.Equal(r.Removed, []model.ID{formula("deno")}) || !slices.Equal(r.Unverified, []model.ID{formula("zstd")}) {
		t.Fatalf("result after native replacement: %+v", r)
	}
}

func TestHomebrewTapRemovalRequiringTrustChangesIsBlocked(t *testing.T) {
	id := formula("owner/tap/custom")
	s, store := changeFixture(t, "brew 'owner/tap/custom'\n", model.Homebrew, id)
	p, err := s.PrepareChange(t.Context(), "uninstall", []model.ID{id})
	if err != nil || p.Plan.ID != "" || len(p.Plan.Blocked) != 1 || len(store.removed) != 0 {
		t.Fatalf("tap trust removal was not blocked: %+v %v", p.Plan, err)
	}
}
