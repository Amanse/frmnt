package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/reconcile"
	"frmnt/internal/state"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPProcess(t *testing.T) {
	if os.Getenv("FRMNT_MCP_TEST_CHILD") != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	if i < 0 {
		os.Exit(2)
	}
	runner := &browseRunner{reply: func(cmd model.Command) (model.Result, error) {
		if slices.Equal(cmd.Args, []string{"search", "grep", "--formula"}) {
			return model.Result{Stdout: []byte("ripgrep\ngrep\n")}, nil
		}
		if slices.Equal(cmd.Args, []string{"search", "grep", "--cask"}) {
			return model.Result{}, errors.New("native-catalog-credentials")
		}
		return model.Result{}, fmt.Errorf("unexpected native invocation: %s", cmd.Args)
	}}
	os.Exit((App{In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Runner: runner}).Run(context.Background(), os.Args[i+1:]))
}

func mcpFixture(t *testing.T) (string, string, config.Config) {
	t.Helper()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "project")
	err := os.Mkdir(root, 0700)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(tmp, "config.yml")
	body := fmt.Sprintf("backend: brew\nproject_store: ephemeral\npaths:\n  data: %q\n  state: %q\n  brewfile: %q\n", filepath.Join(tmp, "data"), filepath.Join(tmp, "state"), filepath.Join(tmp, "Brewfile"))
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for file, contents := range map[string]string{cfg.Paths.Brewfile: "brew \"global-tool\"\n", filepath.Join(root, "Brewfile"): "brew \"ripgrep\"\n", filepath.Join(root, "other"): "brew \"wrong\"\n"} {
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return path, root, cfg
}

