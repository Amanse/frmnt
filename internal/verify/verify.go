// Package verify independently checks native inventory against on-disk evidence.
package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"frmnt/internal/model"
)

type Verifier struct {
	Runner                         model.Runner
	BrewExecutable, MaltExecutable string
}

// Verify preserves the input, including its package slice and warnings. An
// inability to establish evidence is reported as an unverified snapshot.
func (v Verifier) Verify(ctx context.Context, snapshot model.Snapshot) (model.Snapshot, error) {
	out := snapshot
	out.Verified = false
	out.Packages = append([]model.Package(nil), snapshot.Packages...)
	for i := range out.Packages {
		out.Packages[i].Versions = append([]string(nil), snapshot.Packages[i].Versions...)
		out.Packages[i].Dependencies = append([]model.ID(nil), snapshot.Packages[i].Dependencies...)
	}
	out.Warnings = append([]string(nil), snapshot.Warnings...)
	fail := func(err error) (model.Snapshot, error) {
		out.Warnings = append(out.Warnings, "inventory verification: "+err.Error())
		return out, nil
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if v.Runner == nil {
		return fail(fmt.Errorf("missing native runner"))
	}
	prefix, err := realDir(snapshot.Prefix)
	if err != nil {
		return fail(fmt.Errorf("prefix identity: %w", err))
	}
	seen := map[model.ID]bool{}
	for _, p := range out.Packages {
		if seen[p.ID] || !validID(p.ID) {
			return fail(fmt.Errorf("invalid or duplicate ID %v", p.ID))
		}
		seen[p.ID] = true
	}
	switch snapshot.Backend {
	case model.Homebrew:
		exe, err := realExecutable(v.BrewExecutable)
		if err != nil {
			return fail(err)
		}
		expected, err := realExecutable(filepath.Join(snapshot.Prefix, "bin", "brew"))
		if err != nil || exe != expected || filepath.Base(exe) != "brew" || !within(prefix, exe) {
			return fail(fmt.Errorf("brew executable does not belong to prefix"))
		}
		r, err := v.Runner.Run(ctx, model.Command{Executable: v.BrewExecutable, Args: []string{"--prefix"}, Env: map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1"}})
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			return fail(fmt.Errorf("brew prefix query: %w", err))
		}
		native, err := realDir(strings.TrimSpace(string(r.Stdout)))
		if err != nil || native != prefix {
			return fail(fmt.Errorf("brew reports a different or invalid prefix"))
		}
		evidence, err := brewEvidence(prefix)
		if err != nil {
			return fail(err)
		}
		if err = compare(out.Packages, evidence); err != nil {
			return fail(err)
		}
		for i := range out.Packages {
			p := &out.Packages[i]
			if p.ID.Kind == model.Formula || p.ID.Kind == model.Cask {
				e := evidence[p.ID]
				p.Requested = e.requested
			}
			if p.ID.Kind == model.Cask {
				e := evidence[p.ID]
				p.Dependencies = nil
				p.DependenciesComplete = e.dependenciesKnown
				for _, encoded := range e.dependencies {
					kind, name, _ := strings.Cut(encoded, ":")
					if strings.HasPrefix(name, "homebrew/core/") {
						name = strings.TrimPrefix(name, "homebrew/core/")
					}
					if strings.HasPrefix(name, "homebrew/cask/") {
						name = strings.TrimPrefix(name, "homebrew/cask/")
					}
					id := model.ID{Kind: model.Kind(kind), Name: name}
					if !validID(id) || !seen[id] {
						p.DependenciesComplete = false
						continue
					}
					p.Dependencies = append(p.Dependencies, id)
				}
			}
			if p.ID.Kind == model.Formula {
				e := evidence[p.ID]
				observed := append([]model.ID(nil), p.Dependencies...)
				wasComplete := p.DependenciesComplete
				p.Dependencies = nil
				p.DependenciesComplete = e.dependenciesKnown
				deps := map[model.ID]bool{}
				for _, name := range e.dependencies {
					id := model.ID{Kind: model.Formula, Name: name}
					if !seen[id] {
						p.DependenciesComplete = false
						continue
					}
					if !deps[id] {
						p.Dependencies = append(p.Dependencies, id)
						deps[id] = true
					}
				}
				actual := map[model.ID]bool{}
				for _, id := range observed {
					actual[id] = true
				}
				if wasComplete && len(actual) != len(deps) {
					p.DependenciesComplete = false
				}
				for id := range actual {
					if !deps[id] {
						p.DependenciesComplete = false
						if seen[id] {
							p.Dependencies = append(p.Dependencies, id)
						}
					}
				}
				sort.Slice(p.Dependencies, func(i, j int) bool { return p.Dependencies[i].Name < p.Dependencies[j].Name })
			}
		}
	case model.Malt:
		exe, err := realExecutable(v.MaltExecutable)
		if err != nil {
			return fail(err)
		}
		if filepath.Base(exe) != "malt" {
			return fail(fmt.Errorf("unexpected Malt executable identity"))
		}
		r, err := v.Runner.Run(ctx, model.Command{Executable: v.MaltExecutable, Args: []string{"--version"}, Env: map[string]string{"MALT_PREFIX": snapshot.Prefix}})
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			return fail(fmt.Errorf("Malt version query: %w", err))
		}
		if strings.TrimSpace(string(r.Stdout)) != "malt 0.25.9" {
			return fail(fmt.Errorf("unsupported Malt version"))
		}
		evidence, err := v.maltEvidence(ctx, prefix, snapshot.Prefix)
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			return fail(err)
		}
		if err = compare(out.Packages, evidence); err != nil {
			return fail(err)
		}
		for i := range out.Packages {
			p := &out.Packages[i]
			if p.ID.Kind != model.Tap {
				p.Requested = evidence[p.ID].requested
				nativePin := p.Pinned
				physicalPin := evidence[p.ID].pinned
				if physicalPin == nil || (nativePin != nil && *nativePin != *physicalPin) {
					return fail(fmt.Errorf("Malt pin mismatch for %s", p.ID.Name))
				}
				p.Pinned = physicalPin
			}
			if p.ID.Kind == model.Formula {
				e := evidence[p.ID]
				p.DependenciesComplete = p.DependenciesComplete && e.dependenciesKnown
				actual := map[model.ID]bool{}
				for _, name := range e.dependencies {
					var matches []model.ID
					for id := range seen {
						if id.Kind == model.Formula && (id.Name == name || id.Name[strings.LastIndex(id.Name, "/")+1:] == name) {
							matches = append(matches, id)
						}
					}
					if len(matches) != 1 {
						p.DependenciesComplete = false
						continue
					}
					actual[matches[0]] = true
				}
				observed := map[model.ID]bool{}
				for _, id := range p.Dependencies {
					observed[id] = true
				}
				if len(actual) != len(observed) {
					p.DependenciesComplete = false
				}
				for id := range actual {
					if !observed[id] {
						p.DependenciesComplete = false
					}
				}
				p.Dependencies = nil
				for id := range actual {
					p.Dependencies = append(p.Dependencies, id)
				}
				sort.Slice(p.Dependencies, func(i, j int) bool { return p.Dependencies[i].Name < p.Dependencies[j].Name })
			}
			if p.ID.Kind == model.Cask {
				p.DependenciesComplete = false
			}
		}
	default:
		return fail(fmt.Errorf("unsupported backend %q", snapshot.Backend))
	}
	out.Verified = true
	return out, nil
}

