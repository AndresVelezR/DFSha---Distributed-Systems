#!/usr/bin/env sh
# Builds every report that has a LaTeX source into a PDF next to it:
#   docs/reports/<report>/<name>.tex  ->  docs/reports/<report>/<name>.pdf
# Requires TeX Live with LuaLaTeX. Run from the repository root.
set -eu

ROOT=$(pwd)
BUILD=$(mktemp -d)
trap 'rm -rf "$BUILD"' EXIT

for tex in docs/reports/*/*.tex; do
  [ -e "$tex" ] || continue
  name=$(basename "$tex" .tex)
  echo "Building $tex"
  # Two passes: the first computes the table of contents, the second prints it.
  for pass in 1 2; do
    TEXINPUTS="$ROOT/docs/reports/latex-template//:" lualatex -interaction=nonstopmode -halt-on-error \
      -output-directory="$BUILD" "$tex" >/dev/null || {
        echo "Error building $tex; see $BUILD/$name.log" >&2
        trap - EXIT
        exit 1
      }
  done
  cp "$BUILD/$name.pdf" "$(dirname "$tex")/$name.pdf"
  echo "  -> $(dirname "$tex")/$name.pdf"
done
