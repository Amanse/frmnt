package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"frmnt/internal/model"
	"github.com/charmbracelet/x/ansi"
)

func fid(kind model.Kind, name string) model.ID { return model.ID{Kind: kind, Name: name} }

func installedFixture() []PackageChoice {
	return []PackageChoice{
		{ID: fid(model.Formula, "jq"), Installed: true, Version: "1.7.1"},
		{ID: fid(model.Cask, "firefox"), Installed: true, Version: "140.0"},
		{ID: fid(model.Tap, "owner/tools"), Installed: true},
	}
}

func runSearchCmd(cmd tea.Cmd) (packageSearchResultMsg, bool) {
	if cmd == nil {
		return packageSearchResultMsg{}, false
	}
	msg := cmd()
	switch v := msg.(type) {
	case packageSearchResultMsg:
		return v, true
	case tea.BatchMsg:
		for _, c := range v {
			if c == nil {
				continue
			}
			if res, ok := runSearchCmd(c); ok {
				return res, true
			}
		}
	}
	return packageSearchResultMsg{}, false
}

func TestPackageBrowserLocalFilterToggleAndCancel(t *testing.T) {
	m := NewPackages(PackageOptions{Backend: model.Homebrew, Prefix: "/opt/homebrew", Verified: true, Installed: installedFixture()})
	if len(m.visible()) != 3 {
		t.Fatalf("visible: %+v", m.visible())
	}
	for _, key := range []string{"f", "i", "r"} {
		if quit, _ := m.key(key); quit {
			t.Fatal("typing quit browser")
		}
	}
	if got := m.visible(); len(got) != 1 || got[0].ID.Name != "firefox" {
		t.Fatalf("filtered: %+v", got)
	}
	if _, _ = m.key("space"); m.pending[fid(model.Cask, "firefox")] != PackageRemove {
		t.Fatalf("pending: %+v", m.pending)
	}
	if _, _ = m.key("space"); len(m.pending) != 0 {
		t.Fatalf("unselected package remained pending: %+v", m.pending)
	}
	if _, _ = m.key("space"); m.pending[fid(model.Cask, "firefox")] != PackageRemove {
		t.Fatalf("pending: %+v", m.pending)
	}
	if quit, _ := m.key("esc"); !quit {
		t.Fatal("esc did not finish")
	}
	r := m.Result()
	if !r.Cancelled || len(r.Install) != 0 || len(r.Remove) != 0 {
		t.Fatalf("cancelled result leaked selection: %+v", r)
	}
}

