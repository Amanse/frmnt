// Package config resolves frmnt configuration without creating any files.
package config

import (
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
	Data     string `yaml:"data"`
	Brewfile string `yaml:"brewfile"`
	State    string `yaml:"state"`
	Config   string `yaml:"config"`
}

type Cache struct {
	WarnGiB   int `yaml:"warn_gib"`
	PromptGiB int `yaml:"prompt_gib"`
}

type Config struct {
	Backend model.Backend `yaml:"backend"`
	Brew    BackendConfig `yaml:"brew"`
	Malt    BackendConfig `yaml:"malt"`
	Paths   Paths         `yaml:"paths"`
	Manage  Kinds         `yaml:",inline"`
	Cache   Cache         `yaml:"cache"`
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
		Paths:  Paths{Data: data, Brewfile: filepath.Join(data, "Brewfile"), State: filepath.Join(state, "frmnt"), Config: filepath.Join(conf, "frmnt", "config.yml")},
		Manage: Kinds{Formulae: true, Casks: true, Taps: true}, Cache: Cache{WarnGiB: 5, PromptGiB: 10}}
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
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) && !explicit {
		return c, c.Validate()
	}
	if err != nil {
		return Config{}, fmt.Errorf("open config: %w", err)
	}
	defer f.Close()
	c.Paths.Config = path
	// Distinguish an omitted Brewfile path from an explicitly empty one.
	c.Paths.Brewfile = "\x00"
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("config must contain exactly one YAML document")
	}
	if c.Paths.Brewfile == "\x00" {
		c.Paths.Brewfile = filepath.Join(c.Paths.Data, "Brewfile")
	}
	if explicit && c.Paths.Config != path {
		return Config{}, fmt.Errorf("paths.config must match explicitly loaded config path")
	}
	return c, c.Validate()
}

// Validate checks paths and supported feature flags without consulting the filesystem.
func (c Config) Validate() error {
	if c.Backend != model.Malt && c.Backend != model.Homebrew {
		return fmt.Errorf("unsupported backend %q", c.Backend)
	}
	paths := map[string]string{"brew.prefix": c.Brew.Prefix, "brew.executable": c.Brew.Executable, "malt.prefix": c.Malt.Prefix, "malt.executable": c.Malt.Executable, "paths.data": c.Paths.Data, "paths.brewfile": c.Paths.Brewfile, "paths.state": c.Paths.State, "paths.config": c.Paths.Config}
	for key, p := range paths {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsRune(p, '\x00') {
			return fmt.Errorf("%s must be a clean absolute path", key)
		}
	}
	if c.Brew.Executable == c.Malt.Executable || c.Brew.Prefix == c.Malt.Prefix {
		return fmt.Errorf("backend paths must be distinct")
	}
	p := []string{c.Paths.Data, c.Paths.Brewfile, c.Paths.State, c.Paths.Config}
	for i := range p {
		for j := 0; j < i; j++ {
			if p[i] == p[j] {
				return fmt.Errorf("data, Brewfile, state and config paths must be distinct")
			}
		}
	}
	if c.Manage.AppStore || c.Manage.VSCode || c.Manage.Go || c.Manage.Cargo || c.Manage.NPM || c.Manage.UV || c.Manage.Krew {
		return fmt.Errorf("optional ecosystems are not yet supported")
	}
	if c.Cache.WarnGiB < 0 || c.Cache.PromptGiB < 0 || c.Cache.PromptGiB < c.Cache.WarnGiB {
		return fmt.Errorf("cache thresholds must be nonnegative and prompt_gib must be at least warn_gib")
	}
	return nil
}
