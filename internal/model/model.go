// Package model defines the normalized read-only inventory contract shared by backends.
package model

import "context"

// Backend identifies the package manager that owns an inventory.
type Backend string

const (
	Homebrew Backend = "brew"
	Malt     Backend = "malt"
)

type Kind string

const (
	Formula Kind = "formula"
	Cask    Kind = "cask"
	Tap     Kind = "tap"
)

// ID is scoped to a Snapshot's backend and prefix. Name is the canonical package
// name when known, including a non-core tap qualifier when necessary.
type ID struct {
	Kind Kind   `json:"kind"`
	Name string `json:"name"`
}

// Package represents an installation, not an available upstream recipe. Nil
// Requested and Pinned mean the backend could not establish that property.
// DependenciesComplete means all installed runtime dependency edges are known.
// Unknown edges must prevent unsafe garbage collection in later phases.
type Package struct {
	ID                   ID       `json:"id"`
	Versions             []string `json:"versions,omitempty"`
	Dependencies         []ID     `json:"dependencies,omitempty"`
	DependenciesComplete bool     `json:"dependencies_complete"`
	Requested            *bool    `json:"requested,omitempty"`
	Pinned               *bool    `json:"pinned,omitempty"`
}

// Snapshot is a single-backend observation. A successful inventory can be
// incomplete in dependency detail, but must never conceal a failed listing.
// Taps use Package entries. Warnings explain any missing metadata.
type Snapshot struct {
	Backend  Backend   `json:"backend"`
	Prefix   string    `json:"prefix"`
	Packages []Package `json:"packages"`
	Warnings []string  `json:"warnings,omitempty"`
	// Verified indicates independent evidence of inventory and store identity.
	// Typed listings alone never establish it. Individual edges can remain unknown.
	Verified bool `json:"verified"`
	// ImplicitRoots protect package-manager executables needed by enabled ecosystems.
	ImplicitRoots []ID `json:"implicit_roots,omitempty"`
}

// Reader is the read-only backend interface for the first review batch.
type Reader interface {
	Inventory(context.Context) (Snapshot, error)
}

// Command identifies a direct child invocation. Executable must be absolute.
// Env contains explicit overrides, not shell commands. Implementations must
// replace existing values when an override has the same key.
type Command struct {
	Executable string
	Args       []string
	Env        map[string]string
}

type Result struct {
	Stdout []byte
	Stderr []byte
}

// Runner returns an error for non-zero status, cancellation or launch failure.
// The result may contain diagnostics on failure, but never implies success.
type Runner interface {
	Run(context.Context, Command) (Result, error)
}
