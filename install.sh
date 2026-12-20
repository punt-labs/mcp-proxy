#!/bin/sh
# Install mcp-proxy — lightweight MCP stdio-to-daemon bridge.
# Usage: see README.md's Quick Start for the pinned-SHA install command.
# Do not distribute this file's usage line with a `/main/` URL — pin to the
# latest release commit so a stale copy of the script still fetches a
# release-matched installer.
set -eu

# --- Colors (disabled when not a terminal) ---
if [ -t 1 ]; then
  BOLD='\033[1m' GREEN='\033[32m' YELLOW='\033[33m' NC='\033[0m'
else
  BOLD='' GREEN='' YELLOW='' NC=''
fi

info() { printf '%b▶%b %s\n' "$BOLD" "$NC" "$1"; }
ok()   { printf '  %b✓%b %s\n' "$GREEN" "$NC" "$1"; }
warn() { printf '  %b!%b %s\n' "$YELLOW" "$NC" "$1"; }
fail() { printf '  %b✗%b %s\n' "$YELLOW" "$NC" "$1"; exit 1; }

REPO="punt-labs/mcp-proxy"
BINARY="mcp-proxy"
INSTALL_DIR="$HOME/.local/bin"
VERSION=0.7.0

# --- Step 1: Prerequisites ---

info "Checking prerequisites..."

if command -v curl >/dev/null 2>&1; then
  ok "curl found"
else
  fail "'curl' not found. Install curl first."
fi

# --- Step 2: Detect platform ---

info "Detecting platform..."

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "$OS" in
  darwin) ;;
  linux)  ;;
  *)      fail "Unsupported OS: $OS (only darwin and linux are supported)" ;;
esac

case "$ARCH" in
  x86_64)  ARCH="amd64" ;;
  aarch64) ARCH="arm64" ;;
  arm64)   ;;
  *)       fail "Unsupported architecture: $ARCH (only amd64 and arm64 are supported)" ;;
esac

ASSET="${BINARY}-${OS}-${ARCH}"
ok "$OS/$ARCH"

# --- Step 3: Download binary ---

info "Downloading $BINARY..."

BASE="https://github.com/$REPO/releases/download/v$VERSION"
DOWNLOAD_URL="$BASE/$ASSET"
CHECKSUMS_URL="$BASE/checksums.txt"

mkdir -p "$INSTALL_DIR"
[ ! -d "$INSTALL_DIR/$BINARY" ] || fail "$INSTALL_DIR/$BINARY is a directory"
TMPDIR_DL="$(mktemp -d "$INSTALL_DIR/.mcp-proxy.XXXXXXXX")"
cleanup_tmpdir() { rm -rf "$TMPDIR_DL"; }
trap cleanup_tmpdir EXIT
trap 'exit 1' HUP INT TERM

curl -fsSL "$DOWNLOAD_URL" -o "$TMPDIR_DL/$ASSET" || fail "Failed to download $DOWNLOAD_URL"
curl -fsSL "$CHECKSUMS_URL" -o "$TMPDIR_DL/checksums.txt" || fail "Failed to download checksums"
ok "downloaded"

# --- Step 4: Verify checksum ---

info "Verifying checksum..."

EXPECTED="$(awk -v asset="$ASSET" '
  $2 == asset { count++; hash = $1; fields = NF }
  END {
    if (count != 1 || fields != 2 || length(hash) != 64 || hash ~ /[^0-9a-f]/) exit 1
    print hash
  }' "$TMPDIR_DL/checksums.txt")" || fail "Expected exactly one SHA256 checksum for $ASSET"

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL="$(sha256sum "$TMPDIR_DL/$ASSET" | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL="$(shasum -a 256 "$TMPDIR_DL/$ASSET" | awk '{print $1}')"
else
  fail "Neither sha256sum nor shasum found — cannot verify download integrity"
fi

if [ "$ACTUAL" != "$EXPECTED" ]; then
  fail "SHA256 checksum mismatch: expected $EXPECTED, got $ACTUAL"
fi
ok "SHA256 verified"

# --- Step 5: Install binary ---

info "Installing to $INSTALL_DIR..."

chmod 755 "$TMPDIR_DL/$ASSET"
STAMP="$("$TMPDIR_DL/$ASSET" --version)" || fail "Cannot run downloaded binary"
[ "$STAMP" = "$BINARY $VERSION" ] || fail "Unexpected binary version: $STAMP"
mv "$TMPDIR_DL/$ASSET" "$INSTALL_DIR/$BINARY"
ok "$INSTALL_DIR/$BINARY"

if [ "$(command -v "$BINARY" || true)" != "$INSTALL_DIR/$BINARY" ]; then
  warn "$INSTALL_DIR/$BINARY is not first on your PATH"
  warn "Add this to your shell profile: export PATH=\"\$HOME/.local/bin:\$PATH\""
fi

# --- Done ---

printf '\n%b%b%s is ready!%b\n\n' "$GREEN" "$BOLD" "$BINARY" "$NC"
printf 'Usage:\n'
printf '  mcp-proxy ws://localhost:9000/mcp              # MCP bridge\n'
printf '  mcp-proxy --health ws://localhost:9000/mcp     # Health check\n'
printf '  mcp-proxy ws://localhost:9000 --hook PreToolUse # Hook relay\n\n'
