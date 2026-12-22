// Package config resolves frmnt configuration without creating any files.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"frmnt/internal/model"
	"gopkg.in/yaml.v3"
)

type BackendConfig struct {
	Prefix     string `yaml:"prefix"`
	Executable string `yaml:"executable"`
}

type Kinds struct {
	Formulae bool `yaml:"MANAGE_FORMULAE"`
	Casks    bool `yaml:"MANAGE_CASKS"`
	Taps     bool `yaml:"MANAGE_TAPS"`
	AppStore bool `yaml:"MANAGE_APP_STORE"`
	VSCode   bool `yaml:"MANAGE_VSCODE"`
	Go       bool `yaml:"MANAGE_GO"`
	Cargo    bool `yaml:"MANAGE_CARGO"`
	NPM      bool `yaml:"MANAGE_NPM"`
	UV       bool `yaml:"MANAGE_UV"`
	Krew     bool `yaml:"MANAGE_KREW"`
}

type Paths struct {
	Data           string `yaml:"data"`
	Brewfile       string `yaml:"brewfile"`
	Store          string `yaml:"store"`
	Releases       string `yaml:"releases"`
	GithubManifest string `yaml:"github_manifest,omitempty"`
	State          string `yaml:"state"`
	Config         string `yaml:"config"`
}

type Cache struct {
	WarnGiB   int `yaml:"warn_gib"`
	PromptGiB int `yaml:"prompt_gib"`
}

type Config struct {
	Backend      model.Backend `yaml:"backend"`
	Brew         BackendConfig `yaml:"brew"`
	Malt         BackendConfig `yaml:"malt"`
	Paths        Paths         `yaml:"paths"`
	Manage       Kinds         `yaml:",inline"`
	Cache        Cache         `yaml:"cache"`
	ProjectStore string        `yaml:"project_store"`
	GitHubAuth   string        `yaml:"github_auth,omitempty"`
	// StoreSourceBrewExecutable is the configured source Homebrew executable
	// used for read-only metadata queries when Brew.Executable points at the
	// derived frmnt store. It is derived in memory and never read from YAML.
	StoreSourceBrewExecutable string `yaml:"-"`
	// DerivedProjectStore marks an in-memory config derived from a validated
	// legacy project_store setting. It is never read from or written to YAML.
	DerivedProjectStore bool `yaml:"-"`
}

// Defaults uses absolute XDG paths when supplied, and an existing absolute
// MALT_PREFIX when supplied. It performs no writes.
func Defaults() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return Config{}, fmt.Errorf("absolute home directory required")
	}
	xdg := func(key, fallback string) (string, error) {
		p := os.Getenv(key)
		if p == "" {
			return filepath.Join(home, fallback), nil
		}
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("%s must be absolute", key)
		}
		return filepath.Clean(p), nil
	}
	data, err := xdg("XDG_DATA_HOME", ".local/share")
	if err != nil {
		return Config{}, err
	}
	state, err := xdg("XDG_STATE_HOME", ".local/state")
	if err != nil {
		return Config{}, err
	}
	conf, err := xdg("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return Config{}, err
	}
	prefix := os.Getenv("MALT_PREFIX")
	if prefix == "" {
		prefix = "/opt/malt"
	} else if filepath.IsAbs(prefix) {
		prefix = filepath.Clean(prefix)
	}
	data = filepath.Join(data, "frmnt")
	c := Config{Backend: model.Malt,
		Brew:   BackendConfig{Prefix: "/opt/homebrew", Executable: "/opt/homebrew/bin/brew"},
		Malt:   BackendConfig{Prefix: prefix, Executable: "/opt/homebrew/bin/malt"},
		Paths:  Paths{Data: data, Brewfile: filepath.Join(data, "Brewfile"), Store: filepath.Join(data, "store"), Releases: filepath.Join(data, "releases"), State: filepath.Join(state, "frmnt"), Config: filepath.Join(conf, "frmnt", "config.yml")},
		Manage: Kinds{Formulae: true, Casks: true, Taps: true}, Cache: Cache{WarnGiB: 5, PromptGiB: 10},
		ProjectStore: "frmnt"}
	return c, nil
}

