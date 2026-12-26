// Package manifest reads the literal subset of the Homebrew Bundle DSL.
// It never invokes Ruby.
package manifest

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"frmnt/internal/model"
)

type Entry struct {
	ID         model.ID
	Line       int
	Start, End int
	Options    map[string]any
}
type Document struct {
	Source  []byte
	Entries []Entry
}

var kinds = map[string]model.Kind{
	"brew": model.Formula, "cask": model.Cask, "tap": model.Tap,
	"mas": "mas", "vscode": "vscode", "go": "go", "cargo": "cargo", "npm": "npm", "uv": "uv", "krew": "krew",
	"flatpak": "flatpak", "whalebrew": "whalebrew", "snap": "snap", "trust": "trust",
}
var options = map[string]map[string]bool{
	"brew":   keys("args,link, restart_service, start_service, conflict, conflicts_with,trusted"),
	"cask":   keys("args,appdir,greedy,require_sha,conflicts_with,trusted"),
	"tap":    keys("clone_target,branch,force_auto_update,custom_remote,trusted"),
	"mas":    keys("id,version"),
	"vscode": keys("version"), "go": keys("args"), "cargo": keys("args"),
	"npm": keys("args"), "uv": keys("args"), "krew": keys("args"),
	"flatpak": keys("args"), "whalebrew": keys("args"), "snap": keys("args"), "trust": keys(""),
}

func keys(s string) map[string]bool {
	m := map[string]bool{}
	for _, k := range strings.Split(s, ",") {
		if k = strings.TrimSpace(k); k != "" {
			m[k] = true
		}
	}
	return m
}

type token struct {
	kind, val        string
	start, end, line int
}
type lexer struct {
	s         []byte
	pos, line int
}

