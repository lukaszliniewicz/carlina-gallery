// Package jobs provides Carlina Gallery's PostgreSQL-backed durable job queue
// and transactional outbox.
//
// A lease token is a fencing token: every heartbeat or terminal transition
// must present the token returned by Claim. Queue delivery is at least once;
// domain effects become effectively once when they are committed in the same
// PostgreSQL transaction as CompleteTx and keyed by the durable job ID.
package jobs
