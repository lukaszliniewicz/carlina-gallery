-- Phase 2D: opaque, short-lived Places viewport results. Coordinates are
-- private selector state; browser list/cursor projections name only result_id.

CREATE TABLE carlina.places_result_scopes (
    result_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    selector_version text NOT NULL DEFAULT 'places-result-v1',
    selector_digest character(64) NOT NULL,
    user_id uuid NOT NULL,
    session_id uuid NOT NULL,
    west double precision NOT NULL,
    south double precision NOT NULL,
    east double precision NOT NULL,
    north double precision NOT NULL,
    crosses_antimeridian boolean NOT NULL,
    coarse_geohash_length smallint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    CONSTRAINT places_result_scopes_selector_version CHECK (selector_version = 'places-result-v1'),
    CONSTRAINT places_result_scopes_digest CHECK (selector_digest ~ '^[0-9a-f]{64}$'),
    CONSTRAINT places_result_scopes_longitude CHECK (west BETWEEN -180 AND 180 AND east BETWEEN -180 AND 180 AND west <> east),
    CONSTRAINT places_result_scopes_latitude CHECK (south BETWEEN -85.05112878 AND 85.05112878 AND north BETWEEN -85.05112878 AND 85.05112878 AND south < north),
    CONSTRAINT places_result_scopes_antimeridian CHECK (crosses_antimeridian = (west > east)),
    CONSTRAINT places_result_scopes_coarse_length CHECK (coarse_geohash_length BETWEEN 4 AND 8),
    CONSTRAINT places_result_scopes_expiry CHECK (expires_at > created_at),
    CONSTRAINT places_result_scopes_session_owner FOREIGN KEY (session_id, user_id)
        REFERENCES carlina.sessions(session_id, user_id) ON DELETE CASCADE
);

CREATE INDEX places_result_scopes_expiry ON carlina.places_result_scopes (expires_at, result_id);

CREATE TABLE carlina.places_result_scope_members (
    result_id uuid NOT NULL REFERENCES carlina.places_result_scopes(result_id) ON DELETE CASCADE,
    library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    PRIMARY KEY (result_id, library_id)
);

-- This epoch fences a spatial result cursor only when a selected library's
-- releasable spatial population can change. A member's own precision/revision
-- is additionally incorporated by the repository's trusted cursor scope.
CREATE TABLE carlina.places_result_library_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    cursor_epoch bigint NOT NULL DEFAULT 1,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT places_result_library_states_epoch CHECK (cursor_epoch > 0)
);

CREATE FUNCTION carlina.places_result_scope_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'places result scope is immutable' USING ERRCODE='55000'; END; $$;
-- Selector bytes and membership are immutable while a result exists. Deletes
-- remain allowed so expired selectors can be purged and session revocation can
-- cascade without retaining private viewport state indefinitely.
CREATE TRIGGER places_result_scopes_immutable BEFORE UPDATE ON carlina.places_result_scopes FOR EACH ROW EXECUTE FUNCTION carlina.places_result_scope_immutable();
CREATE TRIGGER places_result_scope_members_immutable BEFORE UPDATE ON carlina.places_result_scope_members FOR EACH ROW EXECUTE FUNCTION carlina.places_result_scope_immutable();

-- A scope parent holds the only private selector geometry. TRUNCATE bypasses
-- row-level complete-snapshot cleanup and is never a supported lifecycle path.
CREATE FUNCTION carlina.reject_places_result_scope_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'places result scope tables may not be truncated' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER places_result_scopes_truncate_guard BEFORE TRUNCATE ON carlina.places_result_scopes EXECUTE FUNCTION carlina.reject_places_result_scope_truncate();
CREATE TRIGGER places_result_scope_members_truncate_guard BEFORE TRUNCATE ON carlina.places_result_scope_members EXECUTE FUNCTION carlina.reject_places_result_scope_truncate();

CREATE FUNCTION carlina.validate_places_result_scope_member() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM carlina.places_result_scopes scope
    WHERE scope.result_id = NEW.result_id AND scope.xmin::text::xid8 = pg_current_xact_id()) THEN
    RAISE EXCEPTION 'places result members require same-transaction scope publication' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER places_result_scope_members_insert_guard BEFORE INSERT ON carlina.places_result_scope_members FOR EACH ROW EXECUTE FUNCTION carlina.validate_places_result_scope_member();

-- A result scope is a complete selected-library snapshot. A direct member
-- deletion, or a member deleted by library FK cascade, must destroy its parent
-- selector rather than quietly turning it into a narrower map result.
CREATE FUNCTION carlina.invalidate_places_result_scope_on_member_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  DELETE FROM carlina.places_result_scopes WHERE result_id=OLD.result_id;
  RETURN NULL;
END; $$;
CREATE TRIGGER places_result_scope_members_complete_snapshot AFTER DELETE ON carlina.places_result_scope_members FOR EACH ROW EXECUTE FUNCTION carlina.invalidate_places_result_scope_on_member_delete();

CREATE FUNCTION carlina.validate_places_result_scope_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM carlina.places_result_scope_members member WHERE member.result_id = NEW.result_id) THEN
    RAISE EXCEPTION 'places result scope requires selected libraries' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER places_result_scopes_publication AFTER INSERT ON carlina.places_result_scopes DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_places_result_scope_publication();

CREATE FUNCTION carlina.bump_places_result_library_epoch(target_library uuid) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  -- FK cascades may remove a library before dependent memberships/locations
  -- fire their AFTER trigger. There is no remaining result cursor to fence.
  IF NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id=target_library) THEN RETURN; END IF;
  INSERT INTO carlina.places_result_library_states(library_id, cursor_epoch, updated_at)
  VALUES(target_library, 1, clock_timestamp())
  ON CONFLICT (library_id) DO UPDATE SET cursor_epoch = carlina.places_result_library_states.cursor_epoch + 1, updated_at = clock_timestamp();
END; $$;

CREATE FUNCTION carlina.bump_places_result_location_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM carlina.bump_places_result_library_epoch(COALESCE(NEW.library_id, OLD.library_id));
  RETURN NULL;
END; $$;
CREATE TRIGGER asset_locations_places_result_epoch AFTER INSERT OR UPDATE OR DELETE ON carlina.asset_locations FOR EACH ROW EXECUTE FUNCTION carlina.bump_places_result_location_epoch();

CREATE FUNCTION carlina.bump_places_result_membership_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.state = 'active' THEN PERFORM carlina.bump_places_result_library_epoch(NEW.library_id); END IF;
  ELSIF TG_OP = 'DELETE' THEN
    IF OLD.state = 'active' THEN PERFORM carlina.bump_places_result_library_epoch(OLD.library_id); END IF;
  ELSIF OLD.state IS DISTINCT FROM NEW.state OR OLD.location_precision IS DISTINCT FROM NEW.location_precision THEN
    PERFORM carlina.bump_places_result_library_epoch(NEW.library_id);
  END IF;
  RETURN NULL;
END; $$;
CREATE TRIGGER library_memberships_places_result_epoch AFTER INSERT OR UPDATE OR DELETE ON carlina.library_memberships FOR EACH ROW EXECUTE FUNCTION carlina.bump_places_result_membership_epoch();

COMMENT ON TABLE carlina.places_result_scopes IS 'Private, session-bound normalized viewport selectors; never project bounds to browser responses.';
