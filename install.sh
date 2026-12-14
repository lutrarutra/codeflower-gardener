#!/bin/sh
# Installs codeflower-gardener from its latest GitHub release:
#
#   curl -fsSL https://raw.githubusercontent.com/lutrarutra/codeflower-gardener/main/install.sh | sh
#
# CODEFLOWER_GARDENER_VERSION=v0.1.0 installs that release instead, and
# CODEFLOWER_GARDENER_INSTALL_DIR chooses the folder (default ~/.local/bin).
set -eu

repo=lutrarutra/codeflower-gardener
version=${CODEFLOWER_GARDENER_VERSION:-latest}
directory=${CODEFLOWER_GARDENER_INSTALL_DIR:-$HOME/.local/bin}

fail() {
  echo "codeflower-gardener install: $*" >&2
  exit 1
}

printf '%s\n' \
  "NOTICE: codeflower-gardener runs autonomous AI agents on your GitHub repositories when" \
  "issues, mentions and schedules ask for it, without anyone watching. They may make" \
  "decisions, run commands, push branches and open pull requests. Their use may consume" \
  "substantial model tokens and may incur charges under your provider's plan or API pricing." \
  "" \
  "Sandboxing is intended to limit access, not guarantee safety. Anyone who may trigger the" \
  "gardener can direct the agents; review who that is, the repository's config and the" \
  "network settings, and review every pull request before you merge it." \
  "" \
  "Text an agent reads (issues, comments, files, web pages) can contain instructions that" \
  "take it over (prompt injection). Such an agent can read what its sandbox holds: a Claude" \
  "subscription token, a sign-in made in the agent's own window, or a DeepSeek key. Claude" \
  "Code's and Codex's API keys stay outside the sandbox. Prefer an API key with a spending" \
  "limit; for a Claude subscription, a token from \`claude setup-token\` over a sign-in." \
  "" \
  "You are responsible for your instructions, configuration, supervision, and review of" \
  "agent actions and results. Use of this software is at your own risk. To the extent" \
  "permitted by law, the software is provided as-is, without warranties, and its developers" \
  "disclaim liability for loss, costs, or damages arising from its use." \
  "" \
  "To continue installation, type y and press Enter. Any other response cancels." \
  > /dev/tty || fail "could not show the disclaimer in a terminal"
if ! IFS= read -r answer < /dev/tty; then
  fail "could not read confirmation from a terminal"
fi
[ "$answer" = y ] || fail "installation cancelled"

case $(uname -s) in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) fail "this script supports Linux and macOS (on Windows, use WSL)" ;;
esac
case $(uname -m) in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) fail "no build for $(uname -m)" ;;
esac
# A shell under Rosetta reports x86_64 on Apple silicon; the native build is faster.
if [ "$os" = darwin ] && [ "$arch" = amd64 ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ]; then
  arch=arm64
fi

# landing() prints the URL a link redirects to.
if command -v curl >/dev/null 2>&1; then
  download() { curl -fsSL -o "$2" "$1"; }
  landing() { curl -fsSL -o /dev/null -w '%{url_effective}' "$1"; }
elif command -v wget >/dev/null 2>&1; then
  download() { wget -q -O "$2" "$1"; }
  landing() { wget -q -O /dev/null --server-response "$1" 2>&1 | sed -n 's/^ *[Ll]ocation: *//p' | tail -n 1 | tr -d '\r'; }
else
  fail "needs curl or wget"
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM

# The binaries are named after their release, so "latest" is looked up first:
# github.com redirects it to the release's page, ending in its tag. (GitHub's
# API, which says it too, refuses more than 60 lookups an hour from one address.)
if [ "$version" = latest ]; then
  page=$(landing "https://github.com/$repo/releases/latest") || fail "could not look up the latest release"
  version=${page##*/}
  case $version in
    v[0-9]*) ;;
    *) fail "could not read the latest release's version from $page" ;;
  esac
fi
base="https://github.com/$repo/releases/download/$version"
binary="codeflower-gardener-$version-$os-$arch"

echo "Downloading ${binary}…"
download "$base/$binary" "$work/$binary" || fail "could not download $base/$binary"
download "$base/SHA256SUMS" "$work/SHA256SUMS" || fail "could not download the checksums"

expected=$(awk -v name="$binary" '$2 == name { print $1 }' "$work/SHA256SUMS")
[ -n "$expected" ] || fail "$binary is not in SHA256SUMS"
if command -v sha256sum >/dev/null 2>&1; then
  actual=$(sha256sum "$work/$binary" | awk '{ print $1 }')
else
  actual=$(shasum -a 256 "$work/$binary" | awk '{ print $1 }')
fi
[ "$actual" = "$expected" ] || fail "checksum mismatch for $binary"

mkdir -p "$directory"
chmod 755 "$work/$binary"
# Replaced in one step, so a running gardener keeps its file.
mv -f "$work/$binary" "$directory/codeflower-gardener"

echo "Installed $("$directory/codeflower-gardener" --version) in $directory"

case ":$PATH:" in
  *":$directory:"*) ;;
  *)
    echo
    echo "$directory is not on your PATH. Add it, then open a new terminal:"
    # The hint is printed, so its ~ stays as it is.
    # shellcheck disable=SC2088
    case $(basename "${SHELL:-}") in
      zsh) rc='~/.zshrc' ;;
      bash) rc='~/.bashrc' ;;
      *) rc='~/.profile' ;;
    esac
    echo "  echo 'export PATH=\"$directory:\$PATH\"' >> $rc"
    ;;
esac
if ! command -v codeflower >/dev/null 2>&1 && [ ! -x "$directory/codeflower" ]; then
  echo
  echo "The gardener runs its agents with the code flower app, which is not installed:"
  echo "  curl -fsSL https://raw.githubusercontent.com/lutrarutra/codeflower-app/main/install.sh | sh"
fi
echo
echo "Next, in your repository's checkout: codeflower-gardener init"
