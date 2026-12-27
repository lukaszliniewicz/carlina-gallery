//go:build !integration

package testsupport

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Normal builds retain the helpers' pure construction behavior for unit tests.
// Schema-68 integration fixtures supply their isolated privileged implementation
// in the integration-only companion; no runtime path can alter replication
// role.
func enableNextcloudOriginFixturePrivilege(context.Context, pgx.Tx) error  { return nil }
func restoreNextcloudOriginFixturePrivilege(context.Context, pgx.Tx) error { return nil }
