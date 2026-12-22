package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"frmnt/internal/config"
	"frmnt/internal/githubrelease"
	"frmnt/internal/model"
	"frmnt/internal/releaseengine"
	"frmnt/internal/releasestore/archive"
	"frmnt/internal/tui"
)

func releaseTemplate(name, tag string) string {
	if tag != "" && strings.Count(name, tag) == 1 {
		return strings.Replace(name, tag, "{tag}", 1)
	}
	version := strings.TrimPrefix(tag, "v")
	if version != "" && strings.Count(name, version) == 1 {
		return strings.Replace(name, version, "{version}", 1)
	}
	return name
}

func (a App) chooseReleaseValue(ctx context.Context, title string, names []string) (string, error) {
	if len(names) == 0 {
		return "", errors.New("no release choices available")
	}
	if len(names) == 1 {
		return names[0], nil
	}
	choices := make([]tui.ProviderChoice, 0, len(names))
	for _, name := range names {
		choices = append(choices, tui.ProviderChoice{ID: model.ID{Kind: "github", Name: name}})
	}
	choice, err := tui.SelectProvider(ctx, title, choices, a.In, a.Err)
	if err != nil {
		return "", err
	}
	if choice.Cancelled || choice.ID.Name == "" {
		return "", errors.New("release selection cancelled")
	}
	return choice.ID.Name, nil
}

// guideReleaseRecipe inspects only a verified temporary asset. The selected
// archive member is explicitly declared before any activation occurs.
func (a App) guideReleaseRecipe(ctx context.Context, cfg config.Config, o options, repo string) (githubrelease.Recipe, githubrelease.Resolved, error) {
	if !isTTY(a.In) || !isTTY(a.Err) {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, errors.New("noninteractive GitHub installs require --asset and --bin command=archive/path")
	}
	client, err := a.releaseClient(cfg, o)
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	candidates, err := client.Candidates(ctx, repo, o.GitHubTag)
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	names := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		names = append(names, candidate.Name)
	}
	name, err := a.chooseReleaseValue(ctx, "GitHub release asset", names)
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	var tag string
	for _, candidate := range candidates {
		if candidate.Name == name {
			tag = candidate.Tag
			break
		}
	}
	version := o.GitHubTag
	if version == "" {
		version = "latest"
	}
	probe := githubrelease.Recipe{Repo: repo, Version: version, Asset: name, Bins: map[string]string{"probe": "probe"}, SHA256: o.GitHubSHA256, Checksums: o.GitHubChecksums}
	resolved, err := client.Resolve(ctx, probe)
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	if resolved.Tag != tag {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, errors.New("latest release changed during selection; retry")
	}
	working, err := os.MkdirTemp("", "frmnt-release-picker-*")
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	defer os.RemoveAll(working)
	f, err := os.CreateTemp(working, "asset-*")
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	defer f.Close()
	if err = client.Download(ctx, resolved, f); err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	payload := filepath.Join(working, "payload")
	if err = os.Mkdir(payload, 0700); err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	members, err := archive.InspectExecutables(f, name, payload)
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	member, err := a.chooseReleaseValue(ctx, "executable to export", members)
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	command := filepath.Base(member)
	// Raw assets frequently include platform and version suffixes. Export the
	// repo basename for that case, while archive members use their real names.
	if member == name {
		command = filepath.Base(repo)
	}
	asset, bin := name, member
	if version == "latest" {
		asset = releaseTemplate(name, tag)
		if member == name {
			bin = "{asset}"
		} else {
			bin = releaseTemplate(member, tag)
		}
	}
	recipe := githubrelease.Recipe{Repo: repo, Version: version, Asset: asset, Bins: map[string]string{command: bin}, SHA256: o.GitHubSHA256, Checksums: o.GitHubChecksums}
	recipe, err = recipe.Normalized()
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	fmt.Fprintf(a.Err, "Selected %s from %s %s (%s).\n", command, repo, tag, name)
	resolved.RecipeFingerprint, err = recipe.Fingerprint()
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	resolved.Bins, err = recipe.ResolvedBins(tag)
	if err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	if err = resolved.Matches(recipe); err != nil {
		return githubrelease.Recipe{}, githubrelease.Resolved{}, err
	}
	return recipe, resolved, nil
}

// Reuse the exact asset the user inspected. The normal downloader still
// checks the repository, release, asset and digest again before staging.
type guidedReleaseResolver struct {
	delegate releaseengine.Resolver
	resolved githubrelease.Resolved
}

func (r guidedReleaseResolver) Resolve(ctx context.Context, recipe githubrelease.Recipe) (githubrelease.Resolved, error) {
	if recipe.Repo == r.resolved.Repo {
		if err := r.resolved.Matches(recipe); err != nil {
			return githubrelease.Resolved{}, err
		}
		return r.resolved, nil
	}
	return r.delegate.Resolve(ctx, recipe)
}
func (r guidedReleaseResolver) Download(ctx context.Context, resolved githubrelease.Resolved, out io.Writer) error {
	return r.delegate.Download(ctx, resolved, out)
}
