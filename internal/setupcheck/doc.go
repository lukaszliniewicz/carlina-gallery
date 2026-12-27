// Package setupcheck performs the deliberately read-only portion of the
// supported-host inspection described by ADR 0008. It consumes sealed setup
// authority; it never provisions a host, persists state, or executes a
// command.
package setupcheck
