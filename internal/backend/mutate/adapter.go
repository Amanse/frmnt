// Package mutate provides typed native package mutations. Callers must establish
// ownership, dependency safety and (for cleanup) absence of active leases first.
package mutate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/progress"
)

type Adapter struct {
	Config config.Config
	Runner model.Runner
}
type Options struct {
	AllowSource bool
	Temporary   bool
	NoLink      bool
	Trusted     bool
	TapURL      string
}

var component = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+_.@-]*$`)

func validateID(id model.ID) error {
	n := len(strings.Split(id.Name, "/"))
	if (id.Kind == model.Tap && n != 2) || ((id.Kind == model.Formula || id.Kind == model.Cask) && n != 1 && n != 3) || (id.Kind != model.Formula && id.Kind != model.Cask && id.Kind != model.Tap) {
		return fmt.Errorf("invalid %s identity %q", id.Kind, id.Name)
	}
	for _, part := range strings.Split(id.Name, "/") {
		if !component.MatchString(part) || strings.Contains(part, "..") {
			return fmt.Errorf("invalid %s identity %q", id.Kind, id.Name)
		}
	}
	return nil
}

func (a Adapter) check() error {
	if a.Runner == nil {
		return fmt.Errorf("mutation runner is required")
	}
	if err := a.Config.Validate(); err != nil {
		return err
	}
	return nil
}

func (a Adapter) run(ctx context.Context, args ...string) ([]byte, error) {
	var cmd model.Command
	switch a.Config.Backend {
	case model.Homebrew:
		env := map[string]string{
			"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_INSTALL_CLEANUP": "1",
			"HOMEBREW_NO_AUTOREMOVE": "1", "HOMEBREW_NO_INSTALL_UPGRADE": "1",
			// Empty overrides disable inherited Homebrew bypasses. These
			// variables are treated as unset when blank by Homebrew.
			"HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK": "",
			"HOMEBREW_NO_REQUIRE_TAP_TRUST":          "",
			"HOMEBREW_NO_VERIFY_ATTESTATIONS":        "",
			"HOMEBREW_NO_SANDBOX_CASK":               "",
			"HOMEBREW_CASK_OPTS":                     "",
		}
		if a.Config.StoreSourceBrewExecutable != "" {
			// Homebrew derives HOMEBREW_USER_CONFIG_HOME from XDG_CONFIG_HOME
			// first. Scope trust, services env and other user config to the
			// disposable store instead of the user's shared Homebrew config.
			env["XDG_CONFIG_HOME"] = filepath.Join(a.Config.Brew.Prefix, "config")
			env["HOMEBREW_XDG_CONFIG_HOME"] = ""
		}
		cmd = model.Command{Executable: a.Config.Brew.Executable, Args: args, Env: env}
	case model.Malt:
		cmd = model.Command{Executable: a.Config.Malt.Executable, Args: args, Env: map[string]string{
			"MALT_PREFIX": a.Config.Malt.Prefix, "MALT_BREW_PATH": a.Config.Brew.Executable,
			"MALT_NO_VERSION_NOTIFIER": "1",
		}}
	default:
		return nil, fmt.Errorf("unsupported backend %q", a.Config.Backend)
	}
	var result model.Result
	var err error
	if streamer, ok := a.Runner.(interface {
		RunStream(context.Context, model.Command, func(string)) (model.Result, error)
	}); ok && progress.HasObserver(ctx) && streamable(args) {
		result, err = streamer.RunStream(ctx, cmd, func(line string) { progress.Line(ctx, line) })
	} else {
		result, err = a.Runner.Run(ctx, cmd)
	}
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", a.Config.Backend, strings.Join(args, " "), err)
	}
	return bytes.TrimSpace(result.Stdout), nil
}

// streamable limits live output forwarding to package mutation commands.
// Metadata and trust JSON queries stay quiet so they do not flash as progress.
func streamable(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "install", "uninstall", "upgrade", "update", "reinstall", "cleanup", "purge", "zap", "link", "unlink":
		return true
	}
	return false
}

func flag(k model.Kind) string { return "--" + string(k) }

func validateURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || strings.ContainsAny(raw, " \t\r\n") {
		return nil, fmt.Errorf("tap URL must be a literal HTTPS repository URL")
	}
	return u, nil
}

func (a Adapter) Install(ctx context.Context, id model.ID, o Options) (err error) {
	if err := a.check(); err != nil {
		return err
	}
	if err := validateID(id); err != nil {
		return err
	}
	if o.TapURL != "" && id.Kind != model.Tap {
		return fmt.Errorf("tap URL requires a tap")
	}
	if (o.Temporary || o.NoLink) && id.Kind != model.Formula {
		return fmt.Errorf("temporary installation requires a formula")
	}
	if o.AllowSource && id.Kind != model.Formula {
		return fmt.Errorf("source permission requires a formula")
	}
	// Malt uses its own pinned taps and checksum verification. Trusted is
	// Homebrew manifest metadata and never changes Malt or Homebrew trust there.
	if o.Trusted && a.Config.Backend == model.Homebrew && id.Kind != model.Tap && !strings.Contains(id.Name, "/") {
		return fmt.Errorf("explicit trust requires a qualified third-party identity")
	}
	if o.Trusted && a.Config.Backend == model.Homebrew && (strings.HasPrefix(id.Name, "homebrew/") || id.Name == "homebrew") {
		return fmt.Errorf("explicit trust requires a third-party identity")
	}
	if id.Kind == model.Tap {
		args := []string{"tap", id.Name}
		if o.TapURL != "" {
			u, err := validateURL(o.TapURL)
			if err != nil {
				return err
			}
			if a.Config.Backend == model.Malt {
				p := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
				slug := strings.Split(id.Name, "/")
				if len(p) != 2 || p[0] != slug[0] || (p[1] != slug[1] && p[1] != "homebrew-"+slug[1]) || u.Port() != "" || u.RawPath != "" {
					return fmt.Errorf("Malt tap URL must match the tap owner and repository")
				}
				args = append(args, "--url", o.TapURL)
			} else {
				args = append(args, o.TapURL)
			}
		}
		if _, err := a.run(ctx, args...); err != nil {
			return err
		}
		if o.Trusted && a.Config.Backend == model.Homebrew {
			_, err := a.run(ctx, "trust", "--tap", id.Name)
			return err
		}
		return nil
	}
	name := id.Name
	if a.Config.Backend == model.Homebrew {
		var granted bool
		name, granted, err = a.prepareBrew(ctx, id, o.Trusted)
		if err != nil {
			return err
		}
		defer func() {
			if granted && err != nil {
				err = fmt.Errorf("%w (Homebrew trust already granted)", err)
			}
		}()
	}
	if a.Config.Backend == model.Homebrew && id.Kind == model.Formula && !o.AllowSource {
		if err := a.bottles(ctx, name); err != nil {
			return err
		}
	}
	args := []string{"install", flag(id.Kind)}
	if id.Kind == model.Formula {
		if a.Config.Backend == model.Homebrew && !o.AllowSource {
			args = append(args, "--force-bottle")
		}
		if o.Temporary || o.NoLink {
			if a.Config.Backend == model.Homebrew {
				args = append(args, "--skip-link")
			} else {
				// Malt isolates dependency links. Its requested root can still be linked.
				args = append(args, "--isolate-deps")
			}
		}
	}
	args = append(args, name)
	_, err = a.run(ctx, args...)
	if err == nil && o.NoLink && a.Config.Backend == model.Malt {
		short, e := a.maltShortName(ctx, id)
		if e != nil {
			return e
		}
		_, err = a.run(ctx, "unlink", short)
	}
	return err
}

// Homebrew install and upgrade can implicitly install a tap and grant item
// trust for qualified names. Require an already installed tap and either
// explicit consent or a matching item-level trust entry before invoking them.
// Official API core names are shortened to avoid implicit tap installation.
func (a Adapter) prepareBrew(ctx context.Context, id model.ID, explicit bool) (string, bool, error) {
	parts := strings.Split(id.Name, "/")
	if len(parts) == 1 {
		return id.Name, false, nil
	}
	tap := strings.Join(parts[:2], "/")
	if (id.Kind == model.Formula && tap == "homebrew/core") || (id.Kind == model.Cask && tap == "homebrew/cask") {
		if explicit {
			return "", false, fmt.Errorf("official items do not require an explicit trust grant")
		}
		return parts[2], false, nil
	}
	raw, err := a.run(ctx, "tap")
	if err != nil {
		return "", false, err
	}
	installed := false
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if err := validateID(model.ID{Kind: model.Tap, Name: line}); err != nil {
			return "", false, fmt.Errorf("invalid Homebrew tap listing: %w", err)
		}
		if line == tap {
			installed = true
		}
	}
	if !installed {
		return "", false, fmt.Errorf("tap %q must be explicitly installed before using %q", tap, id.Name)
	}
	if explicit {
		if _, err := a.run(ctx, "trust", flag(id.Kind), id.Name); err != nil {
			return "", false, err
		}
		return id.Name, true, nil
	}
	raw, err = a.run(ctx, "trust", "--json=v1", flag(id.Kind))
	if err != nil {
		return "", false, err
	}
	var entries []string
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return "", false, fmt.Errorf("invalid Homebrew %s trust listing", id.Kind)
	}
	for _, entry := range entries {
		if strings.EqualFold(entry, id.Name) {
			return id.Name, false, nil
		}
	}
	return "", false, fmt.Errorf("%s %q requires explicit item trust before mutation", id.Kind, id.Name)
}

// Remove uses native uninstall dependency checks. Homebrew may also revoke
// the removed item's trust entry when its tap is not trusted as a whole.
func (a Adapter) Remove(ctx context.Context, id model.ID) error {
	if err := a.check(); err != nil {
		return err
	}
	if err := validateID(id); err != nil {
		return err
	}
	if id.Kind == model.Tap {
		_, err := a.run(ctx, "untap", id.Name)
		return err
	}
	name := id.Name
	if a.Config.Backend == model.Homebrew {
		var err error
		name, _, err = a.prepareBrew(ctx, id, false)
		if err != nil {
			return err
		}
	}
	if a.Config.Backend == model.Malt {
		var err error
		name, err = a.maltShortName(ctx, id)
		if err != nil {
			return err
		}
	}
	_, err := a.run(ctx, "uninstall", flag(id.Kind), name)
	return err
}

// RemoveStore removes a formula from a disposable frmnt-owned store. It forces
// removal of every installed keg and clears any pin without applying that
// behavior to system stores.
func (a Adapter) RemoveStore(ctx context.Context, id model.ID) error {
	if err := a.check(); err != nil {
		return err
	}
	if err := validateID(id); err != nil {
		return err
	}
	if id.Kind == model.Tap {
		return a.Remove(ctx, id)
	}
	if id.Kind != model.Formula {
		return fmt.Errorf("disposable store removal requires a formula")
	}
	if a.Config.StoreSourceBrewExecutable == "" {
		return fmt.Errorf("forced store removal requires the dedicated frmnt store")
	}
	_, err := a.run(ctx, "uninstall", "--formula", "--force", id.Name)
	return err
}

// RemoveAllVersions removes every installed keg of a system Homebrew formula
// in one atomic uninstall after explicitly enforcing item trust, pin
// protection, and installed-dependent checks. This avoids Homebrew's item-trust
// revocation on the first keg breaking subsequent multi-keg removal steps.
func (a Adapter) RemoveAllVersions(ctx context.Context, id model.ID) error {
	if err := a.check(); err != nil {
		return err
	}
	if err := validateID(id); err != nil {
		return err
	}
	if a.Config.Backend != model.Homebrew || id.Kind != model.Formula {
		return fmt.Errorf("all-version removal requires a Homebrew formula")
	}
	name, _, err := a.prepareBrew(ctx, id, false)
	if err != nil {
		return err
	}
	raw, err := a.run(ctx, "info", "--json=v2", "--formula", name)
	if err != nil {
		return err
	}
	var info struct {
		Formulae []struct {
			Name     string `json:"name"`
			FullName string `json:"full_name"`
			Pinned   *bool  `json:"pinned"`
		} `json:"formulae"`
	}
	if err := json.Unmarshal(raw, &info); err != nil || len(info.Formulae) != 1 {
		return fmt.Errorf("cannot verify pin state for %s", id.Name)
	}
	f := info.Formulae[0]
	if f.FullName != name && !(f.Name == name && (f.FullName == name || f.FullName == "homebrew/core/"+name)) {
		return fmt.Errorf("unexpected formula identity for %s", id.Name)
	}
	if f.Pinned == nil {
		return fmt.Errorf("cannot verify pin state for %s: missing pinned field", id.Name)
	}
	if *f.Pinned {
		return fmt.Errorf("formula %s is pinned; unpin it before uninstalling", id.Name)
	}
	usesRaw, err := a.run(ctx, "uses", "--installed", "--formula", name)
	if err != nil {
		return err
	}
	var dependents []string
	for _, line := range strings.Split(string(usesRaw), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			dependents = append(dependents, line)
		}
	}
	if len(dependents) > 0 {
		return fmt.Errorf("installed formulae depend on %s: %s", id.Name, strings.Join(dependents, ", "))
	}
	_, err = a.run(ctx, "uninstall", "--formula", "--force", name)
	return err
}

func (a Adapter) Upgrade(ctx context.Context, id model.ID, allowSource bool) error {
	if err := a.check(); err != nil {
		return err
	}
	if err := validateID(id); err != nil {
		return err
	}
	if id.Kind == model.Tap {
		return fmt.Errorf("tap upgrade is not supported; use update")
	}
	if allowSource && id.Kind != model.Formula {
		return fmt.Errorf("source permission requires a formula")
	}
	name := id.Name
	if a.Config.Backend == model.Homebrew {
		var err error
		name, _, err = a.prepareBrew(ctx, id, false)
		if err != nil {
			return err
		}
	}
	if a.Config.Backend == model.Malt {
		var err error
		name, err = a.maltShortName(ctx, id)
		if err != nil {
			return err
		}
	}
	if a.Config.Backend == model.Homebrew && id.Kind == model.Formula && !allowSource {
		if err := a.bottles(ctx, name); err != nil {
			return err
		}
	}
	args := []string{"upgrade", flag(id.Kind)}
	if a.Config.Backend == model.Homebrew && id.Kind == model.Formula && !allowSource {
		args = append(args, "--force-bottle")
	}
	_, err := a.run(ctx, append(args, name)...)
	return err
}

func (a Adapter) Update(ctx context.Context) error {
	if err := a.check(); err != nil {
		return err
	}
	_, err := a.run(ctx, "update")
	return err
}

// CleanCache may remove old versions or relocated kegs under native semantics.
// The caller must first prove there are no active leases.
func (a Adapter) CleanCache(ctx context.Context) error {
	if err := a.check(); err != nil {
		return err
	}
	args := []string{"cleanup", "--prune=30"}
	if a.Config.Backend == model.Malt {
		args = []string{"purge", "--cache=30"}
	}
	_, err := a.run(ctx, args...)
	return err
}

// Malt's typed native operations require short names. Refuse ambiguous or
// uncorroborated identities rather than selecting another tap's package.
func (a Adapter) maltShortName(ctx context.Context, id model.ID) (string, error) {
	raw, err := a.run(ctx, "list", flag(id.Kind), "--json")
	if err != nil {
		return "", err
	}
	var listing struct {
		Installed []struct {
			Type  model.Kind `json:"type"`
			Name  string     `json:"name"`
			Token string     `json:"token"`
			Tap   string     `json:"tap"`
		} `json:"installed"`
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("missing Malt installed listing")
	}
	if err := json.Unmarshal(raw, &listing); err != nil || listing.Installed == nil {
		return "", fmt.Errorf("invalid Malt installed listing")
	}
	short := id.Name[strings.LastIndex(id.Name, "/")+1:]
	count := 0
	match := false
	for _, r := range listing.Installed {
		if r.Type != id.Kind {
			return "", fmt.Errorf("unexpected Malt listing kind %q", r.Type)
		}
		name := r.Name
		if id.Kind == model.Cask && r.Token != "" {
			if name != "" && name != r.Token {
				return "", fmt.Errorf("conflicting Malt cask identity")
			}
			name = r.Token
		}
		full := name
		if strings.Contains(name, "/") {
			if r.Tap != "" && !strings.HasPrefix(name, r.Tap+"/") {
				return "", fmt.Errorf("conflicting Malt tap identity")
			}
		} else if r.Tap != "" && !((id.Kind == model.Formula && r.Tap == "homebrew/core") || (id.Kind == model.Cask && r.Tap == "homebrew/cask")) {
			full = r.Tap + "/" + name
		}
		if err := validateID(model.ID{Kind: id.Kind, Name: full}); err != nil {
			return "", err
		}
		if full[strings.LastIndex(full, "/")+1:] == short {
			count++
			if full == id.Name {
				match = true
			}
		}
	}
	if count != 1 || !match {
		return "", fmt.Errorf("Malt cannot uniquely resolve installed %s %q", id.Kind, id.Name)
	}
	return short, nil
}

type bottleInfo struct {
	Dependencies []string `json:"dependencies"`
	Name         string   `json:"name"`
	FullName     string   `json:"full_name"`
	Bottle       struct {
		Stable struct {
			Files map[string]struct {
				SHA256 string `json:"sha256"`
				URL    string `json:"url"`
			} `json:"files"`
		} `json:"stable"`
	} `json:"bottle"`
}

// bottles checks the target and all reported runtime dependencies. Native
// Homebrew can still fall back for dependencies if metadata changes after this
// observation. The requested formula is additionally passed --force-bottle.
func (a Adapter) bottles(ctx context.Context, name string) error {
	fail := func(err error) error {
		return fmt.Errorf("cannot verify Homebrew bottles for %q: %w; use --allow-source to skip bottle verification", name, err)
	}
	result, err := a.Runner.Run(ctx, model.Command{Executable: "/usr/bin/sw_vers", Args: []string{"-productVersion"}})
	if err != nil {
		return fail(err)
	}
	version := strings.TrimSpace(string(result.Stdout))
	majorText := strings.Split(version, ".")[0]
	major, err := strconv.Atoi(majorText)
	if err != nil || major < 11 {
		return fail(fmt.Errorf("unknown macOS version %q", version))
	}
	releases := []struct {
		major int
		tag   string
	}{{27, "golden_gate"}, {26, "tahoe"}, {15, "sequoia"}, {14, "sonoma"}, {13, "ventura"}, {12, "monterey"}, {11, "big_sur"}}
	known := false
	for _, r := range releases {
		if r.major == major {
			known = true
		}
	}
	if !known {
		return fail(fmt.Errorf("macOS %s is not in frmnt's bottle map; update frmnt", version))
	}
	deps, err := a.run(ctx, "deps", "--formula", "--full-name", name)
	if err != nil {
		return fail(err)
	}
	names := []string{name}
	seen := map[string]bool{name: true}
	for _, dep := range strings.Fields(string(deps)) {
		if err := validateID(model.ID{Kind: model.Formula, Name: dep}); err != nil {
			return fail(err)
		}
		if !seen[dep] {
			names = append(names, dep)
			seen[dep] = true
		}
	}
	for i := 0; i < len(names); i++ {
		n := names[i]
		raw, err := a.run(ctx, "info", "--json=v2", "--formula", n)
		if err != nil {
			return fail(err)
		}
		var info struct {
			Formulae []bottleInfo `json:"formulae"`
		}
		if err := json.Unmarshal(raw, &info); err != nil || len(info.Formulae) != 1 {
			return fail(fmt.Errorf("invalid formula metadata for %q", n))
		}
		f := info.Formulae[0]
		if f.Dependencies == nil {
			return fail(fmt.Errorf("missing dependency metadata for %q", n))
		}
		// Installed runtime edges can differ from the current recipe during upgrade.
		for _, dep := range f.Dependencies {
			if err := validateID(model.ID{Kind: model.Formula, Name: dep}); err != nil {
				return fail(err)
			}
			if !seen[dep] {
				names = append(names, dep)
				seen[dep] = true
			}
		}
		if f.FullName != n && !(f.Name == n && (f.FullName == n || f.FullName == "homebrew/core/"+n)) {
			return fail(fmt.Errorf("unexpected formula identity for %q", n))
		}
		compatible := false
		for tag, file := range f.Bottle.Stable.Files {
			validTag := tag == "all"
			for _, r := range releases {
				if r.major <= major && tag == "arm64_"+r.tag {
					validTag = true
				}
			}
			if validTag && len(file.SHA256) == 64 && strings.Trim(file.SHA256, "0123456789abcdefABCDEF") == "" && strings.HasPrefix(file.URL, "https://") {
				compatible = true
			}
		}
		if !compatible {
			subject := fmt.Sprintf("%q", n)
			if n != name {
				subject = fmt.Sprintf("dependency %q of %q", n, name)
			}
			return fmt.Errorf("no compatible arm64 bottle for %s on macOS %s; frmnt requires bottle evidence by default, so use --allow-source to allow a source build or prebuilt formula archive", subject, version)
		}
	}
	return nil
}

// Service controls only a verified package selected by the reconciler. The
// native service manager remains responsible for launchd and application data.
func (a Adapter) Service(ctx context.Context, id model.ID, action string) error {
	if err := a.check(); err != nil {
		return err
	}
	if err := validateID(id); err != nil {
		return err
	}
	if id.Kind != model.Formula {
		return fmt.Errorf("services require formulae")
	}
	switch action {
	case "start", "stop", "restart":
	default:
		return fmt.Errorf("unsupported service action")
	}
	name := id.Name
	if a.Config.Backend == model.Malt {
		short, e := a.maltShortName(ctx, id)
		if e != nil {
			return e
		}
		name = short
	}
	_, err := a.run(ctx, "services", action, name)
	return err
}

// Promote records explicit intent and links a previously temporary formula
// without overriding native link conflicts or keg-only restrictions.
func (a Adapter) Promote(ctx context.Context, id model.ID, noLink bool) error {
	if err := a.check(); err != nil {
		return err
	}
	if err := validateID(id); err != nil || id.Kind != model.Formula {
		return fmt.Errorf("promotion requires a canonical formula")
	}
	if a.Config.Backend == model.Malt {
		if noLink {
			return nil
		}
		name, err := a.maltShortName(ctx, id)
		if err != nil {
			return err
		}
		_, err = a.run(ctx, "link", name)
		return err
	}
	raw, err := a.run(ctx, "info", "--json=v2", "--formula", id.Name)
	if err != nil {
		return err
	}
	var data struct {
		Formulae []struct {
			KegOnly   bool    `json:"keg_only"`
			LinkedKeg *string `json:"linked_keg"`
			FullName  string  `json:"full_name"`
		} `json:"formulae"`
	}
	if err = json.Unmarshal(raw, &data); err != nil || len(data.Formulae) != 1 || data.Formulae[0].FullName != id.Name {
		return fmt.Errorf("cannot establish formula identity for promotion: %s", id.Name)
	}
	if _, err = a.run(ctx, "tab", "--installed-on-request", "--formula", id.Name); err != nil {
		return err
	}
	f := data.Formulae[0]
	if !noLink && !f.KegOnly && (f.LinkedKeg == nil || *f.LinkedKeg == "") {
		_, err = a.run(ctx, "link", id.Name)
		return err
	}
	return nil
}

func (a Adapter) Pin(ctx context.Context, id model.ID, pin bool) error {
	if err := a.check(); err != nil {
		return err
	}
	if err := validateID(id); err != nil {
		return err
	}
	if id.Kind != model.Formula && id.Kind != model.Cask {
		return fmt.Errorf("pin requires formula or cask")
	}
	name := id.Name
	if a.Config.Backend == model.Malt {
		short, e := a.maltShortName(ctx, id)
		if e != nil {
			return e
		}
		name = short
	}
	verb := "unpin"
	if pin {
		verb = "pin"
	}
	_, err := a.run(ctx, verb, flag(id.Kind), name)
	return err
}

// Zap is an explicit cask-only Homebrew action. It is never used by GC.
func (a Adapter) Zap(ctx context.Context, id model.ID) error {
	if err := a.check(); err != nil {
		return err
	}
	if err := validateID(id); err != nil {
		return err
	}
	if id.Kind != model.Cask || a.Config.Backend != model.Homebrew {
		return fmt.Errorf("zap requires a Homebrew cask; Malt has no equivalent explicit option")
	}
	_, err := a.run(ctx, "uninstall", "--cask", "--zap", id.Name)
	return err
}
