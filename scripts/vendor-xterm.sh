#!/usr/bin/env bash
# Re-fetch the vendored xterm.js assets at the pinned versions below.
#
# The browser client is hand-written ES modules with no build step, so the
# only thing npm is used for is downloading these published files. They are
# committed, which keeps `go build` free of any Node toolchain and lets the
# binary work offline.
set -euo pipefail

XTERM=6.0.0
ADDON_FIT=0.11.0
ADDON_WEBGL=0.19.0
ADDON_WEB_LINKS=0.12.0
ADDON_UNICODE11=0.9.0

dest="$(cd "$(dirname "$0")/.." && pwd)/internal/webui/static/vendor/xterm"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# fetch <package> <version> <path-in-package>...
fetch() {
  local pkg="$1" ver="$2"; shift 2
  local dir="$work/${pkg//\//_}"
  mkdir -p "$dir"
  (cd "$dir" && npm pack --silent --ignore-scripts "$pkg@$ver" >/dev/null && tar -xzf ./*.tgz)
  for f in "$@"; do
    cp "$dir/package/$f" "$dest/"
  done
}

mkdir -p "$dest"
fetch @xterm/xterm           "$XTERM"           lib/xterm.mjs css/xterm.css LICENSE
fetch @xterm/addon-fit       "$ADDON_FIT"       lib/addon-fit.mjs
fetch @xterm/addon-webgl     "$ADDON_WEBGL"     lib/addon-webgl.mjs
fetch @xterm/addon-web-links "$ADDON_WEB_LINKS" lib/addon-web-links.mjs
fetch @xterm/addon-unicode11 "$ADDON_UNICODE11" lib/addon-unicode11.mjs

# The published files point at source maps that are not vendored; drop the
# pointers so browsers do not request files that are not there.
for f in "$dest"/*.mjs; do
  sed -i.bak -e '/^\/\/# sourceMappingURL=/d' "$f" && rm "$f.bak"
done

echo "vendored xterm.js $XTERM into $dest"
ls -l "$dest"
