#!/bin/sh
# Nodovi agent installer for macOS and Linux.
#
#   curl -fsSL https://nodovi.com/install.sh | sh
#
# Downloads the latest release for this OS/CPU, verifies its SHA-256 checksum,
# and installs `nodovi` to /usr/local/bin (if writable) or ~/.local/bin.
# Environment overrides: NODOVI_INSTALL_DIR, NODOVI_DOWNLOAD_BASE.
set -eu

BASE="${NODOVI_DOWNLOAD_BASE:-https://github.com/stark-shark/nodovi-agent/releases/latest/download}"

say() { printf '%s\n' "$*"; }
fail() { printf 'nodovi install: %s\n' "$*" >&2; exit 1; }

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) fail "unsupported OS $(uname -s). On Windows, use install.ps1." ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) fail "unsupported CPU $(uname -m)" ;;
esac

if command -v curl >/dev/null 2>&1; then
  fetch() { curl -fsSL --proto '=https,http' -o "$2" "$1"; }
elif command -v wget >/dev/null 2>&1; then
  fetch() { wget -q -O "$2" "$1"; }
else
  fail "curl or wget is required"
fi
if command -v sha256sum >/dev/null 2>&1; then
  sha() { sha256sum "$1" | cut -d' ' -f1; }
elif command -v shasum >/dev/null 2>&1; then
  sha() { shasum -a 256 "$1" | cut -d' ' -f1; }
else
  fail "sha256sum or shasum is required to verify the download"
fi

name="nodovi_${os}_${arch}.tar.gz"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT INT TERM

say "Downloading Nodovi agent for $os/$arch…"
fetch "$BASE/$name" "$tmp/$name" || fail "download failed: $BASE/$name"
fetch "$BASE/checksums.txt" "$tmp/checksums.txt" || fail "download failed: $BASE/checksums.txt"

want="$(grep " $name\$" "$tmp/checksums.txt" | cut -d' ' -f1)"
[ -n "$want" ] || fail "no checksum listed for $name"
got="$(sha "$tmp/$name")"
[ "$want" = "$got" ] || fail "checksum mismatch for $name (expected $want, got $got). Not installing."

mkdir "$tmp/x"
tar -xzf "$tmp/$name" -C "$tmp/x" || fail "could not extract archive"
[ -f "$tmp/x/nodovi" ] || fail "archive did not contain the nodovi binary"

dir="${NODOVI_INSTALL_DIR:-}"
if [ -z "$dir" ]; then
  if [ -w /usr/local/bin ]; then dir=/usr/local/bin; else dir="$HOME/.local/bin"; fi
fi
mkdir -p "$dir"
install -m 0755 "$tmp/x/nodovi" "$dir/nodovi" 2>/dev/null || { cp "$tmp/x/nodovi" "$dir/nodovi" && chmod 0755 "$dir/nodovi"; }

say ""
say "Installed $("$dir/nodovi" version 2>/dev/null || echo nodovi) to $dir/nodovi"
case ":$PATH:" in
  *":$dir:"*) ;;
  *) say "Add it to your PATH:  export PATH=\"$dir:\$PATH\"" ;;
esac
say ""
say "Next:"
say "  nodovi up                   connect this machine (shows a code to approve)"
say "  nodovi service install      keep it running in the background"
