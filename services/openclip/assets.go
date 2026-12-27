// Package openclipassets embeds the managed CPU profile and pure service sources
// so these exact inputs are covered by the galleryd release signature.
package openclipassets

import "embed"

// Files contains the fixed installer profile and the two service package files.
//
//go:embed ubuntu-cpu-artifacts.json src/carlina_openclip/__init__.py src/carlina_openclip/server.py
var Files embed.FS
