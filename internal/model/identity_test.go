package model

import "testing"

func TestCanonicalAliases(t *testing.T) {
	for _, tc := range []struct{ in, out ID }{{ID{Formula, "Homebrew/homebrew-core/Git"}, ID{Formula, "git"}}, {ID{Cask, "homebrew/cask/Firefox"}, ID{Cask, "firefox"}}, {ID{Tap, "Acme/homebrew-tools"}, ID{Tap, "acme/tools"}}} {
		n, e := Canonical(tc.in)
		if e != nil || n != tc.out || IsCanonical(tc.in) {
			t.Fatalf("%v -> %v (%v)", tc.in, n, e)
		}
	}
}
