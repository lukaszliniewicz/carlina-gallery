import { validateStyleMin } from "@maplibre/maplibre-gl-style-spec";

// The Go runtime passes only a bounded raw JSON string to this function. Keep
// this bridge deliberately small: validation details never cross the boundary.
globalThis.carlinaValidateMapLibreStyle = function carlinaValidateMapLibreStyle(rawStyleJSON) {
	try {
		return validateStyleMin(JSON.parse(rawStyleJSON)).length === 0;
	} catch {
		return false;
	}
};