// Load reads path, or the default config path when path is empty. A missing
// default file is allowed; an explicitly requested missing file is an error.
func Load(path string) (Config, error) {
	c, err := Defaults()
	if err != nil {
		return Config{}, err
	}
	explicit := path != ""
	if !explicit {
		path = c.Paths.Config
	} else if !filepath.IsAbs(path) {
		return Config{}, fmt.Errorf("config path must be absolute")
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !explicit {
		return c, c.Validate()
	}
	if err != nil {
		return Config{}, fmt.Errorf("open config: %w", err)
	}
	return parseConfig(path, data)
}

func parseConfig(path string, data []byte) (Config, error) {
	c, err := Defaults()
	if err != nil {
		return Config{}, err
	}
	c.Paths.Config = path
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); errors.Is(err, io.EOF) {
		return c, c.Validate()
	} else if err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	if len(doc.Content) != 1 {
		return Config{}, fmt.Errorf("config must be a mapping")
	}
	root := doc.Content[0]
	if err := validateMapping(root, "", configSchema); err != nil {
		return Config{}, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("config must contain exactly one YAML document")
	}
	if err := root.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	if !hasMappingKey(root, "paths", "brewfile") {
		c.Paths.Brewfile = filepath.Join(c.Paths.Data, "Brewfile")
	}
	if !hasMappingKey(root, "paths", "store") {
		c.Paths.Store = filepath.Join(c.Paths.Data, "store")
	}
	if !hasMappingKey(root, "paths", "releases") {
		c.Paths.Releases = filepath.Join(c.Paths.Data, "releases")
	}
	if c.Paths.Config != path {
		return Config{}, fmt.Errorf("paths.config must match loaded config path")
	}
	if err := c.Validate(); err != nil {
		return c, err
	}
	if hasMappingKey(root, "paths", "releases") || hasMappingKey(root, "paths", "github_manifest") {
		return c, c.ValidateReleasePaths()
	}
	return c, nil
}

// Validate checks paths and supported feature flags without consulting the filesystem.
func (c Config) Validate() error {
	if c.Backend != model.Malt && c.Backend != model.Homebrew {
		return fmt.Errorf("unsupported backend %q", c.Backend)
	}
	paths := map[string]string{"brew.prefix": c.Brew.Prefix, "brew.executable": c.Brew.Executable, "malt.prefix": c.Malt.Prefix, "malt.executable": c.Malt.Executable, "paths.data": c.Paths.Data, "paths.brewfile": c.Paths.Brewfile, "paths.store": c.Paths.Store, "paths.releases": c.Paths.Releases, "paths.state": c.Paths.State, "paths.config": c.Paths.Config}
	if c.Paths.GithubManifest != "" {
		paths["paths.github_manifest"] = c.Paths.GithubManifest
	}
	for key, p := range paths {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsRune(p, '\x00') {
			return fmt.Errorf("%s must be a clean absolute path", key)
		}
	}
	if c.Brew.Prefix == string(filepath.Separator) || c.Malt.Prefix == string(filepath.Separator) {
		return fmt.Errorf("backend prefixes cannot be root")
	}
	if c.Brew.Executable != filepath.Join(c.Brew.Prefix, "bin", "brew") {
		return fmt.Errorf("brew.executable must be brew.prefix/bin/brew")
	}
	if c.Brew.Executable == c.Malt.Executable || c.Brew.Prefix == c.Malt.Prefix {
		return fmt.Errorf("backend paths must be distinct")
	}
	p := []string{c.Paths.Data, c.Paths.Brewfile, c.Paths.Store, c.Paths.State, c.Paths.Config}
	for i := range p {
		for j := 0; j < i; j++ {
			if p[i] == p[j] {
				return fmt.Errorf("data, Brewfile, store, state and config paths must be distinct")
			}
		}
	}

	if c.Cache.WarnGiB < 0 || c.Cache.PromptGiB < 0 || c.Cache.PromptGiB < c.Cache.WarnGiB {
		return fmt.Errorf("cache thresholds must be nonnegative and prompt_gib must be at least warn_gib")
	}
	if c.GitHubAuth != "" && c.GitHubAuth != "anonymous" && c.GitHubAuth != "gh" && c.GitHubAuth != "env" {
		return fmt.Errorf("github_auth must be anonymous, gh or env")
	}
	switch c.ProjectStore {
	case "", "frmnt", "ephemeral":
	case "brew", "malt":
		if !c.DerivedProjectStore && model.Backend(c.ProjectStore) == c.Backend {
			return fmt.Errorf("project_store %q must differ from the system backend", c.ProjectStore)
		}
	default:
		return fmt.Errorf("project_store must be frmnt, ephemeral, brew or malt")
	}
	return nil
}

