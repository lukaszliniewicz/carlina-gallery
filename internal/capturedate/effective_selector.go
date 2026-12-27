// Package capturedate owns the current capture-date authority shared by
// catalogue projections. It deliberately exposes the exact alias contract so
// consumers cannot fork date precedence while adding a new surface.
package capturedate

// EffectiveSelectorVersion changes when immutable capture-fact precedence
// changes. Surrounding cursor/cache domains must bind it explicitly.
const EffectiveSelectorVersion = "capture-effective-v3"

// EffectiveSelectorSQL is the single current capture-date projection used by
// Timeline, Folders, and Places. The surrounding query must provide `asset`
// and `revision` aliases and has already joined current membership.
const EffectiveSelectorSQL = `
	LEFT JOIN carlina.capture_timezone_policy_states AS capture_policy_state
	  ON capture_policy_state.library_id = asset.library_id
	LEFT JOIN carlina.capture_timezone_policy_revisions AS capture_policy
	  ON capture_policy.policy_revision_id = capture_policy_state.active_policy_revision_id
	 AND capture_policy.library_id = asset.library_id
	LEFT JOIN LATERAL (
		SELECT candidate.captured_at, candidate.captured_local, candidate.capture_provenance,
			candidate.capture_timezone, candidate.precision, candidate.offset_minutes
		FROM (
			-- A user correction is separate append-only authority. Its active
			-- state survives revision replacement, while each command records the
			-- exact current revision it observed under the mutation fence. Keep the
			-- state/revision lookup correlated here so PostgreSQL uses their asset
			-- and primary-key indexes instead of repeatedly scanning small history.
			SELECT capture_correction.resolved_at AS captured_at,
				capture_correction.captured_local,
				'user_correction'::text AS capture_provenance,
				NULL::text AS capture_timezone, 'second'::text AS precision,
				capture_correction.offset_minutes, 0 AS precedence
			FROM carlina.capture_date_correction_states AS capture_correction_state
			JOIN carlina.capture_date_correction_revisions AS capture_correction
			  ON capture_correction.correction_revision_id = capture_correction_state.active_correction_revision_id
			 AND capture_correction.asset_id = capture_correction_state.asset_id
			 AND capture_correction.library_id = capture_correction_state.library_id
			WHERE capture_correction_state.asset_id = asset.asset_id
			  AND capture_correction_state.library_id = asset.library_id
			  AND capture_correction.operation IN ('set', 'restore')

			UNION ALL
			-- An EXIF offset is authoritatively resolved at inspection time.
			SELECT fact.resolved_at AS captured_at, fact.captured_local,
				'exif_offset'::text AS capture_provenance, NULL::text AS capture_timezone,
				fact.precision, fact.offset_minutes, 10 AS precedence
			FROM carlina.asset_revision_date_facts AS fact
			WHERE fact.revision_id = revision.revision_id
			  AND fact.asset_id = revision.asset_id AND fact.library_id = revision.library_id
			  AND fact.source = 'exif' AND fact.rule_version = 'exif-original-v1'
			  AND fact.status = 'resolved'

			UNION ALL
			-- Active policy results are bound to the exact immutable EXIF fact.
			SELECT result.resolved_at, fact.captured_local,
				'exif_timezone_resolved'::text, capture_policy.canonical_zone,
				fact.precision, NULL::smallint, 20
			FROM carlina.asset_revision_date_facts AS fact
			JOIN carlina.capture_timezone_policy_results AS result
			  ON result.policy_revision_id = capture_policy_state.active_policy_revision_id
			 AND result.fact_revision_id = fact.revision_id AND result.asset_id = fact.asset_id
			 AND result.library_id = fact.library_id AND result.source = fact.source
			 AND result.rule_version = fact.rule_version AND result.status = 'resolved'
			WHERE fact.revision_id = revision.revision_id
			  AND fact.asset_id = revision.asset_id AND fact.library_id = revision.library_id
			  AND fact.source = 'exif' AND fact.rule_version = 'exif-original-v1'
			  AND fact.status = 'unresolved_local'

			UNION ALL
			-- Keep migration-27 compatibility ahead of new filename guesses.
			SELECT fact.resolved_at, fact.captured_local,
				'legacy_resolved'::text, NULL::text, fact.precision, NULL::smallint, 30
			FROM carlina.asset_revision_date_facts AS fact
				WHERE fact.revision_id = revision.revision_id
				  AND fact.asset_id = revision.asset_id AND fact.library_id = revision.library_id
				  AND fact.source = 'legacy' AND fact.rule_version = 'legacy-capture-v1'
				  AND fact.status = 'resolved'

				UNION ALL
				-- Preserve the released compact-column contract for rows created by
				-- old tooling or restored fixtures that predate the immutable fact.
				-- A real immutable legacy/EXIF fact always wins above this fallback.
				SELECT revision.captured_at, revision.captured_local,
					'legacy_resolved'::text, NULL::text, 'second'::text, NULL::smallint, 35
				WHERE revision.captured_at IS NOT NULL

				UNION ALL
			-- Filename wall time is eligible only under the active immutable v2 scope.
			SELECT result.resolved_at, fact.captured_local,
				'filename_timezone_resolved'::text, capture_policy.canonical_zone,
				fact.precision, NULL::smallint, 40
			FROM carlina.asset_revision_date_facts AS fact
			JOIN carlina.capture_timezone_policy_results AS result
			  ON result.policy_revision_id = capture_policy_state.active_policy_revision_id
			 AND result.fact_revision_id = fact.revision_id AND result.asset_id = fact.asset_id
			 AND result.library_id = fact.library_id AND result.source = fact.source
			 AND result.rule_version = fact.rule_version AND result.status = 'resolved'
			WHERE capture_policy.interpretation_scope = 'exif-filename-v2'
			  AND fact.revision_id = revision.revision_id
			  AND fact.asset_id = revision.asset_id AND fact.library_id = revision.library_id
			  AND fact.source = 'filename' AND fact.rule_version = 'filename-date-v1'
			  AND fact.status = 'unresolved_local'

			UNION ALL
			SELECT fact.resolved_at, NULL::timestamp without time zone,
				'source_modified'::text, NULL::text, fact.precision, NULL::smallint, 50
			FROM carlina.asset_revision_date_facts AS fact
			WHERE fact.revision_id = revision.revision_id
			  AND fact.asset_id = revision.asset_id AND fact.library_id = revision.library_id
			  AND fact.source = 'source' AND fact.rule_version = 'source-modified-v1'
			  AND fact.status = 'resolved'

			UNION ALL
			-- Unresolved EXIF is descriptive only and follows every resolved choice.
			SELECT NULL::timestamptz, fact.captured_local,
				CASE result.status
					WHEN 'ambiguous' THEN 'exif_timezone_ambiguous'
					WHEN 'nonexistent' THEN 'exif_timezone_nonexistent'
					ELSE 'exif_local_unresolved'
				END,
				CASE WHEN result.status IS NOT NULL THEN capture_policy.canonical_zone ELSE NULL END,
				fact.precision, NULL::smallint, 100
			FROM carlina.asset_revision_date_facts AS fact
			LEFT JOIN carlina.capture_timezone_policy_results AS result
			  ON result.policy_revision_id = capture_policy_state.active_policy_revision_id
			 AND result.fact_revision_id = fact.revision_id AND result.asset_id = fact.asset_id
			 AND result.library_id = fact.library_id AND result.source = fact.source
			 AND result.rule_version = fact.rule_version
			WHERE fact.revision_id = revision.revision_id
			  AND fact.asset_id = revision.asset_id AND fact.library_id = revision.library_id
			  AND fact.source = 'exif' AND fact.rule_version = 'exif-original-v1'
			  AND fact.status = 'unresolved_local'

				UNION ALL
				-- This v2-only provenance keeps local precision attributable without
				-- allowing an unresolved wall clock into UTC ordering or ranges.
				SELECT NULL::timestamptz, fact.captured_local,
					'filename_local_unresolved'::text, NULL::text,
					fact.precision, NULL::smallint, 110
			FROM carlina.asset_revision_date_facts AS fact
			WHERE capture_policy.interpretation_scope = 'exif-filename-v2'
			  AND fact.revision_id = revision.revision_id
			  AND fact.asset_id = revision.asset_id AND fact.library_id = revision.library_id
			  AND fact.source = 'filename' AND fact.rule_version = 'filename-date-v1'
			  AND fact.status = 'unresolved_local'
		) AS candidate
		ORDER BY candidate.precedence
		LIMIT 1
	) AS capture_effective ON TRUE
`
