#!/usr/bin/env bash
set -euo pipefail

build_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
build_web_root="$build_root/web"
build_entry="$build_web_root/scripts/maplibre-style-validator-entry.mjs"
build_output="$build_root/internal/mapruntime/stylespec/style_validator.js"
build_expected_style_spec="26.2.1"
build_esbuild="0.25.11"

test -f "$build_entry"
test -f "$build_web_root/node_modules/@maplibre/maplibre-gl-style-spec/package.json"
test "$(node -p "require('$build_web_root/node_modules/@maplibre/maplibre-gl-style-spec/package.json').version")" = "$build_expected_style_spec"

cd "$build_web_root"
npx --yes --package="esbuild@$build_esbuild" esbuild \
	"$build_entry" \
	--bundle \
	--format=iife \
	--platform=neutral \
	--main-fields=module,main \
	--target=es2018 \
	--legal-comments=eof \
	--outfile="$build_output"

node "$build_root/scripts/test-maplibre-style-validator.mjs"
