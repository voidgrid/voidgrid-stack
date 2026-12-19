#!/usr/bin/env bash
# Builds the file editor, internal/web/static/editor.js, from web/editor (CodeMirror 6, versions pinned in
# package.json and package-lock.json) with esbuild in Docker. The result is committed, so building and
# testing the Go program needs no npm. Run it after changing web/editor or its dependencies.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
mkdir -p "$ROOT/.dev/npmcache"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e npm_config_cache=/src/.dev/npmcache \
  -v "$ROOT":/src -w /src/web/editor node:24-alpine sh -c '
    npm ci --no-audit --no-fund &&
    npx esbuild src/editor.js --bundle --minify --format=iife --target=es2020 --legal-comments=none \
      --outfile=/src/internal/web/static/editor.js'
echo "build-editor: OK ($(wc -c < "$ROOT/internal/web/static/editor.js") bytes)"
