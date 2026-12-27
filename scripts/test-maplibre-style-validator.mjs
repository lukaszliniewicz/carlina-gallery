import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { readFile } from "node:fs/promises";
import vm from "node:vm";
import { validateStyleMin } from "../web/node_modules/@maplibre/maplibre-gl-style-spec/dist/index.mjs";

const artifact = await readFile(new URL("../internal/mapruntime/stylespec/style_validator.js", import.meta.url), "utf8");
const license = await readFile(new URL("../internal/mapruntime/stylespec/LICENSE.txt", import.meta.url));
const manifest = JSON.parse(await readFile(new URL("../internal/mapruntime/stylespec/manifest.json", import.meta.url), "utf8"));
const lockfile = JSON.parse(await readFile(new URL("../web/package-lock.json", import.meta.url), "utf8"));
const maplibrePackage = JSON.parse(await readFile(new URL("../web/node_modules/maplibre-gl/package.json", import.meta.url), "utf8"));
const styleSpecPackage = JSON.parse(await readFile(new URL("../web/node_modules/@maplibre/maplibre-gl-style-spec/package.json", import.meta.url), "utf8"));
const lockedStyleSpec = lockfile.packages["node_modules/@maplibre/maplibre-gl-style-spec"];
const sha256 = (value) => createHash("sha256").update(value).digest("hex");

assert.deepEqual(manifest, {
	artifact: "style_validator.js",
	artifact_sha256: sha256(artifact),
	artifact_size: Buffer.byteLength(artifact),
	entry: "web/scripts/maplibre-style-validator-entry.mjs",
	esbuild_version: "0.25.11",
	license: "LICENSE.txt",
	license_sha256: sha256(license),
	maplibre_gl_js_version: maplibrePackage.version,
	package: "@maplibre/maplibre-gl-style-spec",
	package_integrity: lockedStyleSpec.integrity,
	package_version: styleSpecPackage.version,
});
assert.equal(maplibrePackage.version, "6.4.1");
assert.equal(styleSpecPackage.version, "26.2.1");
assert.equal(lockedStyleSpec.version, styleSpecPackage.version);

const context = vm.createContext({});
vm.runInContext(artifact, context, { filename: "style_validator.js" });
assert.equal(typeof context.carlinaValidateMapLibreStyle, "function");

for (const name of ["valid", "unknown-layout", "malformed-filter", "invalid-paint-expression", "missing-source", "missing-source-layer"]) {
	const raw = await readFile(new URL(`../internal/mapruntime/stylespec/testdata/${name}.json`, import.meta.url), "utf8");
	const expected = validateStyleMin(JSON.parse(raw)).length === 0;
	assert.equal(context.carlinaValidateMapLibreStyle(raw), expected, name);
}
