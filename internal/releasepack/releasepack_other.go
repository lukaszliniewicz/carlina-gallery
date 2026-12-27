//go:build !linux

package releasepack

import (
	"context"
	"crypto/ed25519"
)

// Package fails closed outside Linux; descriptor-pinned openat2 and renameat2
// semantics are mandatory for release construction.
func Package(context.Context, Request) (Result, error) {
	return Result{}, ErrUnsupported
}

// VerifyBundle likewise has no weaker non-Linux fallback.
func VerifyBundle(string, string, ed25519.PublicKey) error {
	return ErrUnsupported
}
