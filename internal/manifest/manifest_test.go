package manifest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frmnt/internal/model"
)

func TestParseLiterals(t *testing.T) {
	source := []byte("# generated\r\nbrew 'git' # keep\r\ntap \"vendor/tools\", branch: 'main'\r\n" +
		"cask(\r\n  'visual-studio-code',\r\n  args: { appdir: '/Applications', flag: [true, false, -12, :changed] },\r\n)\r\n" +
		"mas 'Numbers', id: 123\r\nvscode 'publisher.extension'\r\ngo 'example.com/tool'\r\n" +
		"cargo 'ripgrep'\r\nnpm '@scope/tool'\r\nuv 'ruff'\r\nkrew 'ctx'\r\ntrust 'vendor/tools'\r\n" +
		"brew 'vendor/tools/foo', :link => false\r\n")
	d, e := Parse(source)
	if e != nil {
		t.Fatal(e)
	}
	if len(d.Entries) != 12 {
		t.Fatalf("%d entries", len(d.Entries))
	}
	for _, entry := range d.Entries {
		if entry.Start >= entry.End || entry.End > len(source) {
			t.Fatalf("bad span %+v", entry)
		}
	}
	if d.Entries[0].ID != (model.ID{Kind: model.Formula, Name: "git"}) {
		t.Fatal(d.Entries[0])
	}
	if d.Entries[2].Line != 4 {
		t.Fatal(d.Entries[2].Line)
	}
	if d.Entries[10].ID.Kind != "trust" {
		t.Fatal(d.Entries[10])
	}
}
func TestRejected(t *testing.T) {
	for _, s := range []string{
		"system 'touch /tmp/bad'", "brew \"#{system('bad')}\"", "brew ENV['NAME']",
		"brew 'foo' if true", "brew 'foo', unknown: true", "brew 'foo', args: ENV",
		"brew 'foo', args: [true", "brew 'foo'\nbrew 'foo', link: true",
		"brew 'foo'; system('bad')", "brew 'foo', link: true, link: false",
		"brew 'foo', args: {a: 1, a: 2}", "brew 'unterminated", "brew 'foo', args: " + strings.Repeat("[", 40),
	} {
		if _, e := Parse([]byte(s)); e == nil {
			t.Errorf("accepted %q", s)
		}
	}
}
func TestEdits(t *testing.T) {
	src := []byte("# heading\r\n  brew 'git' # keep git note\r\nbrew 'jq'\r\nbrew \"jq\"\r\n# tail\r\n")
	d, e := Parse(src)
	if e != nil {
		t.Fatal(e)
	}
	git := model.ID{Kind: model.Formula, Name: "git"}
	got, e := d.Remove(git)
	if e != nil {
		t.Fatal(e)
	}
	want := []byte("# heading\r\n  # keep git note\r\nbrew 'jq'\r\nbrew \"jq\"\r\n# tail\r\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
	d, e = Parse(got)
	if e != nil {
		t.Fatal(e)
	}
	jq := model.ID{Kind: model.Formula, Name: "jq"}
	got, e = d.Remove(jq)
	if e != nil {
		t.Fatal(e)
	}
	if string(got) != "# heading\r\n  # keep git note\r\n# tail\r\n" {
		t.Fatalf("%q", got)
	}
	d, e = Parse(got)
	if e != nil {
		t.Fatal(e)
	}
	got, e = d.Add(git)
	if e != nil {
		t.Fatal(e)
	}
	d, e = Parse(got)
	if e != nil {
		t.Fatal(e)
	}
	again, e := d.Add(git)
	if e != nil || !bytes.Equal(got, again) {
		t.Fatal("add not idempotent")
	}
	if !bytes.HasSuffix(got, []byte("brew 'git'\r\n")) {
		t.Fatalf("%q", got)
	}
	again, e = d.Remove(jq)
	if e != nil || !bytes.Equal(got, again) {
		t.Fatal("remove not idempotent")
	}
	if _, e = d.Add(model.ID{Kind: model.Formula, Name: "x'\nsystem"}); e == nil {
		t.Fatal("unsafe name")
	}
}
func TestWrite(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "actual")
	link := filepath.Join(dir, "Brewfile")
	if e := os.WriteFile(target, []byte("old"), 0640); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink("actual", link); e != nil {
		t.Fatal(e)
	}
	if e := Write(link, []byte("stale"), []byte("new")); e == nil {
		t.Fatal("stale accepted")
	}
	if e := Write(link, []byte("old"), []byte("new")); e != nil {
		t.Fatal(e)
	}
	if dest, e := os.Readlink(link); e != nil || dest != "actual" {
		t.Fatalf("link %q %v", dest, e)
	}
	info, e := os.Stat(target)
	if e != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("mode %v %v", info, e)
	}
	b, e := os.ReadFile(link)
	if e != nil || string(b) != "new" {
		t.Fatalf("%q %v", b, e)
	}
	if e := Write(link, []byte("old"), []byte("other")); e == nil {
		t.Fatal("stale accepted")
	}
	broken := filepath.Join(dir, "broken")
	if e := os.Symlink("missing", broken); e != nil {
		t.Fatal(e)
	}
	if e := Write(broken, nil, []byte("new")); e == nil {
		t.Fatal("broken link overwritten")
	}
	fresh := filepath.Join(dir, "fresh")
	if e := Write(fresh, nil, []byte("new")); e != nil {
		t.Fatal(e)
	}
	if e := Write(fresh, nil, []byte("other")); e == nil {
		t.Fatal("creation overwrote file")
	}
	if e := Write(filepath.Join(dir, "missing"), []byte{}, []byte("x")); e == nil {
		t.Fatal("missing accepted")
	}
}