func realDir(p string) (string, error) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
		return "", fmt.Errorf("invalid absolute directory %q", p)
	}
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	s, err := os.Stat(r)
	if err != nil || !s.IsDir() {
		return "", fmt.Errorf("not a directory %q", p)
	}
	return r, nil
}
func realExecutable(p string) (string, error) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return "", fmt.Errorf("invalid executable path %q", p)
	}
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("executable identity: %w", err)
	}
	s, err := os.Stat(r)
	if err != nil || !s.Mode().IsRegular() || s.Mode().Perm()&0111 == 0 {
		return "", fmt.Errorf("not executable %q", p)
	}
	return r, nil
}
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

var component = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9+_.@-]*$`)

func parts(s string, n int) bool {
	p := strings.Split(s, "/")
	if len(p) != n {
		return false
	}
	for _, x := range p {
		if !component.MatchString(x) || x == "." || x == ".." {
			return false
		}
	}
	return true
}
func validID(id model.ID) bool {
	switch id.Kind {
	case model.Tap:
		return parts(id.Name, 2)
	case model.Formula, model.Cask:
		return parts(id.Name, 1) || parts(id.Name, 3)
	}
	return false
}

type item struct {
	pinned            *bool
	versions          []string
	requested         *bool
	dependencies      []string
	dependenciesKnown bool
}

func compare(packages []model.Package, physical map[model.ID]item) error {
	if len(packages) != len(physical) {
		return fmt.Errorf("native and physical inventory counts differ (%d and %d)", len(packages), len(physical))
	}
	for _, p := range packages {
		e, ok := physical[p.ID]
		if !ok {
			return fmt.Errorf("no physical evidence for %s %s", p.ID.Kind, p.ID.Name)
		}
		a := append([]string(nil), p.Versions...)
		b := append([]string(nil), e.versions...)
		sort.Strings(a)
		sort.Strings(b)
		if !reflect.DeepEqual(a, b) {
			return fmt.Errorf("version mismatch for %s %s", p.ID.Kind, p.ID.Name)
		}
	}
	return nil
}

// dirs reads immediate children without following links. Missing store
// directories are empty only when the caller has already verified the prefix.
func dirs(path string, optional bool) ([]os.DirEntry, error) {
	st, err := os.Lstat(path)
	if optional && os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("not a physical directory: %s", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return nil, fmt.Errorf("directory traverses symlink: %s", path)
	}
	return os.ReadDir(path)
}
func readJSON(path string, target any) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("not a regular receipt: %s", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return fmt.Errorf("receipt traverses symlink: %s", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(b, target); err != nil {
		return fmt.Errorf("invalid JSON %s: %w", path, err)
	}
	return nil
}
func physicalDir(e os.DirEntry) bool { return e.IsDir() && e.Type()&os.ModeSymlink == 0 }
func packageID(kind model.Kind, name, tap string) (model.ID, error) {
	core := "homebrew/core"
	if kind == model.Cask {
		core = "homebrew/cask"
	}
	if !parts(name, 1) || !parts(tap, 2) {
		return model.ID{}, fmt.Errorf("invalid receipt name or tap: %q %q", name, tap)
	}
	if tap != core {
		name = tap + "/" + name
	}
	return model.ID{Kind: kind, Name: name}, nil
}

type depName struct {
	FullName string `json:"full_name"`
}
type receipt struct {
	LoadedFromAPI         bool            `json:"loaded_from_api"`
	LoadedFromInternalAPI bool            `json:"loaded_from_internal_api"`
	StoreSHA              string          `json:"store_sha256"`
	Requested             *bool           `json:"installed_on_request"`
	Runtime               json.RawMessage `json:"runtime_dependencies"`
	Source                struct {
		Tap        string `json:"tap"`
		Path       string `json:"path"`
		TapGitHead string `json:"tap_git_head"`
		Vendor     string `json:"vendor"`
		Version    string `json:"version"`
		Versions   struct {
			Stable string `json:"stable"`
			Head   string `json:"head"`
		} `json:"versions"`
	} `json:"source"`
}

func brewEvidence(prefix string) (map[model.ID]item, error) {
	result := map[model.ID]item{}
	racks, err := dirs(filepath.Join(prefix, "Cellar"), true)
	if err != nil {
		return nil, err
	}
	for _, rack := range racks {
		if !physicalDir(rack) || !parts(rack.Name(), 1) {
			return nil, fmt.Errorf("unexpected Cellar entry %s", rack.Name())
		}
		kegs, err := dirs(filepath.Join(prefix, "Cellar", rack.Name()), false)
		if err != nil {
			return nil, err
		}
		if len(kegs) == 0 {
			return nil, fmt.Errorf("empty formula rack %s", rack.Name())
		}
		var id model.ID
		requested := false
		known := true
		versions := []string{}
		deps := []string{}
		depsKnown := true
		for _, keg := range kegs {
			if !physicalDir(keg) || !parts(keg.Name(), 1) {
				return nil, fmt.Errorf("invalid keg %s", keg.Name())
			}
			var r receipt
			if err = readJSON(filepath.Join(prefix, "Cellar", rack.Name(), keg.Name(), "INSTALL_RECEIPT.json"), &r); err != nil {
				return nil, err
			}
			if !receiptVersionMatches(keg.Name(), r.Source.Versions.Stable, r.Source.Versions.Head) {
				return nil, fmt.Errorf("formula receipt version mismatch for %s/%s", rack.Name(), keg.Name())
			}
			k, err := packageID(model.Formula, rack.Name(), r.Source.Tap)
			if err != nil {
				return nil, err
			}
			if id.Name != "" && id != k {
				return nil, fmt.Errorf("conflicting keg identities for %s", rack.Name())
			}
			id = k
			versions = append(versions, keg.Name())
			var runtime []depName
			if err = json.Unmarshal(r.Runtime, &runtime); err != nil || runtime == nil {
				depsKnown = false
			}
			for _, d := range runtime {
				if !validID(model.ID{Kind: model.Formula, Name: d.FullName}) {
					depsKnown = false
					continue
				}
				deps = append(deps, d.FullName)
			}
			if r.Requested == nil {
				known = false
			} else if *r.Requested {
				requested = true
			}
		}
		if _, ok := result[id]; ok {
			return nil, fmt.Errorf("duplicate physical formula %s", id.Name)
		}
		var intent *bool
		if requested || known {
			intent = &requested
		}
		result[id] = item{versions: versions, requested: intent, dependencies: deps, dependenciesKnown: depsKnown}
	}
	casks, err := dirs(filepath.Join(prefix, "Caskroom"), true)
	if err != nil {
		return nil, err
	}
	for _, c := range casks {
		if !physicalDir(c) || !parts(c.Name(), 1) {
			return nil, fmt.Errorf("invalid caskroom entry %s", c.Name())
		}
		base := filepath.Join(prefix, "Caskroom", c.Name(), ".metadata")
		if _, err = dirs(base, false); err != nil {
			return nil, err
		}
		var r receipt
		if err = readJSON(filepath.Join(base, "INSTALL_RECEIPT.json"), &r); err != nil {
			return nil, err
		}
		id, err := packageID(model.Cask, c.Name(), r.Source.Tap)
		if err != nil {
			return nil, err
		}
		if !safeVersion(r.Source.Version) {
			return nil, fmt.Errorf("invalid cask version %s", c.Name())
		}
		versions, err := dirs(base, false)
		if err != nil {
			return nil, err
		}
		count := 0
		for _, version := range versions {
			if version.Name() == "INSTALL_RECEIPT.json" || version.Name() == "config.json" {
				continue
			}
			if !physicalDir(version) || version.Name() != r.Source.Version {
				return nil, fmt.Errorf("unexpected cask metadata version %s", version.Name())
			}
			stamps, err := dirs(filepath.Join(base, version.Name()), false)
			if err != nil {
				return nil, err
			}
			for _, stamp := range stamps {
				if !physicalDir(stamp) {
					return nil, fmt.Errorf("invalid cask metadata stamp")
				}
				path := filepath.Join(base, version.Name(), stamp.Name(), "Casks", c.Name()+".json")
				var definition map[string]any
				if err = readJSON(path, &definition); err != nil || definition == nil {
					return nil, fmt.Errorf("missing or invalid cask definition %s", path)
				}
				if tokenValue, exists := definition["token"]; exists {
					if token, ok := tokenValue.(string); !ok || token != c.Name() {
						return nil, fmt.Errorf("cask definition identity mismatch %s", path)
					}
				} else if !r.LoadedFromAPI && !r.LoadedFromInternalAPI && !caskSourceEvidence(prefix, c.Name(), r) {
					return nil, fmt.Errorf("partial cask definition without verifiable source receipt %s", path)
				}
				if version, exists := definition["version"]; exists {
					if v, ok := version.(string); !ok || v != r.Source.Version {
						return nil, fmt.Errorf("cask definition version mismatch %s", path)
					}
				}
				count++
			}
		}
		if count == 0 {
			return nil, fmt.Errorf("no cask metadata for %s", c.Name())
		}
		if _, ok := result[id]; ok {
			return nil, fmt.Errorf("duplicate physical cask %s", id.Name)
		}
		var runtime map[string][]depName
		err = json.Unmarshal(r.Runtime, &runtime)
		e := item{versions: []string{r.Source.Version}, requested: r.Requested, dependenciesKnown: err == nil && runtime != nil}
		for kind, rows := range runtime {
			var k model.Kind
			switch kind {
			case "formula":
				k = model.Formula
			case "cask":
				k = model.Cask
			default:
				e.dependenciesKnown = false
				continue
			}
			if rows == nil {
				e.dependenciesKnown = false
			}
			for _, d := range rows {
				e.dependencies = append(e.dependencies, string(k)+":"+d.FullName)
			}
		}
		result[id] = e
	}
	taps, err := tapEvidence(filepath.Join(prefix, "Library", "Taps"))
	if err != nil {
		return nil, err
	}
	for _, name := range taps {
		result[model.ID{Kind: model.Tap, Name: name}] = item{}
	}
	return result, nil
}
func tapEvidence(root string) ([]string, error) {
	owners, err := dirs(root, true)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, owner := range owners {
		if !physicalDir(owner) || !parts(owner.Name(), 1) {
			return nil, fmt.Errorf("invalid tap owner %s", owner.Name())
		}
		repos, err := dirs(filepath.Join(root, owner.Name()), false)
		if err != nil {
			return nil, err
		}
		for _, repo := range repos {
			if !physicalDir(repo) || !strings.HasPrefix(repo.Name(), "homebrew-") {
				return nil, fmt.Errorf("unrecognized tap directory %s", repo.Name())
			}
			short := strings.TrimPrefix(repo.Name(), "homebrew-")
			name := owner.Name() + "/" + short
			if !parts(name, 2) {
				return nil, fmt.Errorf("invalid tap %s", name)
			}
			config := filepath.Join(root, owner.Name(), repo.Name(), ".git", "config")
			resolved, err := filepath.EvalSymlinks(config)
			if err != nil || resolved != config {
				return nil, fmt.Errorf("tap config traverses symlink: %s", name)
			}
			stat, err := os.Lstat(config)
			if err != nil || !stat.Mode().IsRegular() {
				return nil, fmt.Errorf("missing tap git config %s", name)
			}
			b, err := os.ReadFile(config)
			if err != nil {
				return nil, err
			}
			origin := gitOrigin(string(b))
			origin = strings.TrimSuffix(strings.TrimSuffix(origin, "/"), ".git")
			if !strings.HasSuffix(origin, "/"+owner.Name()+"/"+repo.Name()) {
				return nil, fmt.Errorf("tap origin mismatch %s", name)
			}
			names = append(names, name)
		}
	}
	return names, nil
}
func gitOrigin(config string) string {
	section := ""
	origin := ""
	for _, line := range strings.Split(config, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = line
			continue
		}
		if section == `[remote "origin"]` {
			k, v, ok := strings.Cut(line, "=")
			if ok && strings.TrimSpace(k) == "url" {
				if origin != "" {
					return ""
				}
				origin = strings.TrimSpace(v)
			}
		}
	}
	return origin
}

// Version directory names must be single safe path components. Cask versions
// commonly contain a comma, and may contain other printable punctuation.
func safeVersion(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00\n\r")
}

type maltRow struct {
	Tag      string  `json:"tag"`
	Name     *string `json:"name"`
	Version  *string `json:"version"`
	Tap      *string `json:"tap"`
	FullName *string `json:"full_name"`
	Reason   *string `json:"reason"`
	Pinned   *int    `json:"pinned"`
}

// Malt 0.25.9 uses db/malt.db and schema_version 19 (src/db/schema.zig).
// Query the whole inventory in one statement. A failing statement,
// integrity check, unexpected version or unrecognized attribution fails closed.
const maltSQL = `
SELECT 'integrity' tag, integrity_check name, NULL version, NULL tap, NULL full_name, NULL reason, NULL pinned FROM pragma_integrity_check
UNION ALL SELECT 'schema', CAST(version AS TEXT), NULL,NULL,NULL,NULL,NULL FROM schema_version
UNION ALL SELECT 'table',name,NULL,NULL,NULL,NULL,NULL FROM sqlite_master WHERE type='table' AND name IN ('schema_version','kegs','casks','taps','dependencies')
UNION ALL SELECT 'formula',name,version,tap,full_name,install_reason,pinned FROM kegs
UNION ALL SELECT 'cask',token,version,tap,NULL,NULL,pinned FROM casks
UNION ALL SELECT 'tap',name,NULL,NULL,NULL,NULL,NULL FROM taps
UNION ALL SELECT 'edge',d.dep_name,k.name,k.tap,k.full_name,d.dep_type,NULL FROM dependencies d JOIN kegs k ON k.id=d.keg_id
UNION ALL SELECT 'kegpath',name,version,tap,cellar_path,CAST(revision AS TEXT),NULL FROM kegs
UNION ALL SELECT 'caskpath',token,app_path,NULL,NULL,NULL,NULL FROM casks
UNION ALL SELECT 'kegdigest',cellar_path,store_sha256,NULL,NULL,NULL,NULL FROM kegs
UNION ALL SELECT 'orphan',CAST(d.keg_id AS TEXT),NULL,NULL,NULL,NULL,NULL FROM dependencies d LEFT JOIN kegs k ON k.id=d.keg_id WHERE k.id IS NULL;`

func (v Verifier) maltEvidence(ctx context.Context, prefix, original string) (map[model.ID]item, error) {
	dbdir := filepath.Join(prefix, "db")
	entries, err := dirs(dbdir, true)
	if err != nil {
		return nil, fmt.Errorf("Malt database directory: %w", err)
	}
	dbpath := filepath.Join(dbdir, "malt.db")
	st, err := os.Lstat(dbpath)
	if os.IsNotExist(err) {
		if len(entries) != 0 {
			return nil, fmt.Errorf("Malt database missing in nonempty database directory")
		}
		for _, name := range []string{"Cellar", "Caskroom"} {
			rows, e := dirs(filepath.Join(prefix, name), true)
			if e != nil || len(rows) != 0 {
				return nil, fmt.Errorf("Malt database absent but %s is not empty", name)
			}
		}
		return map[model.ID]item{}, nil
	}
	if err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("Malt database is not a regular file")
	}
	// SQLite may create shared-memory files when opening a WAL database even
	// read-only. Refuse sidecars and WAL mode before opening the database.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, e := os.Lstat(dbpath + suffix); !os.IsNotExist(e) {
			return nil, fmt.Errorf("Malt database has a journal or inaccessible sidecar")
		}
	}
	f, err := os.Open(dbpath)
	if err != nil {
		return nil, err
	}
	header := make([]byte, 20)
	_, err = f.Read(header)
	f.Close()
	if err != nil || string(header[:16]) != "SQLite format 3\x00" || (header[18] != 1 && header[18] != 2) || header[19] != header[18] {
		return nil, fmt.Errorf("unsupported Malt SQLite header or journal mode")
	}
	uri := url.URL{Scheme: "file", Path: dbpath, RawQuery: "mode=ro&immutable=1"}
	r, err := v.Runner.Run(ctx, model.Command{Executable: "/usr/bin/sqlite3", Args: []string{"-readonly", "-batch", "-bail", "-json", uri.String(), maltSQL}})
	if err != nil {
		return nil, fmt.Errorf("Malt read-only SQLite query: %w", err)
	}
	after, err := os.Lstat(dbpath)
	if err != nil || !os.SameFile(st, after) || st.Size() != after.Size() || !st.ModTime().Equal(after.ModTime()) {
		return nil, fmt.Errorf("Malt database changed during verification")
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, e := os.Lstat(dbpath + suffix); !os.IsNotExist(e) {
			return nil, fmt.Errorf("Malt database changed journal state")
		}
	}
	var rows []maltRow
	if err = json.Unmarshal(r.Stdout, &rows); err != nil || rows == nil {
		return nil, fmt.Errorf("invalid Malt SQLite output")
	}
	tables := map[string]bool{}
	edges := map[model.ID][]string{}
	edgeKnown := map[model.ID]bool{}
	schema := false
	integrity := false
	result := map[model.ID]item{}
	physical := map[string]bool{}
	kegTaps := map[string]string{}
	kegVersions := map[string]string{}
	digests := map[string]string{}
	caskPaths := map[string]*string{}
	for _, row := range rows {
		if row.Name == nil {
			return nil, fmt.Errorf("null Malt inventory name")
		}
		name := *row.Name
		switch row.Tag {
		case "integrity":
			if name != "ok" || integrity {
				return nil, fmt.Errorf("Malt database integrity check failed")
			}
			integrity = true
		case "schema":
			if name != "19" && (!parts(name, 1) || !regexp.MustCompile(`^[0-9]+$`).MatchString(name)) {
				return nil, fmt.Errorf("invalid Malt schema version")
			}
			if name == "19" {
				schema = true
			}
			if !regexp.MustCompile(`^([1-9]|1[0-9])$`).MatchString(name) {
				return nil, fmt.Errorf("unsupported Malt schema version %s", name)
			}
		case "table":
			tables[name] = true
		case "tap":
			if !parts(name, 2) {
				return nil, fmt.Errorf("invalid Malt tap %q", name)
			}
			id := model.ID{Kind: model.Tap, Name: name}
			if _, ok := result[id]; ok {
				return nil, fmt.Errorf("duplicate Malt tap")
			}
			result[id] = item{}
		case "kegpath":
			if !parts(name, 1) || row.Version == nil || row.FullName == nil || row.Reason == nil {
				return nil, fmt.Errorf("invalid Malt keg path record")
			}
			revision, err := strconv.Atoi(*row.Reason)
			if err != nil || revision < 0 || !safeVersion(*row.Version) {
				return nil, fmt.Errorf("invalid Malt revision")
			}
			leaf := *row.Version
			if revision > 0 {
				leaf += "_" + strconv.Itoa(revision)
			}
			expected := filepath.Join(original, "Cellar", name, leaf)
			if *row.FullName != expected {
				return nil, fmt.Errorf("Malt cellar path mismatch for %s", name)
			}
			actual := filepath.Join(prefix, "Cellar", name, leaf)
			resolved, err := realDir(actual)
			if err != nil || resolved != actual {
				return nil, fmt.Errorf("missing or linked Malt keg %s", actual)
			}
			if physical[actual] {
				return nil, fmt.Errorf("duplicate Malt keg path %s", actual)
			}
			physical[actual] = true
			if row.Tap == nil || !parts(*row.Tap, 2) {
				return nil, fmt.Errorf("invalid Malt keg tap")
			}
			kegTaps[actual] = *row.Tap
			kegVersions[actual] = *row.Version
		case "kegdigest":
			if row.Version == nil {
				return nil, fmt.Errorf("missing Malt store digest")
			}
			if _, ok := digests[name]; ok {
				return nil, fmt.Errorf("duplicate Malt keg digest")
			}
			digests[name] = *row.Version
		case "caskpath":
			if !parts(name, 1) {
				return nil, fmt.Errorf("invalid Malt cask path record")
			}
			caskPaths[name] = row.Version
		case "orphan":
			return nil, fmt.Errorf("orphan Malt dependency")
		case "edge":
			if row.Version == nil || row.Tap == nil || row.Reason == nil {
				return nil, fmt.Errorf("invalid Malt dependency")
			}
			id, err := packageID(model.Formula, *row.Version, *row.Tap)
			if err != nil {
				return nil, err
			}
			edges[id] = append(edges[id], name)
			if _, ok := edgeKnown[id]; !ok {
				edgeKnown[id] = true
			}
			if *row.Reason != "runtime" {
				edgeKnown[id] = false
			}
		case "formula", "cask":
			if row.Version == nil || !safeVersion(*row.Version) || row.Tap == nil || !parts(*row.Tap, 2) {
				return nil, fmt.Errorf("unknown Malt tap or version for %s", name)
			}
			kind := model.Formula
			if row.Tag == "cask" {
				kind = model.Cask
			}
			id, err := packageID(kind, name, *row.Tap)
			if err != nil {
				return nil, err
			}
			if kind == model.Formula && (row.FullName == nil || (*row.FullName != name && *row.FullName != *row.Tap+"/"+name)) {
				return nil, fmt.Errorf("conflicting Malt full name for %s", name)
			}
			if row.Pinned == nil || (*row.Pinned != 0 && *row.Pinned != 1) {
				return nil, fmt.Errorf("invalid Malt pin for %s", name)
			}
			pin := *row.Pinned == 1
			e := result[id]
			if e.pinned != nil && *e.pinned != pin {
				return nil, fmt.Errorf("conflicting Malt pins for %s", name)
			}
			e.pinned = &pin
			for _, version := range e.versions {
				if version == *row.Version {
					return nil, fmt.Errorf("duplicate Malt version for %s", name)
				}
			}
			e.versions = append(e.versions, *row.Version)
			if kind == model.Formula && row.Reason != nil {
				var requested bool
				switch *row.Reason {
				case "direct":
					requested = true
				case "dependency":
					requested = false
				default:
					result[id] = e
					continue
				}
				if e.requested == nil {
					e.requested = &requested
				} else if requested {
					e.requested = &requested
				}
			}
			result[id] = e
		default:
			return nil, fmt.Errorf("unexpected Malt query row")
		}
	}
	if !integrity || !schema || !tables["schema_version"] || !tables["kegs"] || !tables["casks"] || !tables["taps"] || !tables["dependencies"] {
		return nil, fmt.Errorf("incomplete Malt database schema")
	}
	for path := range physical {
		originalPath := filepath.Join(original, strings.TrimPrefix(path, prefix+string(filepath.Separator)))
		digest, ok := digests[originalPath]
		if !ok {
			return nil, fmt.Errorf("missing Malt keg digest %s", path)
		}
		var r receipt
		if err := readJSON(filepath.Join(path, "INSTALL_RECEIPT.json"), &r); err != nil {
			return nil, err
		}
		if r.Source.Vendor != "malt" || r.Source.Tap != kegTaps[path] || r.StoreSHA != digest || (r.Source.Versions.Stable != kegVersions[path] && r.Source.Versions.Stable != filepath.Base(path)) {
			return nil, fmt.Errorf("Malt keg receipt identity mismatch %s", path)
		}
	}
	if err := checkMaltPhysical(prefix, physical, caskPaths); err != nil {
		return nil, err
	}
	for id, e := range result {
		if id.Kind != model.Formula {
			continue
		}
		e.dependencies = edges[id]
		e.dependenciesKnown = len(edges[id]) == 0 || edgeKnown[id]
		result[id] = e
	}
	for id := range edges {
		if _, ok := result[id]; !ok {
			return nil, fmt.Errorf("Malt dependency has no matching parent")
		}
	}
	return result, nil
}

// A receipt records the upstream version separately from the keg revision.
func receiptVersionMatches(keg, stable, head string) bool {
	for _, v := range []string{stable, head} {
		if v == "" {
			continue
		}
		if keg == v {
			return true
		}
		if rest, ok := strings.CutPrefix(keg, v+"_"); ok && regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(rest) {
			return true
		}
	}
	return false
}

// ReadMalt reads the installed inventory directly from the versioned database.
// It never invokes Malt's listing commands, which may initialize or migrate the
// database. An absent prefix or unsupported database is an error.
func (v Verifier) ReadMalt(ctx context.Context, prefix string) (model.Snapshot, error) {
	s := model.Snapshot{Backend: model.Malt, Prefix: prefix}
	if err := ctx.Err(); err != nil {
		return s, err
	}
	if v.Runner == nil {
		return s, fmt.Errorf("missing native runner")
	}
	root, err := realDir(prefix)
	if err != nil {
		return s, fmt.Errorf("Malt prefix identity: %w", err)
	}
	exe, err := realExecutable(v.MaltExecutable)
	if err != nil {
		return s, err
	}
	if filepath.Base(exe) != "malt" {
		return s, fmt.Errorf("unexpected Malt executable identity")
	}
	r, err := v.Runner.Run(ctx, model.Command{Executable: v.MaltExecutable, Args: []string{"--version"}, Env: map[string]string{"MALT_PREFIX": prefix}})
	if err != nil {
		return s, fmt.Errorf("Malt version query: %w", err)
	}
	if strings.TrimSpace(string(r.Stdout)) != "malt 0.25.9" {
		return s, fmt.Errorf("unsupported Malt version")
	}
	evidence, err := v.maltEvidence(ctx, root, prefix)
	if err != nil {
		return s, err
	}
	for id, e := range evidence {
		p := model.Package{ID: id, Versions: append([]string(nil), e.versions...), Requested: e.requested, Pinned: e.pinned}
		sort.Strings(p.Versions)
		switch id.Kind {
		case model.Tap:
			p.DependenciesComplete = true
		case model.Formula:
			p.DependenciesComplete = e.dependenciesKnown
			seen := map[model.ID]bool{}
			for _, name := range e.dependencies {
				var matches []model.ID
				for other := range evidence {
					if other.Kind == model.Formula && (other.Name == name || other.Name[strings.LastIndex(other.Name, "/")+1:] == name) {
						matches = append(matches, other)
					}
				}
				if len(matches) != 1 {
					p.DependenciesComplete = false
					continue
				}
				if !seen[matches[0]] {
					p.Dependencies = append(p.Dependencies, matches[0])
					seen[matches[0]] = true
				}
			}
			sort.Slice(p.Dependencies, func(i, j int) bool { return p.Dependencies[i].Name < p.Dependencies[j].Name })
		case model.Cask:
			s.Warnings = append(s.Warnings, "Unknown cask dependencies: "+id.Name)
		}
		if id.Kind == model.Formula && !p.DependenciesComplete {
			s.Warnings = append(s.Warnings, "Incomplete formula dependencies: "+id.Name)
		}
		s.Packages = append(s.Packages, p)
	}
	sort.Slice(s.Packages, func(i, j int) bool {
		a, b := s.Packages[i].ID, s.Packages[j].ID
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Name < b.Name
	})
	sort.Strings(s.Warnings)
	s.Verified = true
	return s, nil
}

// Malt's Caskroom is best effort. An application path can serve as physical
// evidence when no Caskroom exists. Unknown or absent artifacts fail closed.
func checkMaltPhysical(prefix string, expected map[string]bool, casks map[string]*string) error {
	racks, err := dirs(filepath.Join(prefix, "Cellar"), true)
	if err != nil {
		return err
	}
	found := map[string]bool{}
	for _, rack := range racks {
		if !physicalDir(rack) || !parts(rack.Name(), 1) {
			return fmt.Errorf("invalid Malt rack %s", rack.Name())
		}
		dir := filepath.Join(prefix, "Cellar", rack.Name())
		versions, err := dirs(dir, false)
		if err != nil {
			return err
		}
		if len(versions) == 0 {
			return fmt.Errorf("empty Malt rack %s", dir)
		}
		for _, version := range versions {
			path := filepath.Join(dir, version.Name())
			if !physicalDir(version) || !expected[path] {
				return fmt.Errorf("unrecorded or linked Malt keg %s", path)
			}
			found[path] = true
		}
	}
	if len(found) != len(expected) {
		return fmt.Errorf("Malt keg inventory incomplete")
	}
	rooms, err := dirs(filepath.Join(prefix, "Caskroom"), true)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for _, room := range rooms {
		if !physicalDir(room) {
			return fmt.Errorf("invalid Malt caskroom entry %s", room.Name())
		}
		if _, ok := casks[room.Name()]; !ok {
			return fmt.Errorf("unrecorded Malt caskroom %s", room.Name())
		}
		present[room.Name()] = true
	}
	for name, app := range casks {
		if present[name] {
			continue
		}
		if app == nil || !filepath.IsAbs(*app) || filepath.Clean(*app) != *app {
			return fmt.Errorf("no physical Malt cask evidence for %s", name)
		}
		if _, err := os.Stat(*app); err != nil {
			return fmt.Errorf("missing Malt cask artifact for %s", name)
		}
	}
	return nil
}

// Third-party native Casks can legitimately persist an empty definition JSON.
// Their installed receipt must independently identify the tap, exact version,
// Git revision and source path below that tap's Casks directory.
func caskSourceEvidence(prefix, token string, r receipt) bool {
	parts := strings.Split(r.Source.Tap, "/")
	if len(parts) != 2 || len(r.Source.TapGitHead) != 40 || filepath.Clean(r.Source.Path) != r.Source.Path || !filepath.IsAbs(r.Source.Path) {
		return false
	}
	for _, ch := range r.Source.TapGitHead {
		if !strings.ContainsRune("0123456789abcdef", ch) {
			return false
		}
	}
	root := filepath.Join(prefix, "Library", "Taps", parts[0], "homebrew-"+parts[1], "Casks")
	rel, err := filepath.Rel(root, r.Source.Path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../") && filepath.Base(rel) == token+".rb"
}
