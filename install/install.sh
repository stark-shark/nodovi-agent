#!/bin/sh
# Nodovi agent installer for macOS and Linux.
#
#   curl -fsSL https://nodovi.com/install.sh | sh
#
# Downloads the latest release for this OS/CPU, verifies its SHA-256 checksum,
# and installs `nodovi` to /usr/local/bin (if writable) or ~/.local/bin.
#
# It also installs llama.cpp's llama-server (the official ggml-org release
# build for this machine, checksum-verified) so the agent can run your models
# itself. Skipped when llama-server is already on your PATH.
#
# Environment overrides: NODOVI_INSTALL_DIR, NODOVI_DOWNLOAD_BASE,
#   NODOVI_SKIP_LLAMA=1 (don't install llama.cpp),
#   NODOVI_LLAMA_VARIANT=cpu|vulkan|cuda, NODOVI_LLAMA_TAG=<release tag>.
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
# ---- llama.cpp -----------------------------------------------------------------

case "$os" in
  darwin) data="$HOME/Library/Application Support/nodovi" ;;
  *) data="${XDG_CONFIG_HOME:-$HOME/.config}/nodovi" ;;
esac
llama_ok=""

install_llama() {
  LREPO="https://github.com/ggml-org/llama.cpp"
  tag="${NODOVI_LLAMA_TAG:-}"
  if [ -n "$tag" ]; then
    tags="$tag"
  else
    # Builds are tagged b<number>; GitHub's "latest" release isn't always one
    # of them. Try the newest few (a new build uploads its files over a few minutes).
    tags="$(curl -fsSL "https://api.github.com/repos/ggml-org/llama.cpp/releases?per_page=20" 2>/dev/null | tr ',' '\n' | sed -n 's/.*"tag_name": *"\(b[0-9][0-9]*\)".*/\1/p' | head -n 5)"
  fi
  [ -n "$tags" ] || { say "Couldn't find a llama.cpp release."; return 1; }

  variant="${NODOVI_LLAMA_VARIANT:-}"
  if [ -z "$variant" ]; then
    if [ "$os" = darwin ]; then variant=metal
    elif command -v nvidia-smi >/dev/null 2>&1 && [ "$arch" = amd64 ]; then variant=cuda
    elif [ -e /dev/dri ] && { ldconfig -p 2>/dev/null | grep -q libvulkan; }; then variant=vulkan
    else variant=cpu; fi
  fi
  la=x64; [ "$arch" = arm64 ] && la=arm64
  found=""
  for tag in $tags; do
  extra=""
  case "$os/$variant" in
    darwin/*) asset="llama-$tag-bin-macos-$la.tar.gz" ;;
    linux/cuda) asset="llama-$tag-bin-ubuntu-cuda-12.8-x64.tar.gz"; extra="cudart-llama-$tag-bin-ubuntu-cuda-12.8-x64.tar.gz" ;;
    linux/vulkan) asset="llama-$tag-bin-ubuntu-vulkan-$la.tar.gz" ;;
    *) asset="llama-$tag-bin-ubuntu-$la.tar.gz" ;;
  esac

  # Checksums come from GitHub's release metadata (sha256 digest per file).
  fetch "https://api.github.com/repos/ggml-org/llama.cpp/releases/tags/$tag" "$tmp/release.json" || continue
  ok=1
  for f in $asset $extra; do grep -q "\"name\": *\"$f\"" "$tmp/release.json" || ok=""; done
  [ -n "$ok" ] && { found=1; break; }
  done
  [ -n "$found" ] || { say "No recent llama.cpp build has the $variant files for $os/$la."; return 1; }
  digest() { tr ',' '\n' <"$tmp/release.json" | awk -v n="\"$1\"" '$0 ~ "\"name\": *" n {f=1} f && /"digest"/ {gsub(/.*sha256:|".*/, ""); print; exit}'; }

  rm -rf "$tmp/l"; mkdir -p "$tmp/l"
  for f in $asset $extra; do
    say "Downloading llama.cpp $tag ($variant)…"
    fetch "$LREPO/releases/download/$tag/$f" "$tmp/$f" || { say "Download failed: $f"; return 1; }
    want="$(digest "$f")"
    [ -n "$want" ] || { say "No checksum published for $f; not installing it."; return 1; }
    got="$(sha "$tmp/$f")"
    [ "$want" = "$got" ] || { say "Checksum mismatch for $f; not installing it."; return 1; }
    tar -xzf "$tmp/$f" -C "$tmp/l" || { say "Couldn't extract $f"; return 1; }
  done
  srv="$(find "$tmp/l" -type f -name llama-server | head -n 1)"
  [ -n "$srv" ] || { say "The llama.cpp download didn't contain llama-server."; return 1; }
  rm -rf "$data/llama"
  mkdir -p "$data/llama" "$data/models"
  cp -R "$tmp/l/." "$data/llama/"
  find "$data/llama" -type f -name 'llama-*' -exec chmod 0755 {} +
  say "Installed llama.cpp $tag to $data/llama"
  llama_ok=1
}

if [ "${NODOVI_SKIP_LLAMA:-}" = 1 ]; then
  :
else
  say ""
  install_llama || say "Skipped llama.cpp. Install it yourself (https://github.com/ggml-org/llama.cpp) or run this installer again."
  if existing="$(command -v llama-server 2>/dev/null)" && [ -n "$existing" ]; then
    if [ -n "$llama_ok" ]; then
      say "You also have llama-server at $existing. The agent uses the one it installed;"
      say "to use yours instead: nodovi llama use \"$existing\""
    else
      say "Found llama-server at $existing; the agent will use it."
      llama_ok=1
    fi
  fi
fi
mkdir -p "$data/models" 2>/dev/null || true

say ""
say "Next:"
say "  nodovi models add <your-model.gguf>   serve a model (or put .gguf files in $data/models)"
say "  nodovi llama                          see which llama-server the agent uses (or: nodovi llama use <path>)"
say "  nodovi up                             connect this machine (shows a code to approve)"
say "  nodovi service install                keep it running in the background"