func TestPackageBrowserRemoteSearchAndInstalledDedup(t *testing.T) {
	var searches int
	var lastQuery string
	var lastKind model.Kind
	m := NewPackages(PackageOptions{
		Backend:   model.Homebrew,
		Verified:  true,
		Installed: installedFixture(),
		Search: func(_ context.Context, query string, kind model.Kind) ([]PackageChoice, error) {
			searches++
			lastQuery, lastKind = query, kind
			switch query {
			case "jq":
				return []PackageChoice{
					{ID: fid(model.Formula, "gojq")},
					{ID: fid(model.Formula, "jq")},
				}, nil
			case "rip":
				return []PackageChoice{{ID: fid(model.Formula, "ripgrep")}}, nil
			default:
				return nil, nil
			}
		},
	})
	if _, _ = m.key("j"); searches != 0 {
		t.Fatal("search ran without debounce tick")
	}
	m.Update(packageSearchTickMsg{seq: m.searchSeq, query: m.query, kind: m.kind})
	if _, _ = m.key("q"); searches != 0 {
		t.Fatal("typing second character searched immediately")
	}
	// A stale tick/result from the previous query must be ignored.
	_, cmd := m.Update(packageSearchTickMsg{seq: m.searchSeq, query: m.query, kind: m.kind})
	if cmd == nil {
		t.Fatal("search tick did not start search command")
	}
	resultMsg, ok := runSearchCmd(cmd)
	if !ok {
		t.Fatal("search command did not emit packageSearchResultMsg")
	}
	if searches != 1 || lastQuery != "jq" || lastKind != "" {
		t.Fatalf("search call: n=%d query=%q kind=%q", searches, lastQuery, lastKind)
	}
	// Inject a stale result and verify it does not replace current results.
	m.Update(packageSearchResultMsg{seq: m.searchSeq - 1, query: m.query, kind: m.kind, choices: []PackageChoice{{ID: fid(model.Formula, "stale")}}})
	if len(m.remote) != 0 {
		t.Fatalf("stale result accepted: %+v", m.remote)
	}
	m.Update(resultMsg)
	if m.loading || m.searchErr != "" || len(m.remote) != 2 {
		t.Fatalf("remote state: loading=%t err=%q remote=%+v", m.loading, m.searchErr, m.remote)
	}
	visible := m.visible()
	if len(visible) != 2 {
		t.Fatalf("visible dedup: %+v", visible)
	}
	if visible[0].ID.Name != "jq" || !visible[0].Installed || visible[1].ID.Name != "gojq" || visible[1].Installed {
		t.Fatalf("installed dedup/order wrong: %+v", visible)
	}
	// Toggle removal of installed jq and install of remote gojq.
	m.key("space")
	m.key("down")
	m.key("space")
	if m.pending[fid(model.Formula, "jq")] != PackageRemove || m.pending[fid(model.Formula, "gojq")] != PackageInstall {
		t.Fatalf("pending: %+v", m.pending)
	}
	// Search for another package; pending selections must survive.
	m.key("ctrl+u")
	for _, key := range []string{"r", "i", "p"} {
		m.key(key)
	}
	_, cmd = m.Update(packageSearchTickMsg{seq: m.searchSeq, query: m.query, kind: m.kind})
	msg, ok := runSearchCmd(cmd)
	if !ok {
		t.Fatal("second search did not emit packageSearchResultMsg")
	}
	m.Update(msg)
	if len(m.visible()) != 1 || m.visible()[0].ID.Name != "ripgrep" {
		t.Fatalf("ripgrep search: %+v", m.visible())
	}
	m.key("space")
	if m.pending[fid(model.Formula, "ripgrep")] != PackageInstall {
		t.Fatalf("pending after second search: %+v", m.pending)
	}
	plain := ansi.Strip(m.View().Content)
	for _, want := range []string{"Staged", "+2 −1", "gojq", "ripgrep", "jq"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("staged summary missing %q:\n%s", want, plain)
		}
	}
	if quit, _ := m.key("enter"); quit || !m.review {
		t.Fatal("enter did not open review")
	}
	if quit, _ := m.key("enter"); !quit {
		t.Fatal("review confirmation did not finish")
	}
	r := m.Result()
	if r.Cancelled || len(r.Install) != 2 || r.Install[0].Name != "gojq" || r.Install[1].Name != "ripgrep" || len(r.Remove) != 1 || r.Remove[0].Name != "jq" {
		t.Fatalf("result: %+v", r)
	}
}

func TestPackageBrowserKindFilterAndSearchKind(t *testing.T) {
	m := NewPackages(PackageOptions{
		Backend:   model.Homebrew,
		Verified:  true,
		Installed: installedFixture(),
		Search: func(_ context.Context, query string, kind model.Kind) ([]PackageChoice, error) {
			if query != "fire" || kind != model.Cask {
				return nil, nil
			}
			return []PackageChoice{{ID: fid(model.Cask, "firefoxpwa")}}, nil
		},
	})
	if _, _ = m.key("tab"); m.kind != model.Formula {
		t.Fatalf("kind: %q", m.kind)
	}
	if got := m.visible(); len(got) != 1 || got[0].ID.Kind != model.Formula {
		t.Fatalf("formula filter: %+v", got)
	}
	if _, _ = m.key("tab"); m.kind != model.Cask {
		t.Fatalf("kind: %q", m.kind)
	}
	if got := m.visible(); len(got) != 1 || got[0].ID.Kind != model.Cask {
		t.Fatalf("cask filter: %+v", got)
	}
	for _, key := range []string{"f", "i", "r", "e"} {
		m.key(key)
	}
	_, cmd := m.Update(packageSearchTickMsg{seq: m.searchSeq, query: m.query, kind: m.kind})
	if cmd == nil {
		t.Fatal("no search command")
	}
	msg, ok := runSearchCmd(cmd)
	if !ok || msg.err != nil || msg.kind != model.Cask || len(msg.choices) != 1 {
		t.Fatalf("search msg: %+v (ok=%v)", msg, ok)
	}
	if _, _ = m.key("tab"); m.kind != model.Tap {
		t.Fatalf("kind: %q", m.kind)
	}
	if _, _ = m.key("tab"); m.kind != "" {
		t.Fatalf("kind: %q", m.kind)
	}
}

