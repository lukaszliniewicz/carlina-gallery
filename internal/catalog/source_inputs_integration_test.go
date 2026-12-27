//go:build integration

package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestSourceInputReservationsIntegration(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 24, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal("open configured disposable PostgreSQL database failed")
	}
	t.Cleanup(pool.Close)
	jobRepository, err := jobs.New(pool, jobs.Options{
		LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond, ReapLimit: 100,
	})
	if err != nil {
		t.Fatalf("create job repository: %v", err)
	}
	repository, err := NewWithJobs(pool, jobRepository)
	if err != nil {
		t.Fatalf("create catalog repository: %v", err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)

	// Budget-row serialization must protect both independent capacity limits.
	byteStore := sourceInputIntStore(t, ctx, pool, repository, "bytes-"+suffix, 100)
	sourceInputIntParallelReservations(t, ctx, pool, repository, jobRepository,
		"byte-race-"+suffix, byteStore, 20, 30, 3)
	objectStore := sourceInputIntStore(t, ctx, pool, repository, "objects-"+suffix, 1000)
	sourceInputIntParallelReservations(t, ctx, pool, repository, jobRepository,
		"object-race-"+suffix, objectStore, sourceInputMaxObjects+4, 1, sourceInputMaxObjects)
	sourceInputIntLoweredSpace(t, ctx, pool, repository, jobRepository, suffix)

	// A rolled-back private reservation must not charge any capacity. A
	// source.materialize producer is accepted by the same lease primitive.
	rollbackStore := sourceInputIntStore(t, ctx, pool, repository, "rollback-"+suffix, 100)
	rollbackLease := sourceInputIntLease(t, ctx, jobRepository, "rollback-"+suffix, "source.materialize", "rollback-worker")
	rollbackTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin reservation rollback fixture")
	}
	defer func() { _ = rollbackTx.Rollback(context.Background()) }()
	rolledBack, err := repository.reserveSourceInputTx(ctx, rollbackTx, rollbackLease, rollbackStore, 25)
	if err != nil {
		t.Fatalf("reserve inside rollback transaction: %v", err)
	}
	if err := rollbackTx.Rollback(ctx); err != nil {
		t.Fatalf("rollback reservation transaction: %v", err)
	}
	if count, used := sourceInputIntUsage(t, ctx, pool, rollbackStore); count != 0 || used != 0 {
		t.Fatalf("rolled-back reservation consumed capacity: count=%d bytes=%d", count, used)
	}
	rolledForward, err := repository.ReserveSourceInput(ctx, rollbackLease, rollbackStore, 25)
	if err != nil || rolledForward.InputID == rolledBack.InputID || rolledForward.ObjectKey == rolledBack.ObjectKey {
		t.Fatalf("reservation after rollback = %+v, %v; want fresh physical identity", rolledForward, err)
	}
	if _, err := jobRepository.Complete(ctx, rollbackLease, jobs.Completion{}); err != nil {
		t.Fatalf("complete rollback fixture producer: %v", err)
	}
	rollbackClaims, err := repository.ClaimSourceInputReclamation(ctx, rollbackStore, 1)
	if err != nil || len(rollbackClaims) != 1 {
		t.Fatalf("claim rolled-forward staging reservation = %d, %v", len(rollbackClaims), err)
	}
	rollbackStorage, err := storage.NewLocalStore(rollbackStore, filepath.Join(t.TempDir(), "rollback-objects"))
	if err != nil {
		t.Fatalf("create rollback fixture object store: %v", err)
	}
	if err := rollbackStorage.DeleteSourceInput(ctx, rollbackClaims[0].InputID); err != nil {
		t.Fatalf("delete missing rollback fixture input: %v", err)
	}
	if err := repository.CompleteSourceInputReclamation(ctx, rollbackClaims[0]); err != nil {
		t.Fatalf("complete rollback fixture reclamation: %v", err)
	}

	mainStore := sourceInputIntStore(t, ctx, pool, repository, "physical-"+suffix, 40)
	physicalRoot := filepath.Join(t.TempDir(), "physical-objects")
	localStore, err := storage.NewLocalStore(mainStore, physicalRoot)
	if err != nil {
		t.Fatalf("create physical fixture object store: %v", err)
	}
	cacheKey, err := storage.CacheObjectKey("22222222-2222-4222-8222-222222222222",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatalf("make unrelated cache object key: %v", err)
	}
	cacheBytes := []byte("keep this unrelated cache object")
	cacheStage, err := localStore.Stage(ctx, bytes.NewReader(cacheBytes), int64(len(cacheBytes)))
	if err != nil {
		t.Fatalf("stage unrelated cache object: %v", err)
	}
	if _, err := localStore.Commit(ctx, cacheStage, cacheKey); err != nil {
		t.Fatalf("commit unrelated cache object: %v", err)
	}

	producer := sourceInputIntLease(t, ctx, jobRepository, "physical-"+suffix, "source.input", "physical-producer")
	reservation, err := repository.ReserveSourceInput(ctx, producer, mainStore, 30)
	if err != nil {
		t.Fatalf("reserve physical input: %v", err)
	}
	replay, err := repository.ReserveSourceInput(ctx, producer, mainStore, 30)
	if err != nil || replay.InputID != reservation.InputID || replay.ObjectKey != reservation.ObjectKey {
		t.Fatalf("exact reservation replay = %+v, %v", replay, err)
	}
	if _, err := repository.ReserveSourceInput(ctx, producer, mainStore, 31); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("reservation byte drift = %v, want ErrIdempotencyConflict", err)
	}
	oversizedProducer := sourceInputIntLease(t, ctx, jobRepository, "physical-"+suffix, "source.input", "physical-oversized")
	if _, err := repository.ReserveSourceInput(ctx, oversizedProducer, mainStore, 41); !errors.Is(err, storage.ErrObjectTooLarge) {
		t.Fatalf("oversized reservation = %v, want ErrObjectTooLarge", err)
	}
	data := []byte("012345678901234567890123456789")
	staged, err := localStore.StageSourceInput(ctx, reservation.InputID, bytes.NewReader(data), reservation.ReservedBytes)
	if err != nil {
		t.Fatalf("stage reserved source input: %v", err)
	}
	if _, err := localStore.CommitSourceInput(ctx, reservation.InputID, staged); err != nil {
		t.Fatalf("commit reserved source input: %v", err)
	}
	digest := sha256.Sum256(data)
	digestText := hex.EncodeToString(digest[:])
	if err := sourceInputIntPublish(ctx, pool, repository, producer, reservation, digestText, 29); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("publication with wrong length = %v, want ErrIdempotencyConflict", err)
	}
	if err := sourceInputIntPublish(ctx, pool, repository, producer, reservation, digestText, int64(len(data))); err != nil {
		t.Fatalf("publish exact verified input facts: %v", err)
	}
	if err := sourceInputIntPublish(ctx, pool, repository, producer, reservation, digestText, int64(len(data))); err != nil {
		t.Fatalf("exact ready publication replay: %v", err)
	}
	if err := sourceInputIntPublish(ctx, pool, repository, producer, reservation,
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", int64(len(data))); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("ready publication hash drift = %v, want ErrIdempotencyConflict", err)
	}
	var state, storedDigest string
	var readyAt, lastUsedAt *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT state, sha256, ready_at, last_used_at
		FROM carlina.source_input_reservations WHERE input_id = $1::uuid`, reservation.InputID).Scan(
		&state, &storedDigest, &readyAt, &lastUsedAt); err != nil {
		t.Fatalf("read published input facts: %v", err)
	}
	if state != string(SourceInputReady) || storedDigest != digestText || readyAt == nil || lastUsedAt != nil {
		t.Fatalf("published reservation shape: state=%q sha=%q ready=%v last-used=%v", state, storedDigest, readyAt, lastUsedAt)
	}

	consumerA := sourceInputIntLease(t, ctx, jobRepository, "physical-"+suffix, "media.preview", "physical-consumer-a")
	rollbackHoldTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin rolled-back source input hold")
	}
	defer func() { _ = rollbackHoldTx.Rollback(context.Background()) }()
	rolledBackHold, err := repository.HoldSourceInputTx(ctx, rollbackHoldTx, consumerA, reservation.InputID)
	if err != nil {
		t.Fatalf("hold in rollback transaction: %v", err)
	}
	if err := rollbackHoldTx.Rollback(ctx); err != nil {
		t.Fatalf("rollback source input hold: %v", err)
	}
	if rolledBackHold.HoldID == "" {
		t.Fatal("rolled-back hold returned no witness")
	}
	var persistedHoldCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_input_holds WHERE input_id=$1::uuid`, reservation.InputID).Scan(&persistedHoldCount); err != nil || persistedHoldCount != 0 {
		t.Fatalf("rolled-back hold count=%d, err=%v", persistedHoldCount, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_input_reservations SET ready_at=clock_timestamp()-interval '11 minutes' WHERE input_id=$1::uuid`, reservation.InputID); err != nil {
		t.Fatalf("age initial ready reservation: %v", err)
	}
	if claims, err := repository.ClaimSourceInputReclamation(ctx, mainStore, 1); err != nil || len(claims) != 0 {
		t.Fatalf("live producer should protect aged ready input: claims=%d err=%v", len(claims), err)
	}
	holdA := sourceInputIntHold(t, ctx, pool, repository, consumerA, reservation.InputID)
	if _, err := jobRepository.Complete(ctx, consumerA, jobs.Completion{}); err != nil {
		t.Fatalf("complete hold consumer A: %v", err)
	}
	if err := repository.ReleaseSourceInput(ctx, holdA); err != nil {
		t.Fatalf("release terminal consumer A hold: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_input_reservations SET last_used_at=clock_timestamp()-interval '31 seconds' WHERE input_id=$1::uuid`, reservation.InputID); err != nil {
		t.Fatalf("age released producer input: %v", err)
	}
	if _, err := jobRepository.RequestCancellation(ctx, producer.JobID); err != nil {
		t.Fatalf("request producer cancellation: %v", err)
	}
	if err := sourceInputIntPublish(ctx, pool, repository, producer, reservation, digestText, int64(len(data))); !errors.Is(err, jobs.ErrCancellationRequested) {
		t.Fatalf("publish after producer cancellation = %v, want ErrCancellationRequested", err)
	}
	if _, err := repository.ReserveSourceInput(ctx, producer, mainStore, 30); !errors.Is(err, jobs.ErrCancellationRequested) {
		t.Fatalf("reserve after producer cancellation = %v, want ErrCancellationRequested", err)
	}
	if claims, err := repository.ClaimSourceInputReclamation(ctx, mainStore, 1); err != nil || len(claims) != 0 {
		t.Fatalf("live cancelled producer should protect input: claims=%d err=%v", len(claims), err)
	}
	if _, err := jobRepository.AcknowledgeCancellation(ctx, producer); err != nil {
		t.Fatalf("acknowledge producer cancellation: %v", err)
	}
	claim, err := repository.ClaimSourceInputReclamation(ctx, mainStore, 1)
	if err != nil || len(claim) != 1 || claim[0].InputID != reservation.InputID {
		t.Fatalf("claim cancelled producer's input: claims=%+v err=%v", claim, err)
	}
	readOnlyStore, err := storage.NewReadOnlyLocalStore(mainStore, physicalRoot)
	if err != nil {
		t.Fatalf("open read-only physical store: %v", err)
	}
	if err := readOnlyStore.DeleteSourceInput(ctx, reservation.InputID); !errors.Is(err, storage.ErrReadOnlyStore) {
		t.Fatalf("failed physical deletion = %v, want ErrReadOnlyStore", err)
	}
	if count, used := sourceInputIntUsage(t, ctx, pool, mainStore); count != 1 || used != 30 {
		t.Fatalf("failed physical deletion released capacity: count=%d bytes=%d", count, used)
	}
	capacityProbe := sourceInputIntLease(t, ctx, jobRepository, "physical-"+suffix, "source.input", "physical-capacity-probe")
	if _, err := repository.ReserveSourceInput(ctx, capacityProbe, mainStore, 11); !errors.Is(err, ErrSourceInputCapacity) {
		t.Fatalf("reclaiming input capacity probe = %v, want ErrSourceInputCapacity", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_input_reservations SET reclaim_expires_at=clock_timestamp()-interval '1 second' WHERE input_id=$1::uuid`, claim[0].InputID); err != nil {
		t.Fatalf("expire reclamation claim: %v", err)
	}
	replacementClaims, err := repository.ClaimSourceInputReclamation(ctx, mainStore, 1)
	if err != nil || len(replacementClaims) != 1 || replacementClaims[0].ReclaimToken == claim[0].ReclaimToken {
		t.Fatalf("replacement reclamation token = %+v, %v", replacementClaims, err)
	}
	if err := repository.CompleteSourceInputReclamation(ctx, claim[0]); !errors.Is(err, ErrSourceInputUnavailable) {
		t.Fatalf("stale reclamation completion = %v, want ErrSourceInputUnavailable", err)
	}
	if err := localStore.DeleteSourceInput(ctx, reservation.InputID); err != nil {
		t.Fatalf("delete exact staged and committed source input: %v", err)
	}
	if err := repository.CompleteSourceInputReclamation(ctx, replacementClaims[0]); err != nil {
		t.Fatalf("complete exact physical reclamation: %v", err)
	}
	if _, err := localStore.Stat(ctx, reservation.ObjectKey); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("reclaimed input still exists: %v", err)
	}
	if _, err := localStore.Stat(ctx, cacheKey); err != nil {
		t.Fatalf("unrelated cache object did not survive source-input reclamation: %v", err)
	}

	// Reuse after a confirmed physical deletion gets a distinct UUID/key.
	newProducer := sourceInputIntLease(t, ctx, jobRepository, "physical-"+suffix, "source.input", "physical-reuse")
	newReservation, err := repository.ReserveSourceInput(ctx, newProducer, mainStore, 30)
	if err != nil || newReservation.InputID == reservation.InputID || newReservation.ObjectKey == reservation.ObjectKey {
		t.Fatalf("reservation after deletion = %+v, %v; want a distinct physical key", newReservation, err)
	}
	if _, err := jobRepository.Complete(ctx, newProducer, jobs.Completion{}); err != nil {
		t.Fatalf("complete reuse producer: %v", err)
	}
	newClaim, err := repository.ClaimSourceInputReclamation(ctx, mainStore, 1)
	if err != nil || len(newClaim) != 1 || newClaim[0].InputID != newReservation.InputID {
		t.Fatalf("claim unused replacement reservation: %+v %v", newClaim, err)
	}
	if err := localStore.DeleteSourceInput(ctx, newReservation.InputID); err != nil {
		t.Fatalf("delete unused replacement reservation: %v", err)
	}
	if err := repository.CompleteSourceInputReclamation(ctx, newClaim[0]); err != nil {
		t.Fatalf("complete unused replacement reservation: %v", err)
	}

	// A second ready input exercises exact hold ownership, stale release, idle
	// reclamation, and a heartbeat interleaving against every hold witness.
	consumerStore := sourceInputIntStore(t, ctx, pool, repository, "consumers-"+suffix, 20)
	consumerStorage, err := storage.NewLocalStore(consumerStore, filepath.Join(t.TempDir(), "consumer-objects"))
	if err != nil {
		t.Fatalf("create consumer fixture object store: %v", err)
	}
	consumerProducer := sourceInputIntLease(t, ctx, jobRepository, "consumer-setup-"+suffix, "source.materialize", "consumer-producer")
	consumerReservation, err := repository.ReserveSourceInput(ctx, consumerProducer, consumerStore, 10)
	if err != nil {
		t.Fatalf("reserve consumer fixture input: %v", err)
	}
	if err := sourceInputIntPublish(ctx, pool, repository, consumerProducer, consumerReservation,
		"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", 10); err != nil {
		t.Fatalf("publish consumer fixture input: %v", err)
	}
	if _, err := jobRepository.Complete(ctx, consumerProducer, jobs.Completion{}); err != nil {
		t.Fatalf("complete consumer fixture producer: %v", err)
	}
	consumerB := sourceInputIntLease(t, ctx, jobRepository, "consumer-media-"+suffix, "media.preview", "consumer-b")
	consumerC := sourceInputIntLease(t, ctx, jobRepository, "consumer-media-"+suffix, "media.inspect", "consumer-c")
	holdB := sourceInputIntHold(t, ctx, pool, repository, consumerB, consumerReservation.InputID)
	holdC := sourceInputIntHold(t, ctx, pool, repository, consumerC, consumerReservation.InputID)
	if holdB.HoldID == holdC.HoldID {
		t.Fatal("different consumer leases received the same hold identity")
	}
	if _, err := jobRepository.Complete(ctx, consumerB, jobs.Completion{}); err != nil {
		t.Fatalf("complete first consumer: %v", err)
	}
	if err := repository.ReleaseSourceInput(ctx, holdB); err != nil {
		t.Fatalf("release first consumer hold: %v", err)
	}
	var lastUsedBefore time.Time
	if err := pool.QueryRow(ctx, `SELECT last_used_at FROM carlina.source_input_reservations WHERE input_id=$1::uuid`, consumerReservation.InputID).Scan(&lastUsedBefore); err != nil {
		t.Fatalf("read last-use time after hold release: %v", err)
	}
	if err := repository.ReleaseSourceInput(ctx, holdB); err != nil {
		t.Fatalf("replay stale hold release: %v", err)
	}
	var remainingHolds int
	var lastUsedAfter time.Time
	if err := pool.QueryRow(ctx, `SELECT last_used_at FROM carlina.source_input_reservations WHERE input_id=$1::uuid`, consumerReservation.InputID).Scan(&lastUsedAfter); err != nil {
		t.Fatalf("read last-use time after stale release: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_input_holds WHERE input_id=$1::uuid`, consumerReservation.InputID).Scan(&remainingHolds); err != nil {
		t.Fatalf("count remaining consumer holds: %v", err)
	}
	if remainingHolds != 1 || !lastUsedAfter.Equal(lastUsedBefore) {
		t.Fatalf("stale release affected newer hold: holds=%d last-use changed=%t", remainingHolds, !lastUsedAfter.Equal(lastUsedBefore))
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_input_reservations SET last_used_at=clock_timestamp()-interval '31 seconds' WHERE input_id=$1::uuid`, consumerReservation.InputID); err != nil {
		t.Fatalf("age consumer input: %v", err)
	}
	if claims, err := repository.ClaimSourceInputReclamation(ctx, consumerStore, 1); err != nil || len(claims) != 0 {
		t.Fatalf("active media hold should protect idle input: claims=%d err=%v", len(claims), err)
	}

	// The second hold is a durable lease witness. A locked, apparently expired
	// heartbeat must be skipped by reclamation; once committed, the live lease
	// continues to protect the input. A replaying Hold can also wait behind the
	// budget while holding the job row without forming a lock cycle with GC.
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, consumerC.JobID); err != nil {
		t.Fatalf("expire consumer lease for heartbeat interleaving: %v", err)
	}
	heartbeatTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin consumer heartbeat transaction")
	}
	defer func() { _ = heartbeatTx.Rollback(context.Background()) }()
	if _, err := heartbeatTx.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '1 minute' WHERE job_id=$1::uuid`, consumerC.JobID); err != nil {
		t.Fatalf("extend consumer lease in open transaction: %v", err)
	}
	claims, err := repository.ClaimSourceInputReclamation(ctx, consumerStore, 1)
	if err != nil || len(claims) != 0 {
		t.Fatalf("GC should skip an uncommitted consumer heartbeat: claims=%d err=%v", len(claims), err)
	}
	if err := heartbeatTx.Commit(ctx); err != nil {
		t.Fatalf("commit consumer heartbeat: %v", err)
	}
	if claims, err := repository.ClaimSourceInputReclamation(ctx, consumerStore, 1); err != nil || len(claims) != 0 {
		t.Fatalf("committed live consumer should protect input: claims=%d err=%v", len(claims), err)
	}
	if _, err := jobRepository.RequestCancellation(ctx, consumerC.JobID); err != nil {
		t.Fatalf("request consumer cancellation: %v", err)
	}
	if _, err := sourceInputIntHoldAttempt(ctx, pool, repository, consumerC, consumerReservation.InputID); !errors.Is(err, jobs.ErrCancellationRequested) {
		t.Fatalf("hold after consumer cancellation = %v, want ErrCancellationRequested", err)
	}
	if claims, err := repository.ClaimSourceInputReclamation(ctx, consumerStore, 1); err != nil || len(claims) != 0 {
		t.Fatalf("live cancelled consumer should still protect input: claims=%d err=%v", len(claims), err)
	}
	if _, err := jobRepository.AcknowledgeCancellation(ctx, consumerC); err != nil {
		t.Fatalf("acknowledge consumer cancellation: %v", err)
	}
	claims, err = repository.ClaimSourceInputReclamation(ctx, consumerStore, 1)
	if err != nil || len(claims) != 1 || claims[0].InputID != consumerReservation.InputID {
		t.Fatalf("reclaim after consumer terminal acknowledgement: %+v %v", claims, err)
	}
	if err := consumerStorage.DeleteSourceInput(ctx, consumerReservation.InputID); err != nil {
		t.Fatalf("delete consumer fixture input: %v", err)
	}
	if err := repository.CompleteSourceInputReclamation(ctx, claims[0]); err != nil {
		t.Fatalf("complete consumer fixture reclamation: %v", err)
	}

	// A cancelled or expired producer cannot reserve/publish, while its active
	// cancellation lease remains a GC witness until acknowledgement.
	producerStore := sourceInputIntStore(t, ctx, pool, repository, "producer-expiry-"+suffix, 10)
	producerStorage, err := storage.NewLocalStore(producerStore, filepath.Join(t.TempDir(), "producer-objects"))
	if err != nil {
		t.Fatalf("create producer fixture object store: %v", err)
	}
	cancelledProducer := sourceInputIntLease(t, ctx, jobRepository, "producer-cancel-"+suffix, "source.input", "cancelled-producer")
	cancelledReservation, err := repository.ReserveSourceInput(ctx, cancelledProducer, producerStore, 5)
	if err != nil {
		t.Fatalf("reserve cancellation producer fixture: %v", err)
	}
	if _, err := jobRepository.RequestCancellation(ctx, cancelledProducer.JobID); err != nil {
		t.Fatalf("request cancellation for staging producer: %v", err)
	}
	if _, err := repository.ReserveSourceInput(ctx, cancelledProducer, producerStore, 5); !errors.Is(err, jobs.ErrCancellationRequested) {
		t.Fatalf("reserve after cancellation request = %v, want ErrCancellationRequested", err)
	}
	if err := sourceInputIntPublish(ctx, pool, repository, cancelledProducer, cancelledReservation,
		"dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", 5); !errors.Is(err, jobs.ErrCancellationRequested) {
		t.Fatalf("publish after cancellation request = %v, want ErrCancellationRequested", err)
	}
	if claims, err := repository.ClaimSourceInputReclamation(ctx, producerStore, 1); err != nil || len(claims) != 0 {
		t.Fatalf("live cancelled staging producer should protect reservation: claims=%d err=%v", len(claims), err)
	}
	if _, err := jobRepository.AcknowledgeCancellation(ctx, cancelledProducer); err != nil {
		t.Fatalf("acknowledge staging producer cancellation: %v", err)
	}
	claims, err = repository.ClaimSourceInputReclamation(ctx, producerStore, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim after producer cancellation acknowledgement: %+v %v", claims, err)
	}
	if err := producerStorage.DeleteSourceInput(ctx, cancelledReservation.InputID); err != nil {
		t.Fatalf("delete cancelled producer input: %v", err)
	}
	if err := repository.CompleteSourceInputReclamation(ctx, claims[0]); err != nil {
		t.Fatalf("complete cancelled producer reclamation: %v", err)
	}
	expiredProducer := sourceInputIntLease(t, ctx, jobRepository, "producer-cancel-"+suffix, "source.input", "expired-producer")
	expiredReservation, err := repository.ReserveSourceInput(ctx, expiredProducer, producerStore, 5)
	if err != nil {
		t.Fatalf("reserve expired producer fixture: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, expiredProducer.JobID); err != nil {
		t.Fatalf("expire producer lease: %v", err)
	}
	producerHeartbeatTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin producer heartbeat race transaction")
	}
	defer func() { _ = producerHeartbeatTx.Rollback(context.Background()) }()
	if _, err := producerHeartbeatTx.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '1 minute' WHERE job_id=$1::uuid`, expiredProducer.JobID); err != nil {
		t.Fatalf("extend producer lease in open transaction: %v", err)
	}
	if claims, err := repository.ClaimSourceInputReclamation(ctx, producerStore, 1); err != nil || len(claims) != 0 {
		t.Fatalf("GC should skip an uncommitted producer heartbeat: claims=%d err=%v", len(claims), err)
	}
	if err := producerHeartbeatTx.Commit(ctx); err != nil {
		t.Fatalf("commit producer heartbeat: %v", err)
	}
	if claims, err := repository.ClaimSourceInputReclamation(ctx, producerStore, 1); err != nil || len(claims) != 0 {
		t.Fatalf("committed live producer should protect staging input: claims=%d err=%v", len(claims), err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, expiredProducer.JobID); err != nil {
		t.Fatalf("re-expire producer lease: %v", err)
	}
	if _, err := repository.ReserveSourceInput(ctx, expiredProducer, producerStore, 5); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("reserve after producer lease expiry = %v, want ErrLeaseLost", err)
	}
	if err := sourceInputIntPublish(ctx, pool, repository, expiredProducer, expiredReservation,
		"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", 5); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("publish after producer lease expiry = %v, want ErrLeaseLost", err)
	}
	expiredClaims, err := repository.ClaimSourceInputReclamation(ctx, producerStore, 1)
	if err != nil || len(expiredClaims) != 1 || expiredClaims[0].InputID != expiredReservation.InputID {
		t.Fatalf("claim input with expired producer lease: %+v %v", expiredClaims, err)
	}
	if err := producerStorage.DeleteSourceInput(ctx, expiredReservation.InputID); err != nil {
		t.Fatalf("delete expired producer input: %v", err)
	}
	if err := repository.CompleteSourceInputReclamation(ctx, expiredClaims[0]); err != nil {
		t.Fatalf("complete expired producer reclamation: %v", err)
	}

	// Exercise a consumer lease that expires while its replaying Hold owns the
	// job row and waits for the budget. GC must use SKIP LOCKED, release budget,
	// and let the holder's post-budget lease recheck fail without a lock cycle.
	shortJobs, err := jobs.New(pool, jobs.Options{
		LeaseDuration: 250 * time.Millisecond, RetryBase: time.Millisecond, RetryMax: time.Millisecond, ReapLimit: 20,
	})
	if err != nil {
		t.Fatalf("create short-lease consumer jobs repository: %v", err)
	}
	shortCatalog, err := NewWithJobs(pool, shortJobs)
	if err != nil {
		t.Fatalf("create short-lease consumer catalog repository: %v", err)
	}
	expiredHoldStore := sourceInputIntStore(t, ctx, pool, repository, "expired-hold-"+suffix, 10)
	expiredHoldProducer := sourceInputIntLease(t, ctx, jobRepository, "expired-hold-setup-"+suffix, "source.input", "expired-hold-producer")
	expiredHoldReservation, err := repository.ReserveSourceInput(ctx, expiredHoldProducer, expiredHoldStore, 5)
	if err != nil {
		t.Fatalf("reserve expired-hold fixture: %v", err)
	}
	if err := sourceInputIntPublish(ctx, pool, repository, expiredHoldProducer, expiredHoldReservation,
		"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", 5); err != nil {
		t.Fatalf("publish expired-hold fixture: %v", err)
	}
	if _, err := jobRepository.Complete(ctx, expiredHoldProducer, jobs.Completion{}); err != nil {
		t.Fatalf("complete expired-hold producer: %v", err)
	}
	expiredConsumer := sourceInputIntLease(t, ctx, shortJobs, "expired-hold-media-"+suffix, "media.preview", "expired-hold-consumer")
	expiredHold := sourceInputIntHold(t, ctx, pool, shortCatalog, expiredConsumer, expiredHoldReservation.InputID)
	if expiredHold.HoldID == "" {
		t.Fatal("expired-hold fixture returned empty hold witness")
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '200 milliseconds' WHERE job_id=$1::uuid`, expiredConsumer.JobID); err != nil {
		t.Fatalf("set short consumer expiry for wait race: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_input_reservations SET last_used_at=clock_timestamp()-interval '31 seconds' WHERE input_id=$1::uuid`, expiredHoldReservation.InputID); err != nil {
		t.Fatalf("age expired-hold fixture: %v", err)
	}
	expiryBudgetTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin consumer budget wait transaction")
	}
	defer func() { _ = expiryBudgetTx.Rollback(context.Background()) }()
	if _, err := expiryBudgetTx.Exec(ctx, `SELECT budget.store_id FROM carlina.source_input_budgets AS budget JOIN carlina.stores AS store ON store.store_id=budget.store_id WHERE store.backend_key=$1 FOR UPDATE OF budget`, expiredHoldStore); err != nil {
		t.Fatalf("lock budget for consumer wait race: %v", err)
	}
	holdResult := make(chan error, 1)
	go func() {
		_, holdErr := sourceInputIntHoldAttempt(ctx, pool, shortCatalog, expiredConsumer, expiredHoldReservation.InputID)
		holdResult <- holdErr
	}()
	sourceInputIntWaitForBudgetWaiters(t, ctx, pool, 1)
	time.Sleep(300 * time.Millisecond)
	claimResult := make(chan struct {
		claims []SourceInputReclaim
		err    error
	}, 1)
	go func() {
		claimed, claimErr := repository.ClaimSourceInputReclamation(ctx, expiredHoldStore, 1)
		claimResult <- struct {
			claims []SourceInputReclaim
			err    error
		}{claimed, claimErr}
	}()
	sourceInputIntWaitForBudgetWaiters(t, ctx, pool, 2)
	if err := expiryBudgetTx.Commit(ctx); err != nil {
		t.Fatalf("release budget for consumer/GC race: %v", err)
	}
	select {
	case err := <-holdResult:
		if !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("replaying hold after expiry = %v, want ErrLeaseLost", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replaying hold deadlocked against reclamation")
	}
	var expiryClaim []SourceInputReclaim
	select {
	case result := <-claimResult:
		if result.err != nil {
			t.Fatalf("reclaim during consumer wait race: %v", result.err)
		}
		expiryClaim = result.claims
	case <-time.After(3 * time.Second):
		t.Fatal("reclamation deadlocked against consumer hold")
	}
	if len(expiryClaim) == 0 {
		expiryClaim, err = repository.ClaimSourceInputReclamation(ctx, expiredHoldStore, 1)
	}
	if err != nil || len(expiryClaim) != 1 || expiryClaim[0].InputID != expiredHoldReservation.InputID {
		t.Fatalf("expired consumer hold was not reclaimable: %+v %v", expiryClaim, err)
	}
	expiredHoldStorage, err := storage.NewLocalStore(expiredHoldStore, filepath.Join(t.TempDir(), "expired-hold-objects"))
	if err != nil {
		t.Fatalf("create expired-hold object store: %v", err)
	}
	if err := expiredHoldStorage.DeleteSourceInput(ctx, expiredHoldReservation.InputID); err != nil {
		t.Fatalf("delete expired consumer-held input: %v", err)
	}
	if err := repository.CompleteSourceInputReclamation(ctx, expiryClaim[0]); err != nil {
		t.Fatalf("complete expired consumer-hold reclamation: %v", err)
	}

	// Hold rows are individually bounded even though the input byte/object
	// budget is separate. A replay at capacity is idempotent; deleting one exact
	// hold admits one new consumer without letting the ledger exceed 256 rows.
	holdCapStore := sourceInputIntStore(t, ctx, pool, repository, "hold-cap-"+suffix, 10)
	holdCapProducer := sourceInputIntLease(t, ctx, jobRepository, "hold-cap-setup-"+suffix, "source.input", "hold-cap-producer")
	holdCapReservation, err := repository.ReserveSourceInput(ctx, holdCapProducer, holdCapStore, 5)
	if err != nil {
		t.Fatalf("reserve hold-cap fixture input: %v", err)
	}
	if err := sourceInputIntPublish(ctx, pool, repository, holdCapProducer, holdCapReservation,
		"1111111111111111111111111111111111111111111111111111111111111111", 5); err != nil {
		t.Fatalf("publish hold-cap fixture input: %v", err)
	}
	if _, err := jobRepository.Complete(ctx, holdCapProducer, jobs.Completion{}); err != nil {
		t.Fatalf("complete hold-cap fixture producer: %v", err)
	}
	var firstCapLease, lastCapLease jobs.Lease
	var firstCapHold, lastCapHold SourceInputHold
	for index := 0; index < 256; index++ {
		lease := sourceInputIntLease(t, ctx, jobRepository, "hold-cap-media-"+suffix,
			"media.preview", fmt.Sprintf("hold-cap-worker-%03d", index))
		hold := sourceInputIntHold(t, ctx, pool, repository, lease, holdCapReservation.InputID)
		if index == 0 {
			firstCapLease, firstCapHold = lease, hold
		}
		lastCapLease, lastCapHold = lease, hold
	}
	var capCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_input_holds WHERE input_id=$1::uuid`, holdCapReservation.InputID).Scan(&capCount); err != nil || capCount != 256 {
		t.Fatalf("hold rows at cap=%d err=%v; want 256", capCount, err)
	}
	replayedCapHold, err := sourceInputIntHoldAttempt(ctx, pool, repository, lastCapLease, holdCapReservation.InputID)
	if err != nil || replayedCapHold.HoldID != lastCapHold.HoldID {
		t.Fatalf("exact live hold replay at cap = %+v, %v; want existing hold %s", replayedCapHold, err, lastCapHold.HoldID)
	}
	newCapLease := sourceInputIntLease(t, ctx, jobRepository, "hold-cap-media-"+suffix,
		"media.preview", "hold-cap-admission-after-release")
	if _, err := sourceInputIntHoldAttempt(ctx, pool, repository, newCapLease, holdCapReservation.InputID); !errors.Is(err, ErrSourceInputCapacity) {
		t.Fatalf("new hold at full cap = %v, want ErrSourceInputCapacity", err)
	}
	if _, err := jobRepository.Complete(ctx, firstCapLease, jobs.Completion{}); err != nil {
		t.Fatalf("complete hold chosen to free one slot: %v", err)
	}
	if err := repository.ReleaseSourceInput(ctx, firstCapHold); err != nil {
		t.Fatalf("release exact hold to free one slot: %v", err)
	}
	if _, err := sourceInputIntHoldAttempt(ctx, pool, repository, newCapLease, holdCapReservation.InputID); err != nil {
		t.Fatalf("admit fresh hold after exact release: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_input_holds WHERE input_id=$1::uuid`, holdCapReservation.InputID).Scan(&capCount); err != nil || capCount != 256 {
		t.Fatalf("hold rows after slot reuse=%d err=%v; want exactly 256", capCount, err)
	}

	// Reserve rechecks the lease after waiting for the budget. Expiry during
	// that material wait must not allocate a row.
	sourceInputIntWaitLeaseExpiry(t, ctx, pool, "budget-"+suffix, "source_input_budgets", `SELECT FROM carlina.source_input_budgets FOR UPDATE`)
	sourceInputIntWaitLeaseExpiry(t, ctx, pool, "limits-"+suffix, "settings", `SELECT FROM carlina.settings FOR UPDATE`)
}

