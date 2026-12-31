package database

import "github.com/jackc/pgx/v5"

// Repeatable begins a transaction that does not wait until its result is on the disk. It
// is for steps that a worker simply does again: a power cut, or a crash of PostgreSQL, can
// undo those of the last second. That is several times as fast on a slow disk.
//
// PostgreSQL keeps the order. When any other transaction is on the disk, so is everything
// that was committed before it. What is left after a crash is therefore always a state
// that the gallery really had. Nothing may be done outside the database that relies on
// such a transaction, for example delete a file. That needs an ordinary one first.
var Repeatable = pgx.TxOptions{BeginQuery: "BEGIN; SET LOCAL synchronous_commit = off"}