func TestPackageBrowserSearchErrorAndNarrowRender(t *testing.T) {
	m := NewPackages(PackageOptions{
		Backend:   model.Homebrew,
		Prefix:    "/opt/homebrew",
		Verified:  false,
		Notice:    "Inventory verification failed",
		Installed: installedFixture(),
		Search: func(context.Context, string, model.Kind) ([]PackageChoice, error) {
			return nil, errors.New("backend unavailable")
		},
	})
	for _, key := range []string{"j", "q"} {
		m.key(key)
	}
	m.Update(packageSearchTickMsg{seq: m.searchSeq, query: m.query, kind: m.kind})
	_, cmd := m.Update(packageSearchTickMsg{seq: m.searchSeq, query: m.query, kind: m.kind})
	if cmd == nil {
		t.Fatal("no search command")
	}
	msg, ok := runSearchCmd(cmd)
	if !ok {
		t.Fatal("expected search error message")
	}
	m.Update(msg)
	if m.searchErr != "backend unavailable" {
		t.Fatalf("search err: %q", m.searchErr)
	}
	m.width, m.height = 20, 12
	for _, line := range strings.Split(m.View().Content, "\n") {
		if ansi.StringWidth(line) > 20 {
			t.Fatalf("line wraps (%d): %q", ansi.StringWidth(line), line)
		}
	}
	plain := ansi.Strip(m.View().Content)
	if !strings.Contains(plain, "Search failed") || !strings.Contains(plain, "Inventory") {
		t.Fatalf("error/notice missing: %q", plain)
	}
}

func TestPackageBrowserInitAndEmptyResults(t *testing.T) {
	m := NewPackages(PackageOptions{Query: "jq", Search: func(context.Context, string, model.Kind) ([]PackageChoice, error) { return nil, nil }})
	if m.Init() == nil {
		t.Fatal("initial query did not schedule search")
	}
	noSearch := NewPackages(PackageOptions{Query: "jq"})
	if noSearch.Init() != nil {
		t.Fatal("nil search scheduled work")
	}
	// Enter with no pending items returns a non-cancelled empty selection.
	m.key("enter")
	r := m.Result()
	if r.Cancelled || len(r.Install) != 0 || len(r.Remove) != 0 {
		t.Fatalf("empty selection: %+v", r)
	}
	if m.View().Content != "" {
		t.Fatalf("finished view not empty: %q", m.View().Content)
	}
}

func TestPackageBrowserRemoteInstalledMarked(t *testing.T) {
	m := NewPackages(PackageOptions{
		Verified:  true,
		Installed: []PackageChoice{{ID: fid(model.Formula, "jq"), Installed: true, Version: "1.7"}},
	})
	normalized := m.normalizeRemote([]PackageChoice{
		{ID: fid(model.Formula, "jq")},
		{ID: fid(model.Formula, "jq-lsp")},
		{ID: fid(model.Formula, "jq")}, // duplicate
		{ID: fid(model.Formula, "Bad Name")},
	})
	if len(normalized) != 2 || !normalized[0].Installed || normalized[0].Version != "1.7" || normalized[1].Installed {
		t.Fatalf("normalized: %+v", normalized)
	}
}

func TestPackageBrowserCancelsSupersededAndExitedSearch(t *testing.T) {
	for _, event := range []string{"x", "esc", "ctrl+c"} {
		t.Run(event, func(t *testing.T) {
			started, cancelled := make(chan struct{}), make(chan struct{})
			m := NewPackages(PackageOptions{Query: "one", Search: func(ctx context.Context, _ string, _ model.Kind) ([]PackageChoice, error) {
				close(started)
				<-ctx.Done()
				close(cancelled)
				return nil, ctx.Err()
			}})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m.ctx = ctx
			_, cmd := m.Update(packageSearchTickMsg{seq: m.searchSeq, query: m.query, kind: m.kind})
			done := make(chan struct{})
			go func() { defer close(done); runSearchCmd(cmd) }()
			defer func() { cancel(); <-done }()
			<-started
			m.key(event)
			select {
			case <-cancelled:
			case <-time.After(time.Second):
				t.Fatal("native search was not cancelled")
			}
		})
	}
}

func TestPackageBrowserReviewCanInspectHiddenSelections(t *testing.T) {
	m := NewPackages(PackageOptions{Installed: installedFixture()})
	m.width, m.height = 36, 7
	for _, choice := range m.installed {
		m.pending[choice.ID] = PackageRemove
	}
	if quit, _ := m.key("enter"); quit || !m.review || !m.Result().Cancelled {
		t.Fatal("pending selection escaped before confirmation")
	}
	m.key("end")
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "firefox") || !strings.Contains(view, "of 3 selected") {
		t.Fatalf("selected last item is not visible: %q", view)
	}
	m.key("esc")
	if m.review || m.done || len(m.pending) != 3 {
		t.Fatal("editing discarded selections")
	}
	m.key("enter")
	if quit, _ := m.key("enter"); !quit || m.Result().Cancelled || len(m.Result().Remove) != 3 {
		t.Fatal("confirmed selections did not return")
	}
}
