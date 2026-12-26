package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/packages"
)

// Malt may use configured mirrors or an offline cache during install. Preview
// metadata is bound to the public catalog, so those modes belong in the CLI.
func checkMaltInstallSource() error {
	for _, key := range []string{"MALT_API_DOMAIN", "MALT_BOTTLE_DOMAIN", "HOMEBREW_API_DOMAIN", "HOMEBREW_BOTTLE_DOMAIN", "HOMEBREW_ARTIFACT_DOMAIN"} {
		if os.Getenv(key) != "" {
			return packages.Fail("unsupported_source", "Malt mirror overrides require package installation through the frmnt CLI.")
		}
	}
	if offline := os.Getenv("MALT_OFFLINE"); offline != "" && offline != "0" {
		return packages.Fail("unsupported_source", "Malt offline installation uses cached metadata. Use the frmnt CLI for this installation.")
	}
	return nil
}

// Homebrew reads these files after the launched environment. Check the files
// before relying on frmnt's flags for package scoping and side effects.
func checkMCPNativeWrite(cfg config.Config, kind string) error {
	if cfg.Backend == model.Malt {
		if kind == "install" {
			return checkMaltInstallSource()
		}
		return nil
	}
	cmd := model.Command{Executable: cfg.Brew.Executable, Args: []string{kind}}
	if cfg.StoreSourceBrewExecutable != "" {
		if kind == "install" {
			source := cmd
			source.Executable = cfg.StoreSourceBrewExecutable
			if err := checkMCPBrewEnvironment(source); err != nil {
				return err
			}
		}
		cmd.Env = map[string]string{
			"XDG_CONFIG_HOME":          filepath.Join(cfg.Brew.Prefix, "config"),
			"HOMEBREW_XDG_CONFIG_HOME": "",
		}
	}
	return checkMCPBrewEnvironment(cmd)
}

func checkMCPBrewEnvironment(cmd model.Command) error {
	env := func(key string) string {
		if v, ok := cmd.Env[key]; ok {
			return v
		}
		return os.Getenv(key)
	}
	home := env("HOME")
	if home == "" {
		return errors.New("Homebrew home directory is unavailable")
	}
	userConfig := filepath.Join(home, ".homebrew")
	if xdg := env("XDG_CONFIG_HOME"); xdg != "" {
		userConfig = filepath.Join(xdg, "homebrew")
	} else if xdg := env("HOMEBREW_XDG_CONFIG_HOME"); xdg != "" {
		userConfig = filepath.Join(xdg, "homebrew")
	}
	prefix := filepath.Dir(filepath.Dir(cmd.Executable))
	files := []string{"/etc/homebrew/brew.env", filepath.Join(prefix, "etc", "homebrew", "brew.env"), filepath.Join(userConfig, "brew.env")}
	guarded := map[string]bool{
		"HOMEBREW_NO_AUTO_UPDATE":       true,
		"HOMEBREW_NO_REQUIRE_TAP_TRUST": false,
	}
	nativeWrite := len(cmd.Args) > 0 && (cmd.Args[0] == "install" || cmd.Args[0] == "uninstall")
	if env("XDG_CONFIG_HOME") == "" {
		// Earlier Brew env files can otherwise redirect the later user file
		// lookup to a path that was never checked.
		guarded["HOMEBREW_XDG_CONFIG_HOME"] = false
	}
	if nativeWrite {
		for _, key := range []string{"HOMEBREW_NO_INSTALL_CLEANUP", "HOMEBREW_NO_AUTOREMOVE", "HOMEBREW_NO_INSTALL_UPGRADE"} {
			guarded[key] = true
		}
		for _, key := range []string{"HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK", "HOMEBREW_NO_VERIFY_ATTESTATIONS", "HOMEBREW_NO_SANDBOX_CASK", "HOMEBREW_CASK_OPTS"} {
			guarded[key] = false
		}
	}
	if len(cmd.Args) > 0 && cmd.Args[0] == "install" {
		for _, key := range []string{"HOMEBREW_API_DOMAIN", "HOMEBREW_BOTTLE_DOMAIN", "HOMEBREW_ARTIFACT_DOMAIN", "HOMEBREW_NO_INSTALL_FROM_API"} {
			if env(key) != "" {
				return errors.New("Homebrew package source overrides require native CLI review")
			}
			guarded[key] = false
		}
	}
	for _, file := range files {
		if err := checkMCPBrewEnvFile(file, guarded); err != nil {
			return err
		}
	}
	return nil
}

func checkMCPBrewEnvFile(path string, guarded map[string]bool) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return errors.New("Homebrew environment could not be checked")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return errors.New("Homebrew environment is not a regular file")
	}
	const limit = 64 << 10
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) > limit {
		return errors.New("Homebrew environment could not be checked")
	}
	for _, line := range strings.Split(string(b), "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		required, protected := guarded[key]
		if protected && (required && value != "1" || !required && value != "") {
			return fmt.Errorf("Homebrew environment overrides MCP package safety setting %s", key)
		}
	}
	return nil
}