func (l *lexer) next() (token, error) {
	for l.pos < len(l.s) {
		c := l.s[l.pos]
		if c == ' ' || c == '\t' || c == '\r' {
			l.pos++
			continue
		}
		if c == '#' {
			for l.pos < len(l.s) && l.s[l.pos] != '\n' {
				l.pos++
			}
			continue
		}
		break
	}
	t := token{start: l.pos, line: l.line}
	if l.pos == len(l.s) {
		t.kind = "eof"
		t.end = l.pos
		return t, nil
	}
	c := l.s[l.pos]
	l.pos++
	switch {
	case c == '\n':
		t.kind = "\n"
		l.line++
	case c == '\'' || c == '"':
		t.kind = "str"
		var b strings.Builder
		closed := false
		for l.pos < len(l.s) {
			x := l.s[l.pos]
			l.pos++
			if x == c {
				closed = true
				break
			}
			if x == '\n' || x == '\r' {
				return t, fmt.Errorf("line %d: multiline string unsupported", t.line)
			}
			if c == '"' && x == '#' && l.pos < len(l.s) && strings.ContainsRune("{@$", rune(l.s[l.pos])) {
				return t, fmt.Errorf("line %d: interpolation unsupported", t.line)
			}
			if x == '\\' {
				if l.pos == len(l.s) {
					break
				}
				y := l.s[l.pos]
				l.pos++
				if y == c || y == '\\' {
					x = y
				} else {
					return t, fmt.Errorf("line %d: unsupported string escape", t.line)
				}
			}
			b.WriteByte(x)
		}
		if !closed {
			return t, fmt.Errorf("line %d: unterminated string", t.line)
		}
		t.val = b.String()
	case isWord(c):
		t.kind = "word"
		for l.pos < len(l.s) && (isWord(l.s[l.pos]) || digit(l.s[l.pos])) {
			l.pos++
		}
		t.val = string(l.s[t.start:l.pos])
	case digit(c):
		t.kind = "int"
		for l.pos < len(l.s) && digit(l.s[l.pos]) {
			l.pos++
		}
		t.val = string(l.s[t.start:l.pos])
	case c == '-' && l.pos < len(l.s) && digit(l.s[l.pos]):
		t.kind = "int"
		for l.pos < len(l.s) && digit(l.s[l.pos]) {
			l.pos++
		}
		t.val = string(l.s[t.start:l.pos])
	case strings.ContainsRune("(),[]{}:", rune(c)):
		t.kind = string(c)
	case c == '=' && l.pos < len(l.s) && l.s[l.pos] == '>':
		l.pos++
		t.kind = "=>"
	default:
		return t, fmt.Errorf("line %d: unsupported character %q", t.line, c)
	}
	t.end = l.pos
	return t, nil
}
func digit(c byte) bool  { return c >= '0' && c <= '9' }
func isWord(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' }

type parser struct {
	l       lexer
	t       token
	err     error
	lastEnd int
}

func (p *parser) advance() {
	if p.err == nil {
		p.lastEnd = p.t.end
		p.t, p.err = p.l.next()
	}
}
func (p *parser) fail(s string) error {
	if p.err != nil {
		return p.err
	}
	return fmt.Errorf("line %d: %s", p.t.line, s)
}
func (p *parser) skipNL() {
	for p.t.kind == "\n" && p.err == nil {
		p.advance()
	}
}
func (p *parser) value(depth int) (any, error) {
	if depth > 32 {
		return nil, p.fail("literal nesting too deep")
	}
	t := p.t
	switch t.kind {
	case "str":
		p.advance()
		return t.val, p.err
	case "word":
		if t.val == "true" || t.val == "false" {
			p.advance()
			return t.val == "true", p.err
		}
		if digit(t.val[0]) {
			n, e := strconv.ParseInt(t.val, 10, 64)
			if e != nil {
				return nil, p.fail("invalid integer")
			}
			p.advance()
			return n, p.err
		}
	case "int":
		digits := strings.TrimPrefix(t.val, "-")
		if len(digits) > 1 && digits[0] == '0' {
			return nil, p.fail("leading-zero integer unsupported")
		}
		n, e := strconv.ParseInt(t.val, 10, 64)
		if e != nil {
			return nil, p.fail("invalid integer")
		}
		p.advance()
		return n, p.err
	case ":":
		p.advance()
		if p.t.kind != "word" || digit(p.t.val[0]) {
			return nil, p.fail("expected symbol name")
		}
		v := p.t.val
		p.advance()
		return symbol(v), p.err
	case "[":
		p.advance()
		p.skipNL()
		a := []any{}
		for p.t.kind != "]" {
			v, e := p.value(depth + 1)
			if e != nil {
				return nil, e
			}
			a = append(a, v)
			p.skipNL()
			if p.t.kind == "]" {
				break
			}
			if p.t.kind != "," {
				return nil, p.fail("expected comma or ]")
			}
			p.advance()
			p.skipNL()
		}
		p.advance()
		return a, p.err
	case "{":
		p.advance()
		p.skipNL()
		m := map[string]any{}
		for p.t.kind != "}" {
			k, e := p.key()
			if e != nil {
				return nil, e
			}
			p.skipNL()
			v, e := p.value(depth + 1)
			if e != nil {
				return nil, e
			}
			if _, ok := m[k]; ok {
				return nil, p.fail("duplicate hash key")
			}
			m[k] = v
			p.skipNL()
			if p.t.kind == "}" {
				break
			}
			if p.t.kind != "," {
				return nil, p.fail("expected comma or }")
			}
			p.advance()
			p.skipNL()
		}
		p.advance()
		return m, p.err
	}
	return nil, p.fail("expected literal")
}

// key consumes a hash key followed by : or =>.
func (p *parser) key() (string, error) {
	if p.t.kind == ":" {
		p.advance()
		if p.t.kind != "word" {
			return "", p.fail("expected symbol key")
		}
		k := p.t.val
		p.advance()
		if p.t.kind != "=>" {
			return "", p.fail("expected =>")
		}
		p.advance()
		return k, p.err
	}
	if p.t.kind != "word" && p.t.kind != "str" {
		return "", p.fail("expected literal key")
	}
	k := p.t.val
	bare := p.t.kind == "word"
	p.advance()
	if p.t.kind != ":" && p.t.kind != "=>" {
		return "", p.fail("expected : or =>")
	}
	if p.t.kind == "=>" && bare {
		return "", p.fail("bare hash key is executable")
	}
	p.advance()
	return k, p.err
}
func Parse(source []byte) (Document, error) {
	return parse(source, false)
}

// ParseGitHub parses the literal companion manifest. It intentionally does not
// accept native Bundle directives, and ordinary Parse does not accept github.
func ParseGitHub(source []byte) (Document, error) {
	return parse(source, true)
}

func parse(source []byte, github bool) (Document, error) {
	if len(source) > 16<<20 {
		return Document{}, fmt.Errorf("manifest exceeds 16 MiB")
	}
	if !utf8.Valid(source) {
		return Document{}, fmt.Errorf("manifest is not UTF-8")
	}
	d := Document{Source: bytes.Clone(source)}
	p := parser{l: lexer{s: source, line: 1}}
	p.advance()
	seen := map[model.ID]map[string]any{}
	for {
		p.skipNL()
		if p.err != nil {
			return Document{}, p.err
		}
		if p.t.kind == "eof" {
			break
		}
		start, line := p.t.start, p.t.line
		if p.t.kind != "word" {
			return Document{}, p.fail("expected Bundle directive")
		}
		name := p.t.val
		kind, ok := kinds[name]
		allowedOptions := options[name]
		if github {
			kind, ok = "github", name == "github"
			allowedOptions = keys("version,asset,bin,sha256,checksums")
		}
		if !ok {
			return Document{}, p.fail("unsupported directive " + name)
		}
		p.advance()
		paren := p.t.kind == "("
		if paren {
			p.advance()
			p.skipNL()
		}
		if p.t.kind != "str" {
			return Document{}, p.fail("expected literal package name")
		}
		id := model.ID{Kind: kind, Name: p.t.val}
		if name == "mas" {
			if id.Name == "" || strings.ContainsAny(id.Name, "\r\n\x00") {
				return Document{}, p.fail("invalid App Store name")
			}
		} else if !validName(id.Name) {
			return Document{}, p.fail("invalid package name")
		}
		if github {
			id.Name = strings.ToLower(id.Name)
		} else {
			id = normalize(id)
		}
		if id.Name == "" {
			return Document{}, p.fail("invalid normalized package name")
		}
		end := p.t.end
		p.advance()
		opts := map[string]any{}
		for p.t.kind == "," {
			p.advance()
			p.skipNL()
			if paren && p.t.kind == ")" {
				break
			}
			if name == "tap" && p.t.kind == "str" && len(opts) == 0 {
				if p.t.val == "" || strings.ContainsAny(p.t.val, "\r\n\x00") {
					return Document{}, p.fail("invalid tap URL")
				}
				opts["url"] = p.t.val
				end = p.t.end
				p.advance()
				continue
			}
			k, e := p.key()
			if e != nil {
				return Document{}, e
			}
			if !allowedOptions[k] {
				return Document{}, p.fail("unsupported option " + k + " for " + name)
			}
			if _, ok := opts[k]; ok {
				return Document{}, p.fail("duplicate option " + k)
			}
			p.skipNL()
			v, e := p.value(0)
			if e != nil {
				return Document{}, e
			}
			opts[k] = v
			end = p.t.start
			// Exclude whitespace and comments following the final token.
			end = p.lastEnd
		}
		if paren {
			p.skipNL()
			if p.t.kind != ")" {
				return Document{}, p.fail("expected )")
			}
			end = p.t.end
			p.advance()
		}
		if p.err != nil {
			return Document{}, p.err
		}
		if p.t.kind != "\n" && p.t.kind != "eof" {
			return Document{}, p.fail("unexpected syntax after declaration")
		}
		if name == "mas" {
			n, ok := opts["id"].(int64)
			if !ok || n <= 0 {
				return Document{}, fmt.Errorf("line %d: mas requires a positive integer id", line)
			}
			id.Name = strconv.FormatInt(n, 10)
		}
		if !github {
			canonical, canonicalErr := model.Canonical(id)
			if canonicalErr != nil {
				return Document{}, fmt.Errorf("line %d: %w", line, canonicalErr)
			}
			id = canonical
		}
		if trusted, ok := opts["trusted"]; ok {
			if _, valid := trusted.(bool); !valid {
				return Document{}, fmt.Errorf("line %d: trusted must be a boolean", line)
			}
		}
		if old, ok := seen[id]; ok && (github || !reflect.DeepEqual(old, opts)) {
			return Document{}, fmt.Errorf("line %d: conflicting declarations for %s %s", line, kind, id.Name)
		}
		seen[id] = opts
		d.Entries = append(d.Entries, Entry{ID: id, Line: line, Start: start, End: end, Options: opts})
	}
	return d, nil
}

type symbol string

func validName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._+@/-", c)) {
			return false
		}
	}
	return true
}
func Load(path string) (Document, error) { return load(path, false) }

