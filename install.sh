#!/bin/sh
# Install shell-over-http: download the right binary for this machine from the
# GitHub releases, verify its checksum, and drop it on your PATH.
#
#   curl -fsSL https://raw.githubusercontent.com/eduvhc/shell-over-http/main/install.sh | sh
#
# Options (env vars):
#   SOH_VERSION       version to install (default: latest release)
#   SOH_INSTALL_DIR   install directory (default: /usr/local/bin, else ~/.local/bin)
#
# Or pass a version as the first argument: install.sh v1.0.0
set -eu

REPO="eduvhc/shell-over-http"
BIN="shell-over-http"

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

# --- detect platform ---
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in
  linux)  os=linux ;;
  darwin) os=darwin ;;
  *) die "unsupported OS: $os — Linux and macOS only (on Windows, run it under WSL)" ;;
esac

arch=$(uname -m)
case "$arch" in
  x86_64|amd64)   arch=amd64 ;;
  arm64|aarch64)  arch=arm64 ;;
  *) die "unsupported architecture: $arch" ;;
esac

command -v curl >/dev/null 2>&1 || die "curl is required"

# --- resolve version ---
VERSION="${1:-${SOH_VERSION:-latest}}"
if [ "$VERSION" = latest ]; then
  # Fetch fully first, then parse — piping curl into `grep -m1` makes grep close
  # the pipe early and curl report a spurious write error.
  api=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest") \
    || die "could not reach the GitHub API"
  VERSION=$(printf '%s\n' "$api" | grep '"tag_name"' | head -n1 | cut -d'"' -f4)
  [ -n "$VERSION" ] || die "could not determine the latest version"
fi

asset="${BIN}_${VERSION}_${os}_${arch}"
base="https://github.com/$REPO/releases/download/$VERSION"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

say "Downloading $asset ($VERSION) ..."
curl -fSL -o "$tmp/$asset" "$base/$asset" \
  || die "download failed: $base/$asset"

# --- verify checksum (best effort; warns if no sha256 tool) ---
if curl -fsSL -o "$tmp/SHA256SUMS" "$base/SHA256SUMS" 2>/dev/null; then
  say "Verifying checksum ..."
  line=$(grep " $asset\$" "$tmp/SHA256SUMS" || true)
  [ -n "$line" ] || die "no checksum listed for $asset"
  if command -v sha256sum >/dev/null 2>&1; then
    ( cd "$tmp" && printf '%s\n' "$line" | sha256sum -c - >/dev/null ) \
      || die "checksum verification failed"
  elif command -v shasum >/dev/null 2>&1; then
    ( cd "$tmp" && printf '%s\n' "$line" | shasum -a 256 -c - >/dev/null ) \
      || die "checksum verification failed"
  else
    say "  (no sha256 tool found; skipping verification)"
  fi
fi

chmod +x "$tmp/$asset"

# --- install ---
dir="${SOH_INSTALL_DIR:-/usr/local/bin}"
target_in() { printf '%s/%s' "$1" "$BIN"; }

if mkdir -p "$dir" 2>/dev/null && [ -w "$dir" ]; then
  mv "$tmp/$asset" "$(target_in "$dir")"
elif command -v sudo >/dev/null 2>&1; then
  say "Installing to $dir (needs sudo) ..."
  sudo mkdir -p "$dir" && sudo mv "$tmp/$asset" "$(target_in "$dir")"
else
  dir="$HOME/.local/bin"
  mkdir -p "$dir"
  mv "$tmp/$asset" "$(target_in "$dir")"
fi

target=$(target_in "$dir")
say ""
say "Installed $BIN $VERSION -> $target"
case ":$PATH:" in
  *":$dir:"*) ;;
  *) say "Note: $dir is not on your PATH. Add it, e.g.:"
     say "      export PATH=\"$dir:\$PATH\"" ;;
esac
say "Run it:  $BIN"
