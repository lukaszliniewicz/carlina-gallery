# Database migrations

Files use `NNNNNN_name.sql`, are embedded in the Go binary, and execute in
ascending order inside one transaction per file. The runner takes a PostgreSQL
advisory lock and stores the exact SHA-256 plus execution facts in
`carlina.schema_migrations`.

Released migration files are immutable. Fixes are new forward migrations;
changing a previously applied name or checksum makes startup and the database
doctor fail. Extension installation remains an operator action: migrations
require PostgreSQL 16+, pgvector, and PostGIS to pass real capability probes.

Early milestone overview (1–28; migration files are the authoritative full set):

1. stable installation identity;
2. fenced durable jobs, attempt history, and an event table (removed in 103);
3. managed stores, libraries, immutable blobs, assets, revisions, and
   idempotent ingest effects;
4. media inspection facts and privacy-aware normalized PostGIS locations;
5. provider-neutral users, sessions, memberships, invitations (removed in 152),
   per-user connector accounts/credentials, map filters (removed in 149),
   Nextcloud login flows, and security audit events;
6. encrypted retry records for remotely issued Nextcloud app passwords that
   must be deleted after an interrupted or rejected local completion;
7. revision-pinned, leased Nextcloud source scans and the reconciled DAV
   object inventory used to resume bounded crawls and invalidate lost access
   (scans replaced by `carlina.source_folders`, which knows every folder and
   what is still to be looked at, in 133);
8. stable source-to-asset identities and idempotent ETag/length/media-pinned
   source materializations that bind cache blobs, catalog revisions, and
   inspection jobs to fenced durable work;
9. per-grant due times and generations that bind durable scheduled
   reconciliation jobs to one resumable source scan across worker retries
   (removed in 133).
10. immutable derivative policies and a revision/focal-pinned JPEG XL, AVIF,
    and JPEG artifact catalog with bounded backfill jobs (replaced by
    `carlina.previews` and removed in 120 to 122).
11. retry-neutral durable job waits with a failure budget independent of claim
    history; a singleton monotonic whole-manifest generation/digest fence;
    non-secret embedding provider profiles; immutable coordinate spaces;
    replaceable revision-pinned library runs; fenced work items; pgvector
    values; and one atomic active-run binding per library (the runs, their items
    and bindings were replaced by `carlina.photo_vectors` in 136).
12. immutable source-selection definitions, binding-scoped activation history,
    and DAV compatibility bindings whose IDs equal their source grants.
13. generic source-binding authority, scheduling, immutable provenance, and
    root fingerprints; runtime availability fencing for local bindings
    (replaced by `unavailable_since` in 133 and removed in 134);
    nullable DAV provenance for local scan/object/asset rows; provider-shape
    and generic selection snapshot fences for `local_readonly`.
14. database-authoritative immutable runtime-configuration revisions, bounded
    AES-GCM secret slots/material versions, redacted validation and activation
    facts, an inactive installation pointer, and hashed first-run bootstrap
    proof/session state. Provider import, resolver, activation reconciliation,
    and Settings UI behavior land in later Phase 1A slices.
15. installation-scoped active credential-key authority and monotonic
    generation; optimistic envelope versions and terminal clearing across
    runtime, connector, Login Flow, and cleanup secrets; generation
    attestations; restore-gated append-only retirement; and database triggers
    that fence stale or out-of-order key writers (replaced by one key in 104).
16. immutable setup-seeded Nextcloud allowed origins plus a versioned active
    server revision and installation pointer. API and source workers resolve
    this database authority; the process environment is no longer an active
    Nextcloud-server authority for the supported profile (replaced by a record
    in `carlina.settings` in 106).
17. immutable v1 derivative onboarding presets, including their complete
    recipe, format, and variant definitions (removed in 121).
18. a forward repair for the released Maximum quality v1 policy digest (removed
    in 121).
19. the durable, owner-scoped optional-AI onboarding skip fact (removed in 152).
20. private browser-upload intake intents and immutable upload destination
    snapshots.
21. resumable, staged Nextcloud DAV browser-upload facts and source links.
22. bounded source-preparation activities that retain a selected scan frontier
    without claiming gallery readiness (removed in 132).
23. immutable typed source-aware derivative-policy v2 sidecars. They preserve
    all v1 policy rows and bind a canonical definition/digest to each v2 root
    (removed in 121).
24. durable photo-level derivative operations whose independently publishable
    members share one bounded source decode while retaining exact attempt and
    policy authority (removed in 120).
25. private revision-bound deep-zoom pyramids, deterministic expected JPEG tile
    coordinates, durable partial publication, and one leased parent job for
    explicit Original-pixels preparation.
26. bounded, lease-fenced reclamation of private deep-zoom cache entries.
27. immutable normalized EXIF and legacy capture-date facts (removed in 138).
28. append-only, owner-scoped library capture-timezone policy revisions,
    immutable derived EXIF interpretations, and resumable media reprocessing
    (removed in 138).

Migration 76 adds finite per-store temporary-input reservations, current job
holds, and deletion claims. It coordinates resource ownership; source read and
publication authorization remain the caller's separate responsibility. The
existing materializer does not use this foundation yet, so applying it alone
does not release source caches or implement reacquisition.