func LoadGitHub(path string) (Document, error) { return load(path, true) }

func load(path string, github bool) (Document, error) {
	f, e := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if e != nil {
		return Document{}, e
	}
	defer f.Close()
	return readFile(f, github)
}

// ReadFile parses a manifest from an already-open, scope-checked file.
func ReadFile(f *os.File) (Document, error) { return readFile(f, false) }

func readFile(f *os.File, github bool) (Document, error) {
	st, e := f.Stat()
	if e != nil {
		return Document{}, e
	}
	if !st.Mode().IsRegular() {
		return Document{}, fmt.Errorf("manifest is not a regular file")
	}
	if st.Size() > 16<<20 {
		return Document{}, fmt.Errorf("manifest exceeds 16 MiB")
	}
	b, e := io.ReadAll(io.LimitReader(f, (16<<20)+1))
	if e != nil {
		return Document{}, e
	}
	return parse(b, github)
}

// normalize mirrors Bundle's case and tap-prefix normalization while retaining
// non-core qualifiers so distinct third-party roots remain distinct.
func normalize(id model.ID) model.ID {
	if n, err := model.Canonical(id); err == nil {
		return n
	}
	return id
}

func directive(k model.Kind) (string, bool) {
	for name, kind := range kinds {
		if kind == k {
			return name, true
		}
	}
	return "", false
}
func (d Document) Add(id model.ID) ([]byte, error) { return d.add(id, false) }