// ValidateReleasePaths is required when constructing the release scope. An
// older native-only configuration can have its data directory in a native
// prefix, so its derived release path must not invalidate native operations.
func (c Config) ValidateReleasePaths() error {
	if err := c.Validate(); err != nil {
		return err
	}
	contains := func(root, path string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if contains(c.Paths.Releases, c.Paths.Data) {
		return fmt.Errorf("paths.releases cannot contain paths.data")
	}
	for _, protected := range []string{c.Brew.Prefix, c.Malt.Prefix, c.Paths.Store, c.Paths.State, c.Paths.Config, c.Paths.Brewfile, c.Paths.GithubManifest} {
		if protected != "" && (contains(c.Paths.Releases, protected) || contains(protected, c.Paths.Releases)) {
			return fmt.Errorf("paths.releases overlaps protected path %s", protected)
		}
	}
	return nil
}

// The accepted YAML subset contains mappings and explicitly typed scalars.
// Reject aliases, merge keys, nulls and implicit numeric conversions before
// decoding into defaults.
type schema map[string]any

const (
	stringType = "!!str"
	boolType   = "!!bool"
	intType    = "!!int"
)

var configSchema = schema{
	"backend":         stringType,
	"brew":            schema{"prefix": stringType, "executable": stringType},
	"malt":            schema{"prefix": stringType, "executable": stringType},
	"paths":           schema{"data": stringType, "brewfile": stringType, "store": stringType, "releases": stringType, "github_manifest": stringType, "state": stringType, "config": stringType},
	"cache":           schema{"warn_gib": intType, "prompt_gib": intType},
	"project_store":   stringType,
	"github_auth":     stringType,
	"MANAGE_FORMULAE": boolType, "MANAGE_CASKS": boolType, "MANAGE_TAPS": boolType,
	"MANAGE_APP_STORE": boolType, "MANAGE_VSCODE": boolType, "MANAGE_GO": boolType,
	"MANAGE_CARGO": boolType, "MANAGE_NPM": boolType, "MANAGE_UV": boolType, "MANAGE_KREW": boolType,
}

func validateMapping(n *yaml.Node, path string, fields schema) error {
	if n.Kind != yaml.MappingNode || n.Tag != "!!map" {
		return fmt.Errorf("decode config: %s must be a mapping", path)
	}
	seen := make(map[string]bool)
	for i := 0; i < len(n.Content); i += 2 {
		key, value := n.Content[i], n.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != stringType {
			return fmt.Errorf("decode config: invalid key in %s", path)
		}
		name := path + key.Value
		if seen[key.Value] {
			return fmt.Errorf("decode config: duplicate field %s", name)
		}
		seen[key.Value] = true
		field, ok := fields[key.Value]
		if !ok {
			return fmt.Errorf("decode config: unknown field %s", name)
		}
		switch t := field.(type) {
		case schema:
			if err := validateMapping(value, name+".", t); err != nil {
				return err
			}
		case string:
			if value.Kind != yaml.ScalarNode || value.Tag != t {
				return fmt.Errorf("decode config: %s must have type %s", name, t)
			}
		}
	}
	return nil
}

func hasMappingKey(root *yaml.Node, parent, child string) bool {
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value != parent {
			continue
		}
		n := root.Content[i+1]
		for j := 0; j < len(n.Content); j += 2 {
			if n.Content[j].Value == child {
				return true
			}
		}
	}
	return false
}
