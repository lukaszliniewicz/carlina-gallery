-- The gallery can move and rename photos, and make, move, rename and delete folders,
-- where somebody lets it change a folder. What moves as a whole has one row here: a photo
-- with the files that belong to it, or a folder. It is written before the first file moves.
-- So whoever begins after a crash knows where to look, and a scan knows that a file which
-- it does not find has not gone, and that one which it finds is not new.
CREATE TABLE carlina.file_moves (
    move_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_binding_id uuid NOT NULL REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    -- A folder is one part with everything in it. "trash" and "restore" are folders too.
    kind text NOT NULL CHECK (kind IN ('files', 'folder', 'trash', 'restore')),
    from_paths text[] NOT NULL,
    to_paths text[] NOT NULL,
    -- A name in between, or an empty one. Some drives take "beach" and "Beach" for the same.
    via_paths text[] NOT NULL,
    -- What tells each part from anything else that could be in its place.
    marks text[] NOT NULL,
    user_id uuid NOT NULL,
    session_id uuid NOT NULL,
    request_id text NOT NULL,
    -- For the log, when everything has moved. An undo has none.
    entry jsonb,
    -- Until then, only whoever has written this moves the parts, and afterwards nobody
    -- but the next scan.
    until timestamptz NOT NULL,
    -- Rows stay for a day, because a scan can have listed a folder before the move.
    done_at timestamptz,
    CHECK (cardinality(from_paths) > 0 AND cardinality(from_paths) = cardinality(to_paths)
        AND cardinality(from_paths) = cardinality(via_paths) AND cardinality(from_paths) = cardinality(marks))
);
CREATE INDEX file_moves_done ON carlina.file_moves (done_at);

-- A folder in the trash of the gallery keeps its row, with its path there, so that it is
-- the same one when it comes back. Scans and lists leave it out.
ALTER TABLE carlina.source_folders ADD COLUMN in_trash boolean NOT NULL DEFAULT false;

-- Whether the gallery moves what is at a path, or has done so since a moment. Several
-- libraries can have the same folder.
CREATE FUNCTION carlina.is_moving(source uuid, place text, since timestamptz DEFAULT 'infinity') RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT FROM carlina.file_moves AS move
        JOIN carlina.source_bindings AS its ON its.source_binding_id = move.source_binding_id
        JOIN carlina.source_bindings AS mine ON mine.root_reference = its.root_reference AND mine.kind = its.kind
        CROSS JOIN unnest(move.from_paths || move.via_paths || move.to_paths) AS moved (path)
        WHERE mine.source_binding_id = source AND (move.done_at IS NULL OR move.done_at >= since) AND moved.path <> ''
          AND (place = moved.path OR move.kind <> 'files' AND starts_with(place, moved.path || '/')))
$$;

-- What people do with files is in the log as well, not only what programs do.
ALTER TABLE carlina.change_log
    ALTER COLUMN session_id DROP NOT NULL,
    ADD FOREIGN KEY (user_id) REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    DROP CONSTRAINT change_log_about_check,
    ADD CONSTRAINT change_log_about_check CHECK (about IN ('photos', 'album', 'tag', 'file', 'folder', 'setting', 'description', 'person'));
COMMENT ON COLUMN carlina.change_log.session_id IS 'The key of the program, or NULL if a person has done it.';

-- A photo on its way to the trash or back needs a job that brings it there. One that goes
-- with its folder has no job, and the move of the folder takes the place of that.
CREATE OR REPLACE FUNCTION carlina.validate_source_mutation_intent_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (
    SELECT FROM carlina.asset_lifecycle_events AS event
    WHERE event.mutation_id = NEW.mutation_id AND event.transition = 'requested' AND event.generation = NEW.execution_generation
      AND event.operation = NEW.operation AND event.observed_revision_id = NEW.observed_revision_id
  ) THEN
    RAISE EXCEPTION 'source mutation intent requires its exact requested lifecycle publication' USING ERRCODE = '23514';
  END IF;
  IF EXISTS (
    SELECT FROM carlina.source_assets AS shown
    JOIN carlina.source_objects AS file USING (source_object_id)
    JOIN carlina.file_moves AS move ON move.source_binding_id = file.source_binding_id AND move.done_at IS NULL
    WHERE shown.asset_id = NEW.asset_id AND file.mutation_id = NEW.mutation_id AND move.kind = NEW.operation
      AND starts_with(file.moving_to, move.to_paths[1] || '/') AND move.xmin::text::xid8 = pg_current_xact_id()
  ) THEN
    RETURN NULL;
  END IF;
  IF NOT EXISTS (
    SELECT FROM carlina.jobs AS job
    WHERE job.queue = 'source' AND job.kind = 'source.mutation' AND job.idempotency_key = 'source.mutation.' || NEW.mutation_id::text
      AND job.payload = jsonb_build_object('mutation_id', NEW.mutation_id::text, 'execution_generation', NEW.execution_generation)
      AND job.max_attempts = 5 AND job.state = 'queued' AND job.attempt_count = 0 AND job.failure_count = 0
      AND job.lease_owner IS NULL AND job.lease_token IS NULL AND job.lease_expires_at IS NULL
      AND job.cancel_requested_at IS NULL AND job.finished_at IS NULL
      AND job.xmin::text::xid8 = pg_current_xact_id()
  ) THEN
    RAISE EXCEPTION 'source mutation intent requires its exact same-transaction queued job' USING ERRCODE = '23514';
  END IF;
  RETURN NULL;
END;
$$;
