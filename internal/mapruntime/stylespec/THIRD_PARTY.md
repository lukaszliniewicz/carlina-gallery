# MapLibre style validator build notice

`style_validator.js` is a generated, embedded runtime artifact. It is built
from the official `@maplibre/maplibre-gl-style-spec` package at exactly
`26.2.1`, which is the version locked by `web/package-lock.json` for
MapLibre GL JS `6.4.1`.

The artifact is built with `esbuild` exactly `0.25.11`:

```sh
./scripts/build-maplibre-style-validator.sh
```

The checked-in artifact intentionally has no source map. The build configures
esbuild to retain legal comments at EOF; this artifact's licensing notice is
also recorded here and in the exact upstream `LICENSE.txt`. The expected
SHA-256 is
`4996114d856100bcf5c42a0808e06974583f7bc51a52c33bc2425fc8577d5ab6`
and is asserted by `runtime_test.go`.

`manifest.json` machine-pins the artifact size and digest, upstream license
digest, exact package version and npm integrity, MapLibre GL JS version, build
entry and esbuild version. The ordinary `make check` path runs the differential
probe against the exact installed package and verifies that manifest.

The esbuild metafile for this build records one package input:
`@maplibre/maplibre-gl-style-spec@26.2.1` (ISC; exact upstream text is in
`LICENSE.txt`). It records no separately bundled transitive npm package, so
there are no additional transitive package licenses or versions in this
artifact. `esbuild` is a build tool only and is not included in the artifact
or production Go binary.

The Go runtime executes the trusted checked-in artifact in a fresh goja VM for
each bounded validation. It has no Go I/O, network, module, or `require`
bridge. goja has no hard per-VM memory ceiling; upstream JSON size/depth/node
bounds plus a two-slot execution semaphore are the deliberate residual memory
control.
