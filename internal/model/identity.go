package model

import (
	"fmt"
	"regexp"
	"strings"
)

var component = regexp.MustCompile(`^[a-z0-9][a-z0-9+_.@-]*$`)
var ecosystem = regexp.MustCompile(`^[A-Za-z0-9_@][A-Za-z0-9+_.@/-]*$`)
var kindName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Canonical normalizes Homebrew/Malt identities used by manifests, inventory,
// protection records and plans. Logical aliases cannot become distinct roots.
func Canonical(id ID) (ID, error) {
	bad := func() (ID, error) { return ID{}, fmt.Errorf("invalid package ID %s %q", id.Kind, id.Name) }
	if !kindName.MatchString(string(id.Kind)) {
		return bad()
	}
	switch id.Kind {
	case Formula, Cask, Tap:
		parts := strings.Split(strings.ToLower(id.Name), "/")
		if id.Kind == Tap {
			if len(parts) != 2 {
				return bad()
			}
			parts[1] = strings.TrimPrefix(parts[1], "homebrew-")
		} else if len(parts) == 3 {
			parts[1] = strings.TrimPrefix(parts[1], "homebrew-")
		} else if len(parts) != 1 {
			return bad()
		}
		for _, p := range parts {
			if !component.MatchString(p) {
				return bad()
			}
		}
		if len(parts) == 3 && ((id.Kind == Formula && ((parts[0] == "homebrew" && (parts[1] == "core" || parts[1] == "homebrew")) || (parts[0] == "linuxbrew" && parts[1] == "core"))) || (id.Kind == Cask && parts[0] == "homebrew" && parts[1] == "cask")) {
			id.Name = parts[2]
		} else {
			id.Name = strings.Join(parts, "/")
		}
	default:
		switch id.Kind {
		case "mas", "vscode", "go", "cargo", "npm", "uv", "krew", "flatpak", "whalebrew", "snap", "trust":
		default:
			return bad()
		}
		if !ecosystem.MatchString(id.Name) {
			return bad()
		}
		for _, p := range strings.Split(id.Name, "/") {
			if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "-") {
				return bad()
			}
		}
	}
	return id, nil
}
func IsCanonical(id ID) bool { n, e := Canonical(id); return e == nil && n == id }