func TestRemoveMultilineComments(t *testing.T) {
	src := []byte("  brew(\n    'git', # keep this note\n    link: false\n  ) # trailing\nbrew 'jq'\n")
	d, e := Parse(src)
	if e != nil {
		t.Fatal(e)
	}
	out, e := d.Remove(model.ID{Kind: model.Formula, Name: "git"})
	if e != nil {
		t.Fatal(e)
	}
	if string(out) != "  # keep this note\n  # trailing\nbrew 'jq'\n" {
		t.Fatalf("%q", out)
	}
}

func TestRealBundleForms(t *testing.T) {
	source := []byte("cask \"indaco/tap/malt\", trusted: true\n" +
		"brew 'homebrew/core/git'\n" +
		"cask 'homebrew/cask/visual-studio-code'\n" +
		"mas 'Xcode 16', id: 123\n" +
		"tap 'acme/tools', 'https://example.org/acme.git', branch: 'main'\n")
	d, err := Parse(source)
	if err != nil {
		t.Fatal(err)
	}
	ids := []model.ID{
		{Kind: model.Cask, Name: "indaco/tap/malt"},
		{Kind: model.Formula, Name: "git"},
		{Kind: model.Cask, Name: "visual-studio-code"},
		{Kind: "mas", Name: "123"},
		{Kind: model.Tap, Name: "acme/tools"},
	}
	for i, id := range ids {
		if d.Entries[i].ID != id {
			t.Fatalf("entry %d: %+v", i, d.Entries[i])
		}
	}
	if d.Entries[0].Options["trusted"] != true || d.Entries[4].Options["url"] != "https://example.org/acme.git" {
		t.Fatal(d.Entries)
	}
	out, err := d.Remove(model.ID{Kind: model.Formula, Name: "homebrew/core/git"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("homebrew/core/git")) || !bytes.Contains(out, []byte("mas 'Xcode 16', id: 123")) {
		t.Fatalf("%q", out)
	}
	out, err = d.Add(model.ID{Kind: "mas", Name: "456"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Parse(out); err != nil {
		t.Fatal(err)
	}
}
func TestRejectExecutableHashKeys(t *testing.T) {
	for _, src := range []string{
		"brew 'git', args => []",
		"brew 'git', args: { foo => [] }",
		"cask 'foo', trusted: 'true'",
		"mas 'Xcode 16'",
		"mas 'Xcode 16', id: '123'",
		"brew 'homebrew/core/'",
	} {
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("accepted %s", src)
		}
	}
	for _, src := range []string{"brew 'git', args: { :foo => [], 'bar' => true }"} {
		if _, err := Parse([]byte(src)); err != nil {
			t.Errorf("%s: %v", src, err)
		}
	}
}

func TestNativeNameNormalization(t *testing.T) {
	src := []byte("tap 'Acme/homebrew-tools'\n" +
		"brew 'Acme/homebrew-tools/Foo'\n" +
		"cask 'Acme/homebrew-tools/Bar'\n" +
		"brew 'Homebrew/homebrew-core/Git'\n" +
		"brew 'Homebrew/homebrew/Jq'\n" +
		"cask 'Homebrew/homebrew-cask/Firefox'\n")
	d, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.ID{
		{Kind: model.Tap, Name: "acme/tools"},
		{Kind: model.Formula, Name: "acme/tools/foo"},
		{Kind: model.Cask, Name: "acme/tools/bar"},
		{Kind: model.Formula, Name: "git"},
		{Kind: model.Formula, Name: "jq"},
		{Kind: model.Cask, Name: "firefox"},
	}
	for i, id := range want {
		if d.Entries[i].ID != id {
			t.Fatalf("%d: got %+v want %+v", i, d.Entries[i].ID, id)
		}
	}
	if !bytes.Equal(d.Source, src) {
		t.Fatal("source changed")
	}
	out, err := d.Add(model.ID{Kind: model.Formula, Name: "ACME/homebrew-tools/FOO"})
	if err != nil || !bytes.Equal(out, src) {
		t.Fatalf("%q %v", out, err)
	}
	if _, err = Parse([]byte("brew 'Git'\nbrew 'homebrew/core/git', link: false\n")); err == nil {
		t.Fatal("missed conflicting normalized entries")
	}
}
func TestLeadingZeroIntegersRejected(t *testing.T) {
	for _, src := range []string{"mas 'Xcode', id: 0123", "brew 'git', args: [-012]", "brew 'git', args: [00]"} {
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("accepted %s", src)
		}
	}
	if _, err := Parse([]byte("brew 'git', args: [0, -1, 123]")); err != nil {
		t.Fatal(err)
	}
}