func TestMCPStdioScopes(t *testing.T) {
	path, root, cfg := mcpFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	engine := reconcile.Engine{Config: cfg}
	if err := engine.RegisterProject(ctx, root); err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Truncate(time.Second)
	systemOp, projectOp := strings.Repeat("1", 32), strings.Repeat("2", 32)
	err := engine.WithState(ctx, func(db *state.Store, scope state.Scope) error {
		for id, manifest := range map[string]string{systemOp: cfg.Paths.Brewfile, projectOp: filepath.Join(root, "Brewfile")} {
			if err := db.Record(ctx, scope, state.Operation{ID: id, ManifestPath: manifest, Status: "complete", Kind: "install", Started: started, Message: "private native diagnostics"}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"system", "project"} {
		t.Run(profile, func(t *testing.T) {
			scope := []string{"--system"}
			expected := "global-tool"
			if profile == "project" {
				scope, expected = []string{"--project-root", root}, "ripgrep"
			}
			args := append([]string{"-test.run=^TestMCPProcess$", "--", "mcp", "--config", path}, scope...)
			cmd := exec.Command(os.Args[0], args...)
			cmd.Env = append(os.Environ(), "FRMNT_MCP_TEST_CHILD=1")
			client := sdk.NewClient(&sdk.Implementation{Name: "frmnt-test", Version: "1"}, nil)
			cs, err := client.Connect(ctx, &sdk.CommandTransport{Command: cmd}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()
			tools, err := cs.ListTools(ctx, nil)
			if err != nil || len(tools.Tools) != 7 {
				t.Fatalf("tools: %+v %v", tools, err)
			}
			prefix := "frmnt_" + profile + "_"
			for _, tool := range tools.Tools {
				if !strings.HasPrefix(tool.Name, prefix) || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
					t.Fatalf("unexpected tool: %+v", tool)
				}
			}
			call := func(name string, args map[string]any) string {
				t.Helper()
				r, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: prefix + name, Arguments: args})
				if err != nil {
					t.Fatal(err)
				}
				if r.IsError {
					return r.Content[0].(*sdk.TextContent).Text
				}
				b, err := json.Marshal(r.StructuredContent)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			got := call("list_packages", map[string]any{"view": "declared"})
			if !strings.Contains(got, expected) || strings.Contains(got, "wrong") {
				t.Fatalf("list results: %s", got)
			}
			page := call("search_packages", map[string]any{"query": "grep", "kind": "formula", "limit": 1})
			var first struct {
				Next string `json:"next_cursor"`
			}
			if err := json.Unmarshal([]byte(page), &first); err != nil || first.Next == "" {
				t.Fatalf("first page: %s %v", page, err)
			}
			got = call("search_packages", map[string]any{"query": "grep", "kind": "formula", "limit": 1, "cursor": first.Next})
			if !strings.Contains(got, "ripgrep") || strings.Contains(got, "next_cursor") {
				t.Fatalf("second page: %s", got)
			}
			if profile == "project" {
				got = call("list_packages", map[string]any{"view": "installed"})
				if !strings.Contains(got, "inventory_unavailable") {
					t.Fatalf("ephemeral inventory should be unavailable: %s", got)
				}
				got = call("operation_status", map[string]any{"operation_id": systemOp})
				if !strings.Contains(got, "operation_not_found") {
					t.Fatalf("system operation leaked: %s", got)
				}
			} else {
				got = call("operation_status", map[string]any{"operation_id": systemOp})
				if !strings.Contains(got, "complete") || strings.Contains(got, "private") {
					t.Fatalf("system operation: %s", got)
				}
				got = call("operation_status", map[string]any{"operation_id": projectOp})
				if !strings.Contains(got, "operation_not_found") {
					t.Fatalf("project operation leaked: %s", got)
				}
				got = call("search_packages", map[string]any{"query": "grep", "kind": "cask"})
				if !strings.Contains(got, "catalog_unavailable") || strings.Contains(got, "credentials") {
					t.Fatalf("catalog error: %s", got)
				}
			}
		})
	}
	if _, err := os.Stat(cfg.Paths.Store); !os.IsNotExist(err) {
		t.Fatalf("read-only tools provisioned the store: %v", err)
	}
}

func TestMCPProjectRetargetRefused(t *testing.T) {
	path, root, cfg := mcpFixture(t)
	ctx := context.Background()
	e := reconcile.Engine{Config: cfg}
	if err := e.RegisterProject(ctx, root); err != nil {
		t.Fatal(err)
	}
	a := App{Runner: &browseRunner{}}
	s, closeScope, err := a.mcpService(ctx, cfg, path, root)
	if err != nil {
		t.Fatal(err)
	}
	defer closeScope()
	file := filepath.Join(root, "Brewfile")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cfg.Paths.Brewfile, file); err != nil {
		t.Fatal(err)
	}
	if _, err = s.List(ctx, "declared", ""); err == nil {
		t.Fatal("read a retargeted project Brewfile")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(cfg.Paths.Brewfile, file); err != nil {
		t.Fatal(err)
	}
	if _, err = s.List(ctx, "declared", ""); err == nil {
		t.Fatal("read a hard link to the system Brewfile")
	}
}

func TestMCPRefusesUnreviewedNativeEnvironment(t *testing.T) {
	root := t.TempDir()
	prefix := filepath.Join(root, "brew")
	dir := filepath.Join(prefix, "etc", "homebrew")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOMEBREW_XDG_CONFIG_HOME", "")
	t.Setenv("MALT_API_DOMAIN", "https://other.example/api")
	if err := checkMaltInstallSource(); err == nil {
		t.Fatal("allowed a different Malt catalog for install")
	}
	t.Setenv("MALT_API_DOMAIN", "")
	t.Setenv("MALT_OFFLINE", "1")
	if err := checkMaltInstallSource(); err == nil {
		t.Fatal("allowed cached metadata to replace the reviewed Malt catalog")
	}
	var cfg config.Config
	cfg.Backend = model.Homebrew
	cfg.Brew.Executable = filepath.Join(prefix, "bin", "brew")
	for _, value := range []string{"", "0", "false"} {
		if err := os.WriteFile(filepath.Join(dir, "brew.env"), []byte("HOMEBREW_NO_AUTOREMOVE="+value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := checkMCPNativeWrite(cfg, "uninstall"); err == nil {
			t.Fatalf("allowed Homebrew to disable the approved uninstall's cleanup boundaries with %q", value)
		}
	}
}

func TestMCPMaltInstallCannotReuseNativeCache(t *testing.T) {
	for _, key := range []string{"MALT_API_DOMAIN", "MALT_BOTTLE_DOMAIN", "HOMEBREW_API_DOMAIN", "HOMEBREW_BOTTLE_DOMAIN", "HOMEBREW_ARTIFACT_DOMAIN", "MALT_OFFLINE"} {
		t.Setenv(key, "")
	}
	userCache := t.TempDir()
	var privateCache string
	r := mcpRunner{&browseRunner{reply: func(cmd model.Command) (model.Result, error) {
		privateCache = cmd.Env["MALT_CACHE"]
		if privateCache == "" || privateCache == userCache {
			t.Fatalf("Malt reused its preexisting cache: %q", privateCache)
		}
		fi, err := os.Stat(privateCache)
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0700 {
			t.Fatalf("private cache: %v %v", fi, err)
		}
		if cmd.Env["MALT_PREFIX"] != "/fixture/malt" {
			t.Fatalf("Malt prefix changed: %v", cmd.Env)
		}
		return model.Result{}, nil
	}}}
	_, err := r.Run(t.Context(), model.Command{
		Executable: "/fixture/bin/malt", Args: []string{"install", "--formula", "jq"},
		Env: map[string]string{"MALT_CACHE": userCache, "MALT_PREFIX": "/fixture/malt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(privateCache); !os.IsNotExist(err) {
		t.Fatalf("private cache remained after invocation: %v", err)
	}
	if _, err := os.Stat(userCache); err != nil {
		t.Fatalf("user cache was touched: %v", err)
	}
}