// sourceInputIntStore adds a store and saves the temporary space, which is one
// setting for all stores.
func sourceInputIntStore(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	repository *Repository,
	name string,
	space int64,
) string {
	t.Helper()
	backendKey := "itest.source-input." + name
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.stores (backend_key, kind, state) VALUES ($1, 'local', 'active')`, backendKey); err != nil {
		t.Fatalf("insert source-input fixture store: %v", err)
	}
	if err := testsupport.SaveImportLimits(ctx, pool, space, space); err != nil {
		t.Fatalf("save source-input fixture space: %v", err)
	}
	if err := repository.RegisterSourceInputBudget(ctx, backendKey); err != nil {
		t.Fatalf("register source-input fixture budget: %v", err)
	}
	return backendKey
}

// A space smaller than what is in use reserves nothing new and keeps the rest.
func sourceInputIntLoweredSpace(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository,
	jobRepository *jobs.Repository, suffix string,
) {
	t.Helper()
	store := sourceInputIntStore(t, ctx, pool, repository, "lowered-"+suffix, 100)
	lease := func(worker string) jobs.Lease {
		return sourceInputIntLease(t, ctx, jobRepository, "lowered-"+suffix, "source.input", worker)
	}
	first := lease("first")
	if _, err := repository.ReserveSourceInput(ctx, first, store, 60); err != nil {
		t.Fatalf("reserve in the first space: %v", err)
	}
	if err := testsupport.SaveImportLimits(ctx, pool, 10, 50); err != nil {
		t.Fatal(err)
	}
	second := lease("second")
	if _, err := repository.ReserveSourceInput(ctx, second, store, 1); !errors.Is(err, ErrSourceInputCapacity) {
		t.Fatalf("reserve in a space below the use = %v, want ErrSourceInputCapacity", err)
	}
	if _, err := repository.ReserveSourceInput(ctx, first, store, 60); err != nil {
		t.Fatalf("replay of the reservation that no longer fits = %v", err)
	}
	if objects, used := sourceInputIntUsage(t, ctx, pool, store); objects != 1 || used != 60 {
		t.Fatalf("use after lowering the space = %d objects, %d bytes, want 1 and 60", objects, used)
	}
	if err := testsupport.SaveImportLimits(ctx, pool, 10, 61); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ReserveSourceInput(ctx, second, store, 1); err != nil {
		t.Fatalf("reserve after raising the space = %v", err)
	}
}

func sourceInputIntLease(
	t *testing.T,
	ctx context.Context,
	jobRepository *jobs.Repository,
	queueSuffix string,
	kind string,
	worker string,
) jobs.Lease {
	t.Helper()
	queue := "source-input." + queueSuffix
	if strings.HasPrefix(kind, "media.") {
		queue = "media-input." + queueSuffix
	}
	key := "source-input:" + queueSuffix + ":" + worker
	if _, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: queue, Kind: kind, Payload: []byte(`{}`), IdempotencyKey: key, MaxAttempts: 3,
	}); err != nil {
		t.Fatalf("enqueue source-input fixture job: %v", err)
	}
	claimed, found, err := jobRepository.ClaimKind(ctx, queue, kind, worker)
	if err != nil || !found {
		t.Fatalf("claim source-input fixture job: found=%t err=%v", found, err)
	}
	return claimed.CurrentLease()
}

func sourceInputIntPublish(
	ctx context.Context,
	pool *pgxpool.Pool,
	repository *Repository,
	producer jobs.Lease,
	reservation SourceInputReservation,
	digest string,
	byteCount int64,
) error {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	if err := repository.PublishSourceInputTx(ctx, transaction, producer, reservation, digest, byteCount); err != nil {
		_ = transaction.Rollback(ctx)
		return err
	}
	return transaction.Commit(ctx)
}

func sourceInputIntHold(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	repository *Repository,
	consumer jobs.Lease,
	inputID string,
) SourceInputHold {
	t.Helper()
	hold, err := sourceInputIntHoldAttempt(ctx, pool, repository, consumer, inputID)
	if err != nil {
		t.Fatalf("hold source input: %v", err)
	}
	return hold
}

func sourceInputIntHoldAttempt(
	ctx context.Context,
	pool *pgxpool.Pool,
	repository *Repository,
	consumer jobs.Lease,
	inputID string,
) (SourceInputHold, error) {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return SourceInputHold{}, err
	}
	hold, err := repository.HoldSourceInputTx(ctx, transaction, consumer, inputID)
	if err != nil {
		_ = transaction.Rollback(ctx)
		return SourceInputHold{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return SourceInputHold{}, err
	}
	return hold, nil
}

func sourceInputIntParallelReservations(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	repository *Repository,
	jobRepository *jobs.Repository,
	queueSuffix string,
	backendKey string,
	count int,
	bytes int64,
	wantSuccesses int,
) {
	t.Helper()
	leases := make([]jobs.Lease, count)
	for index := range leases {
		leases[index] = sourceInputIntLease(t, ctx, jobRepository, queueSuffix,
			"source.input", fmt.Sprintf("%s-worker-%d", queueSuffix, index))
	}
	start := make(chan struct{})
	errs := make(chan error, count)
	var wait sync.WaitGroup
	for _, lease := range leases {
		wait.Add(1)
		go func(lease jobs.Lease) {
			defer wait.Done()
			<-start
			_, err := repository.ReserveSourceInput(ctx, lease, backendKey, bytes)
			errs <- err
		}(lease)
	}
	close(start)
	wait.Wait()
	close(errs)
	successes, capacityErrors := 0, 0
	for err := range errs {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrSourceInputCapacity) {
			capacityErrors++
		} else {
			t.Fatalf("parallel reservation returned unexpected error: %v", err)
		}
	}
	if successes != wantSuccesses || capacityErrors != count-wantSuccesses {
		t.Fatalf("parallel reservations: successes=%d capacity-errors=%d; want %d/%d",
			successes, capacityErrors, wantSuccesses, count-wantSuccesses)
	}
	usedObjects, usedBytes := sourceInputIntUsage(t, ctx, pool, backendKey)
	if usedObjects != wantSuccesses || usedBytes != int64(wantSuccesses)*bytes {
		t.Fatalf("parallel reservations exceeded budget: objects=%d bytes=%d", usedObjects, usedBytes)
	}
}

func sourceInputIntUsage(t *testing.T, ctx context.Context, pool *pgxpool.Pool, backendKey string) (int, int64) {
	t.Helper()
	var objects int
	var bytes int64
	err := pool.QueryRow(ctx, `
		SELECT count(reservation.input_id), COALESCE(sum(reservation.reserved_bytes), 0)
		FROM carlina.source_input_reservations AS reservation
		JOIN carlina.stores AS store ON store.store_id=reservation.store_id
		WHERE store.backend_key=$1
	`, backendKey).Scan(&objects, &bytes)
	if err != nil {
		t.Fatalf("read source-input budget usage: %v", err)
	}
	return objects, bytes
}

// sourceInputIntWaitLeaseExpiry lets a lease end while its reservation waits for
// rows that somebody else has locked.
func sourceInputIntWaitLeaseExpiry(t *testing.T, ctx context.Context, pool *pgxpool.Pool, suffix, table, lock string) {
	t.Helper()
	shortJobs, err := jobs.New(pool, jobs.Options{
		LeaseDuration: 250 * time.Millisecond, RetryBase: time.Millisecond, RetryMax: time.Millisecond, ReapLimit: 20,
	})
	if err != nil {
		t.Fatalf("create short-lease jobs repository: %v", err)
	}
	shortCatalog, err := NewWithJobs(pool, shortJobs)
	if err != nil {
		t.Fatalf("create short-lease catalog repository: %v", err)
	}
	backendKey := sourceInputIntStore(t, ctx, pool, shortCatalog, "wait-"+suffix, 100)
	lease := sourceInputIntLease(t, ctx, shortJobs, "wait-"+suffix, "source.input", "wait-worker")
	job, err := shortJobs.Get(ctx, lease.JobID)
	if err != nil || job.LeaseExpiresAt == nil {
		t.Fatalf("read short lease expiry: job=%+v err=%v", job, err)
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin the transaction that holds the lock")
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err := blocker.Exec(ctx, lock); err != nil {
		t.Fatalf("lock %s for lease-wait test: %v", table, err)
	}
	result := make(chan error, 1)
	go func() {
		_, reserveErr := shortCatalog.ReserveSourceInput(ctx, lease, backendKey, 25)
		result <- reserveErr
	}()
	sourceInputIntWaitForWaiters(t, ctx, pool, table, 1)
	wait := time.Until(*job.LeaseExpiresAt) + 50*time.Millisecond
	if wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			t.Fatal("context ended while waiting for source-input lease expiry")
		}
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatalf("release the lock after lease expiry: %v", err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("reservation after a wait for %s = %v, want ErrLeaseLost", table, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reservation did not finish after the lock was released")
	}
	if count, used := sourceInputIntUsage(t, ctx, pool, backendKey); count != 0 || used != 0 {
		t.Fatalf("expired lease reserved capacity after wait: count=%d bytes=%d", count, used)
	}
}

func sourceInputIntWaitForBudgetWaiters(t *testing.T, ctx context.Context, pool *pgxpool.Pool, count int) {
	t.Helper()
	sourceInputIntWaitForWaiters(t, ctx, pool, "source_input_budgets", count)
}

func sourceInputIntWaitForWaiters(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string, count int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE pid <> pg_backend_pid() AND wait_event_type='Lock'
			  AND query LIKE '%' || $1 || '%'
		`, table).Scan(&waiting)
		if err != nil {
			t.Fatalf("read PostgreSQL lock waiters: %v", err)
		}
		if waiting >= count {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("did not observe %d statements that wait for %s", count, table)
}
