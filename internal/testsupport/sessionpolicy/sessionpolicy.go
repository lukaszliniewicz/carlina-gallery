// Package sessionpolicy supplies session limits to tests.
package sessionpolicy

import (
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// Default returns valid session limits.
func Default() identity.SessionPolicy {
	return identity.SessionPolicy{
		IdleTimeout:         30 * time.Minute,
		AbsoluteTimeout:     24 * time.Hour,
		MapFilterTTL:        5 * time.Minute,
		PasswordConcurrency: 2,
		LoginFailureLimit:   5,
		LoginLockDuration:   15 * time.Minute,
	}
}
