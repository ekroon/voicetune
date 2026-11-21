#!/usr/bin/env bash
set -euo pipefail

# Easy installer for voicetune: uses Go if installed, otherwise builds from a shallow clone.
REPO="${VOICETUNE_REPO:-github.com/ekroon/voicetune}"
INSTALL_DIR="${VOICETUNE_INSTALL_DIR:-$HOME/.local/bin}"

if ! command -v go >/dev/null 2>&1; then
  echo "error: Go 1.22+ is required to install voicetune (https://go.dev/dl/)" >&2
  exit 1
fi

mkdir -p "$INSTALL_DIR"

if [ -f "go.mod" ] && grep -q "module github.com/ekroon/voicetune" go.mod; then
  echo "Building voicetune from local checkout..."
  go build -ldflags "-s -w" -o "$INSTALL_DIR/voicetune" .
else
  echo "Installing voicetune via go install..."
  GOBIN="$INSTALL_DIR" go install "${REPO}@latest"
fi

echo "Installed: $INSTALL_DIR/voicetune"
case ":$PATH:" in
  *":$INSTALL_DIR:"*) ;;
  *) echo "Add to PATH: export PATH=\"$INSTALL_DIR:\$PATH\"" ;;
esac
"$INSTALL_DIR/voicetune" doctor || true
