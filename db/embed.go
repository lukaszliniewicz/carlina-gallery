// Package db embeds Carlina Gallery's immutable PostgreSQL migrations in the
// service binary.
package db

import "embed"

// Migrations contains every ordered SQL migration shipped by this binary.
//
//go:embed migrations/*.sql
var Migrations embed.FS
