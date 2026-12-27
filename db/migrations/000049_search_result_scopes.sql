-- Phase 2D: opaque, short-lived semantic search result snapshots. Raw query
-- text, vectors, similarity, provider model names, and source identity never
-- leave process memory or appear in browser-facing rows.

CREATE TABLE carlina.search_result_scopes (
    result_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    selector_version text NOT NULL DEFAULT 'search-result-v1',
    selector_digest character(64) NOT NULL,
    activation_generation bigint NOT NULL,
    fusion_version text NOT NULL DEFAULT 'rrf-60-v1',
    user_id uuid NOT NULL,
    session_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    CONSTRAINT search_result_scopes_selector_version CHECK (selector_version = 'search-result-v1'),
    CONSTRAINT search_result_scopes_selector_digest CHECK (selector_digest ~ '^[0-9a-f]{64}$'),
    CONSTRAINT search_result_scopes_activation_generation CHECK (activation_generation > 0),
    CONSTRAINT search_result_scopes_fusion_version CHECK (fusion_version = 'rrf-60-v1'),
    CONSTRAINT search_result_scopes_expiry CHECK (expires_at > created_at),
    CONSTRAINT search_result_scopes_session_owner FOREIGN KEY (session_id, user_id)
        REFERENCES carlina.sessions(session_id, user_id) ON DELETE CASCADE
);
CREATE INDEX search_result_scopes_expiry ON carlina.search_result_scopes (expires_at, result_id);

-- A complete frozen description of the active runtime bindings selected at
-- publication. Digests are private fences, not response fields.
CREATE TABLE carlina.search_result_scope_bindings (
    result_id uuid NOT NULL REFERENCES carlina.search_result_scopes(result_id) ON DELETE CASCADE,
    library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    run_id uuid NOT NULL REFERENCES carlina.embedding_runs(run_id) ON DELETE CASCADE,
    space_id uuid NOT NULL REFERENCES carlina.embedding_spaces(space_id) ON DELETE CASCADE,
    provider_id uuid NOT NULL REFERENCES carlina.embedding_provider_profiles(provider_id) ON DELETE CASCADE,
    provider_config_digest character(64) NOT NULL,
    space_definition_digest character(64) NOT NULL,
    PRIMARY KEY (result_id, library_id, run_id, space_id),
    CONSTRAINT search_result_scope_bindings_provider_digest CHECK (provider_config_digest ~ '^[0-9a-f]{64}$'),
    CONSTRAINT search_result_scope_bindings_space_digest CHECK (space_definition_digest ~ '^[0-9a-f]{64}$')
);
CREATE INDEX search_result_scope_bindings_lookup ON carlina.search_result_scope_bindings (result_id, library_id);

-- Ordered private selection. Stored ordinal is the only relevance cursor
-- value. It deliberately contains no score, distance, model, or query bytes.
CREATE TABLE carlina.search_result_scope_items (
    result_id uuid NOT NULL REFERENCES carlina.search_result_scopes(result_id) ON DELETE CASCADE,
    ordinal smallint NOT NULL,
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    run_id uuid NOT NULL,
    space_id uuid NOT NULL,
    PRIMARY KEY (result_id, ordinal),
    -- One immutable logical asset per selected library. The exact revision is
    -- retained as a fence, but must not permit duplicate ranks for an asset.
    UNIQUE (result_id, asset_id, library_id),
    CONSTRAINT search_result_scope_items_binding_fk
        FOREIGN KEY (result_id, library_id, run_id, space_id)
        REFERENCES carlina.search_result_scope_bindings(result_id, library_id, run_id, space_id),
    CONSTRAINT search_result_scope_items_ordinal CHECK (ordinal BETWEEN 1 AND 200)
);
CREATE INDEX search_result_scope_items_page ON carlina.search_result_scope_items (result_id, ordinal);

CREATE FUNCTION carlina.search_result_scope_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'search result scope is immutable' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER search_result_scopes_immutable BEFORE UPDATE ON carlina.search_result_scopes FOR EACH ROW EXECUTE FUNCTION carlina.search_result_scope_immutable();
CREATE TRIGGER search_result_scope_bindings_immutable BEFORE UPDATE ON carlina.search_result_scope_bindings FOR EACH ROW EXECUTE FUNCTION carlina.search_result_scope_immutable();
CREATE TRIGGER search_result_scope_items_immutable BEFORE UPDATE ON carlina.search_result_scope_items FOR EACH ROW EXECUTE FUNCTION carlina.search_result_scope_immutable();

CREATE FUNCTION carlina.reject_search_result_scope_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'search result scope tables may not be truncated' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER search_result_scopes_truncate_guard BEFORE TRUNCATE ON carlina.search_result_scopes EXECUTE FUNCTION carlina.reject_search_result_scope_truncate();
CREATE TRIGGER search_result_scope_bindings_truncate_guard BEFORE TRUNCATE ON carlina.search_result_scope_bindings EXECUTE FUNCTION carlina.reject_search_result_scope_truncate();
CREATE TRIGGER search_result_scope_items_truncate_guard BEFORE TRUNCATE ON carlina.search_result_scope_items EXECUTE FUNCTION carlina.reject_search_result_scope_truncate();

-- Child rows must arrive with the parent in the same transaction. A scope may
-- have zero ranked items, but never an incomplete binding snapshot.
CREATE FUNCTION carlina.validate_search_result_scope_child() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM carlina.search_result_scopes scope
    WHERE scope.result_id=NEW.result_id AND scope.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'search result children require same-transaction scope publication' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER search_result_scope_bindings_insert_guard BEFORE INSERT ON carlina.search_result_scope_bindings FOR EACH ROW EXECUTE FUNCTION carlina.validate_search_result_scope_child();
CREATE TRIGGER search_result_scope_items_insert_guard BEFORE INSERT ON carlina.search_result_scope_items FOR EACH ROW EXECUTE FUNCTION carlina.validate_search_result_scope_child();

-- Any direct deletion/cascade of a binding or selected candidate invalidates
-- the complete scope rather than silently presenting a different result.
CREATE FUNCTION carlina.invalidate_search_result_scope_on_child_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN DELETE FROM carlina.search_result_scopes WHERE result_id=OLD.result_id; RETURN NULL; END; $$;
CREATE TRIGGER search_result_scope_bindings_complete_snapshot AFTER DELETE ON carlina.search_result_scope_bindings FOR EACH ROW EXECUTE FUNCTION carlina.invalidate_search_result_scope_on_child_delete();
CREATE TRIGGER search_result_scope_items_complete_snapshot AFTER DELETE ON carlina.search_result_scope_items FOR EACH ROW EXECUTE FUNCTION carlina.invalidate_search_result_scope_on_child_delete();

CREATE FUNCTION carlina.validate_search_result_scope_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM carlina.search_result_scope_bindings binding WHERE binding.result_id=NEW.result_id) THEN
    RAISE EXCEPTION 'search result scope requires selected bindings' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER search_result_scopes_publication AFTER INSERT ON carlina.search_result_scopes DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_search_result_scope_publication();

COMMENT ON TABLE carlina.search_result_scopes IS 'Private, immutable, session-bound semantic search selectors; browser receives only opaque result_id.';
