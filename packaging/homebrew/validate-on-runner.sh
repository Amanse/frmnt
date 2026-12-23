#!/bin/bash
# Validate actual Homebrew operations on a disposable GitHub-hosted Mac.
set -euo pipefail

if [[ "${GITHUB_ACTIONS:-}" != true || "${RUNNER_ENVIRONMENT:-}" != github-hosted || "$(uname -s)" != Darwin || "$(uname -m)" != arm64 ]]; then
  printf '%s\n' 'Homebrew mutation validation requires a disposable GitHub-hosted arm64 macOS runner.' >&2
  exit 1
fi
if [[ $# -ne 2 || ! -f "$1" || ! -f "$2" ]]; then
  printf '%s\n' 'usage: validate-on-runner.sh PREVIOUS_FORMULA NEXT_FORMULA' >&2
  exit 1
fi
previous=$(/bin/cat "$1")
next=$(/bin/cat "$2")
old_version=$(printf '%s\n' "$previous" | sed -n 's|^  url "https://github\.com/Amanse/frmnt/releases/download/v\([0-9.]*\)/frmnt_[0-9.]*_darwin_arm64\.tar\.gz"$|\1|p')
new_version=$(printf '%s\n' "$next" | sed -n 's|^  url "https://github\.com/Amanse/frmnt/releases/download/v\([0-9.]*\)/frmnt_[0-9.]*_darwin_arm64\.tar\.gz"$|\1|p')
[[ "$old_version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ && "$new_version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]

brew=/opt/homebrew/bin/brew
[[ -x "$brew" ]]
export HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 HOMEBREW_NO_AUTOREMOVE=1 HOMEBREW_NO_ANALYTICS=1 NO_COLOR=1
fixture=$(mktemp -d "$RUNNER_TEMP/frmnt-brew-validation.XXXXXX")
export XDG_DATA_HOME="$fixture/data" XDG_CONFIG_HOME="$fixture/config" XDG_STATE_HOME="$fixture/state"
mkdir -p "$XDG_DATA_HOME/frmnt/shims" "$XDG_CONFIG_HOME/frmnt" "$XDG_STATE_HOME/frmnt"
printf 'brew "fixture"\n' > "$XDG_DATA_HOME/frmnt/Brewfile"
printf 'fixture: config\n' > "$XDG_CONFIG_HOME/frmnt/config.yml"
printf 'fixture state\n' > "$XDG_STATE_HOME/frmnt/state"
printf 'fixture independent shim\n' > "$XDG_DATA_HOME/frmnt/shims/malt"
manifest_snapshot() {
  # Ignore Homebrew's own XDG trust/config files. Observe the frmnt roots only.
  find "$XDG_DATA_HOME/frmnt" "$XDG_CONFIG_HOME/frmnt" "$XDG_STATE_HOME/frmnt" -type f -print0 | xargs -0 /usr/bin/shasum -a 256 | sort
}
manifest_snapshot > "$fixture/before"

# Use a new local tap on the VM instead of modifying a real published tap.
if "$brew" tap | grep -qi '^amanse/frmnt$'; then
  printf '%s\n' 'Unexpected existing frmnt tap in validation runner.' >&2
  exit 1
fi
repo="$fixture/homebrew-frmnt"
mkdir -p "$repo/Formula"
printf '%s\n' "$previous" > "$repo/Formula/frmnt.rb"
git -C "$repo" init -b main
git -C "$repo" add Formula/frmnt.rb
git -C "$repo" -c user.name='frmnt validation' -c user.email='validation@localhost' commit -m 'Previous formula fixture'
"$brew" tap Amanse/frmnt "$repo"
if "$brew" command trust >/dev/null 2>&1; then
  "$brew" trust --formula Amanse/frmnt/frmnt
fi
if "$brew" list --formula frmnt >/dev/null 2>&1; then
  printf '%s\n' 'Unexpected existing frmnt installation in validation runner.' >&2
  exit 1
fi

"$brew" install --formula Amanse/frmnt/frmnt
"$brew" test --formula Amanse/frmnt/frmnt
[[ "$("$("$brew" --prefix Amanse/frmnt/frmnt)/bin/frmnt" version)" = "frmnt $old_version" ]]

# Upgrade the tap fixture to the independently verified candidate.
tap_path=$("$brew" --repository Amanse/frmnt)
printf '%s\n' "$next" > "$tap_path/Formula/frmnt.rb"
"$brew" audit --strict --formula Amanse/frmnt/frmnt
if [[ "$old_version" != "$new_version" ]]; then
  "$brew" upgrade --formula Amanse/frmnt/frmnt
fi
"$brew" test --formula Amanse/frmnt/frmnt
[[ "$("$("$brew" --prefix Amanse/frmnt/frmnt)/bin/frmnt" version)" = "frmnt $new_version" ]]

"$brew" uninstall --formula Amanse/frmnt/frmnt
# Native uninstall can revoke item-specific trust. Reapply only the fixture formula.
if "$brew" command trust >/dev/null 2>&1; then
  "$brew" trust --formula Amanse/frmnt/frmnt
fi
"$brew" install --formula Amanse/frmnt/frmnt
"$brew" test --formula Amanse/frmnt/frmnt
[[ "$("$("$brew" --prefix Amanse/frmnt/frmnt)/bin/frmnt" version)" = "frmnt $new_version" ]]
manifest_snapshot > "$fixture/after"
diff -u "$fixture/before" "$fixture/after"
printf 'Verified Homebrew lifecycle %s -> %s and unchanged frmnt package state.\n' "$old_version" "$new_version"