// AddTrusted records an existing, positively observed native trust grant.
func (d Document) AddTrusted(id model.ID) ([]byte, error) { return d.add(id, true) }

func (d Document) add(id model.ID, trusted bool) ([]byte, error) {
	id = normalize(id)
	name, ok := directive(id.Kind)
	if !ok || !validName(id.Name) || !model.IsCanonical(id) {
		return nil, fmt.Errorf("invalid manifest ID %v", id)
	}
	if trusted && id.Kind != model.Tap && ((id.Kind != model.Formula && id.Kind != model.Cask) || !strings.Contains(id.Name, "/")) {
		return nil, fmt.Errorf("trust requires a third-party package or tap")
	}
	for _, e := range d.Entries {
		if e.ID == id {
			return bytes.Clone(d.Source), nil
		}
	}
	nl := "\n"
	if bytes.Contains(d.Source, []byte("\r\n")) {
		nl = "\r\n"
	}
	out := bytes.Clone(d.Source)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, nl...)
	}
	if id.Kind == "mas" {
		n, err := strconv.ParseInt(id.Name, 10, 64)
		if err != nil || n <= 0 || strconv.FormatInt(n, 10) != id.Name {
			return nil, fmt.Errorf("invalid App Store ID %q", id.Name)
		}
		out = append(out, []byte(name+" '"+id.Name+"', id: "+id.Name+nl)...)
	} else {
		line := name + " '" + id.Name + "'"
		if trusted {
			line += ", trusted: true"
		}
		out = append(out, []byte(line+nl)...)
	}
	return out, nil
}
func (d Document) Remove(id model.ID) ([]byte, error) {
	id = normalize(id)
	if _, ok := directive(id.Kind); !ok || !validName(id.Name) || !model.IsCanonical(id) {
		return nil, fmt.Errorf("invalid manifest ID %v", id)
	}
	return d.remove(id)
}

// RemoveGitHub removes a companion declaration without rewriting unrelated
// source text. The typed recipe layer validates repository identity.
func (d Document) RemoveGitHub(repo string) ([]byte, error) {
	return d.remove(model.ID{Kind: "github", Name: strings.ToLower(repo)})
}

func (d Document) remove(id model.ID) ([]byte, error) {
	out := bytes.Clone(d.Source)
	// Work backwards so source offsets remain valid.
	for i := len(d.Entries) - 1; i >= 0; i-- {
		e := d.Entries[i]
		if e.ID != id {
			continue
		}
		start, end := e.Start, e.End
		if start < 0 || end < start || end > len(out) {
			return nil, fmt.Errorf("invalid source span")
		}
		lineStart := bytes.LastIndexByte(out[:start], '\n') + 1
		lineEnd := len(out)
		if n := bytes.IndexByte(out[end:], '\n'); n >= 0 {
			lineEnd = end + n + 1
		}
		// Comments within a multiline declaration remain as standalone comments.
		comments := declarationComments(out[start:end])
		if len(comments) > 0 {
			indent := bytes.Clone(out[lineStart:start])
			if len(bytes.TrimSpace(indent)) != 0 {
				return nil, fmt.Errorf("invalid declaration indentation")
			}
			nl := []byte("\n")
			if bytes.Contains(out[start:end], []byte("\r\n")) {
				nl = []byte("\r\n")
			}
			var replacement []byte
			for _, comment := range comments {
				replacement = append(replacement, indent...)
				replacement = append(replacement, comment...)
				replacement = append(replacement, nl...)
			}
			// Keep a trailing inline comment, if present.
			tail := bytes.TrimSpace(out[end:lineEnd])
			if len(tail) == 0 {
				end = lineEnd
			} else {
				replacement = append(replacement, indent...)
				for end < lineEnd && (out[end] == ' ' || out[end] == '\t') {
					end++
				}
			}
			start = lineStart
			out = append(append(append([]byte{}, out[:start]...), replacement...), out[end:]...)
			continue
		}
		if len(bytes.TrimSpace(out[lineStart:start])) == 0 && len(bytes.TrimSpace(out[end:lineEnd])) == 0 {
			start, end = lineStart, lineEnd
		} else if len(bytes.TrimSpace(out[lineStart:start])) == 0 {
			// Retain the indentation and inline comment as a standalone comment.
			for end < lineEnd && (out[end] == ' ' || out[end] == '\t') {
				end++
			}
		}
		out = append(out[:start], out[end:]...)
	}
	return out, nil
}

// declarationComments finds comments outside quoted literals.
func declarationComments(src []byte) [][]byte {
	var comments [][]byte
	var quote byte
	for i := 0; i < len(src); i++ {
		c := src[i]
		if quote != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '#' {
			start := i
			for i < len(src) && src[i] != '\n' && src[i] != '\r' {
				i++
			}
			comments = append(comments, bytes.Clone(src[start:i]))
		}
	}
	return comments
}
