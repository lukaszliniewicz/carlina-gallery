import { describe, expect, it } from 'vitest';

import type { Membership } from './auth';
import type { BackgroundPregenerationStatus } from './background-pregeneration';
import type { LibraryDerivativePreparationStatus } from './library-derivative-preparation';
import { buildPreparationActivityRows } from './preparation-activity';
import type { SourceBinding, SourcePreparation, SourcePreparationStages } from './sources';

const membership: Membership = {
  library_id: 'library-one',
  library_key: 'one',
  library_name: 'One',
  role: 'owner',
  location_precision: 'exact',
  revision: 1
};

const source: SourceBinding = {
  id: 'source-one',
  source_binding_id: 'source-one',
  library_id: membership.library_id,
  library_key: membership.library_key,
  library_name: membership.library_name,
  kind: 'nextcloud_dav',
  state: 'active',
  runtime_available: true,
  revision: 1,
  authority_revision: 1,
  created_at: '2026-08-26T00:00:00Z',
  updated_at: '2026-08-26T00:00:00Z',
  next_reconcile_at: '2026-08-27T00:00:00Z',
  reconcile_generation: 1,
  connector_account_id: 'connector-one',
  connector_display_name: 'Nextcloud',
  connector_login_name: 'person',
  root_path: '/private/path',
  root_reference: 'private-reference',
  latest_scan: {
    id: 'scan-one',
    source_binding_id: 'source-one',
    state: 'completed',
    pending_directories: 0,
    directories_processed: 12,
    objects_seen: 1000,
    ignored_seen: 2,
    created_at: '2026-08-26T00:00:00Z',
    updated_at: '2026-08-26T00:00:00Z',
    completed_at: '2026-08-26T00:01:00Z'
  }
};

const sourcePreparation: SourcePreparation = {
  id: 'preparation-one',
  scan_id: 'scan-one',
  state: 'enqueued',
  eligible_count: 990,
  processed_count: 990,
  enqueued_count: 900,
  replayed_count: 80,
  skipped_count: 10,
  run_revision: 1,
  created_at: '2026-08-26T00:00:00Z',
  updated_at: '2026-08-26T00:02:00Z',
  completed_at: '2026-08-26T00:02:00Z'
};

const sourcePreparationStages: SourcePreparationStages = {
  preparation: sourcePreparation,
  projection_state: 'clean',
  queued: 2,
  cached: 970,
  inspecting: 4,
  catalogue_ready: 960,
  failed: 1
};

const historical: LibraryDerivativePreparationStatus = {
  generation: 3,
  run: {
    state: 'completed',
    progress: {
      examined: 1000,
      frozen: 900,
      processed: 900,
      scheduled: 850,
      already_ready: 20,
      stale: 10,
      ineligible: 20
    },
    execution: {
      state: 'clean',
      queued: 6,
      running: 2,
      partial: 1,
      completed: 841,
      failed: 0,
      superseded: 0
    }
  }
};

const background: BackgroundPregenerationStatus = {
  generation: 2,
  mode: 'selected',
  recipes: ['micro', 'dense', 'catalogue', 'lightbox'],
  formats: ['avif', 'jpeg'],
  recent_days: 30,
  recent_limit: 1000,
  lightbox_recent_limit: 100,
  max_outstanding: 64,
  max_schedule_per_pass: 2
};

function rows(overrides: Partial<Parameters<typeof buildPreparationActivityRows>[0]> = {}) {
  return buildPreparationActivityRows({
    memberships: [membership],
    sources: [source],
    sourcePreparationStates: { [source.id]: { state: 'ready', preparation: sourcePreparation } },
    sourcePreparationStageStates: { [source.id]: { state: 'clean', stages: sourcePreparationStages } },
    historicalStates: { [membership.library_id]: { state: 'ready', status: historical } },
    backgroundStates: { [membership.library_id]: { state: 'ready', status: background } },
    historicalEnabled: true,
    sourcesEnabled: true,
    ...overrides
  });
}

describe('preparation activity projection', () => {
  it('keeps source accounting, historical scheduling/rendering, and background configuration distinct', () => {
    const result = rows();
    expect(result).toHaveLength(3);
    expect(result[0]?.detail).toContain('Discovery observed 1000 records.');
    expect(result[0]?.detail).toContain('accounted for all selected photos');
    expect(result[0]?.detail).toContain('previews may still be processing');
    expect(result[1]?.detail).toContain('scheduling and classification finished');
    expect(result[1]?.detail).toContain('6 queued, 2 running, and 1 partial');
    expect(result[1]?.detail).toContain('do not mean photos are ready');
    expect(result[2]?.detail).toContain('configured for selected');
    expect(result[2]?.detail).toContain('not a claim that work is active or complete');
    expect(result.map((row) => row.detail).join(' ')).not.toMatch(/%|\bETA\b|caught up/i);
  });

  it('withholds execution counts while the historical projection is refreshing', () => {
    const refreshing: LibraryDerivativePreparationStatus = {
      ...historical,
      run: {
        ...historical.run!,
        execution: {
          state: 'refreshing',
          queued: 0,
          running: 0,
          partial: 0,
          completed: 0,
          failed: 0,
          superseded: 0
        }
      }
    };
    const detail = rows({ historicalStates: { [membership.library_id]: { state: 'ready', status: refreshing } } })[1]?.detail;
    expect(detail).toContain('counts are being revalidated');
    expect(detail).toContain('no progress or readiness claim');
    expect(detail).not.toContain('0 queued');
  });

  it('describes clean source-stage evidence as overlapping facts, not readiness progress', () => {
    const detail = rows()[0]?.detail;
    expect(detail).toContain('2 queued, 970 cached, 4 being inspected, 960 Catalogue-ready, and 1 failed');
    expect(detail).toContain('can overlap');
    expect(detail).toContain('not a percentage, total, or final-readiness measure');
    expect(detail).toContain('current metadata and source visibility for ordinary browsing, not derivative readiness');
  });

  it('withholds source-stage counts while refreshing and never treats zero as evidence', () => {
    const detail = rows({
      sourcePreparationStageStates: {
        [source.id]: {
          state: 'refreshing',
          stages: { ...sourcePreparationStages, projection_state: 'refreshing', queued: 0, cached: 0, inspecting: 0, catalogue_ready: 0, failed: 0 }
        }
      }
    })[0]?.detail;
    expect(detail).toContain('being recalculated');
    expect(detail).toContain('counts are withheld');
    expect(detail).not.toContain('0 queued');
    expect(detail).not.toContain('Catalogue-ready means');
  });

  it.each([
    ['loading', 'is loading'],
    ['unavailable', 'is unavailable']
  ] as const)('describes source-stage %s without retaining old counts', (state, wording) => {
    const detail = rows({
      sourcePreparationStageStates: { [source.id]: { state } }
    })[0]?.detail;
    expect(detail).toContain(`Current stage evidence ${wording}`);
    expect(detail).not.toContain('970 cached');
  });

  it.each([
    ['off', 'configured Off'],
    ['policy_refinement', 'Follow and refine is configured'],
    ['policy', 'configured to follow the image policy'],
    ['selected', 'configured for selected'],
    ['all', 'configured for all policy-authorized']
  ] as const)('describes background mode %s only as configuration', (mode, wording) => {
    const status: BackgroundPregenerationStatus = {
      ...background,
      mode,
      recipes: mode !== 'selected' ? [] : background.recipes,
      formats: mode !== 'selected' ? [] : background.formats
    };
    const detail = rows({ backgroundStates: { [membership.library_id]: { state: 'ready', status } } })[2]?.detail;
    expect(detail).toContain(wording);
    expect(detail).not.toMatch(/currently preparing|completed all|caught up/i);
  });

  it('mentions the bounded lightbox set only when the selected profile includes it', () => {
    const withoutLightbox: BackgroundPregenerationStatus = {
      ...background,
      recipes: ['micro', 'dense', 'catalogue'],
      lightbox_recent_limit: 100
    };
    const detail = rows({ backgroundStates: { [membership.library_id]: { state: 'ready', status: withoutLightbox } } })[2]?.detail;
    expect(detail).not.toContain('lightbox previews');
  });

  it('does not copy private source presentation fields into a summary row', () => {
    const row = rows()[0]!;
    expect(`${row.title} ${row.detail}`).not.toContain(source.root_path);
    expect(`${row.title} ${row.detail}`).not.toContain(source.root_reference);
    expect(row.targetID).toBe('source-settings');
  });

  it('refuses to attribute a preparation to a different discovery scan', () => {
    const mismatched = { ...sourcePreparation, scan_id: 'older-scan' };
    const detail = rows({
      sourcePreparationStates: { [source.id]: { state: 'ready', preparation: mismatched } }
    })[0]?.detail;
    expect(detail).toContain('loading for the current discovery');
    expect(detail).not.toContain('accounted for all');
  });

  it('distinguishes loading, unavailable, and authoritative absence', () => {
    const loading = rows({ sourcePreparationStates: { [source.id]: { state: 'loading' } } })[0]?.detail;
    const unavailable = rows({ sourcePreparationStates: { [source.id]: { state: 'unavailable' } } })[0]?.detail;
    const none = rows({ sourcePreparationStates: { [source.id]: { state: 'none' } } })[0]?.detail;
    expect(loading).toContain('is loading');
    expect(unavailable).toContain('is unavailable');
    expect(none).toContain('has not been started');

    const historicalUnavailable = rows({
      historicalStates: { [membership.library_id]: { state: 'unavailable' } }
    })[1]?.detail;
    const backgroundUnavailable = rows({
      backgroundStates: { [membership.library_id]: { state: 'unavailable' } }
    })[2]?.detail;
    expect(historicalUnavailable).toContain('status is unavailable');
    expect(backgroundUnavailable).toContain('configuration is unavailable');
  });

  it('omits inaccessible domains supplied as empty, capability-gated inputs', () => {
    expect(rows({ memberships: [], sources: [], historicalEnabled: false, sourcesEnabled: false })).toEqual([]);
    expect(rows({ memberships: [], historicalEnabled: false })).toHaveLength(1);
  });

  it('reports captured photo readiness instead of inferring it from completed scheduling', () => {
    const readiness = {
      state: 'clean' as const, phase: 'completed_with_issues' as const,
      cohort_closed: true, total: 900, initial_ready: 899, final_ready: 898,
      pending: 0, failed: 1, stale: 1
    };
    const detail = rows({ historicalStates: {
      [membership.library_id]: { state: 'ready', status: { ...historical, run: { ...historical.run!, readiness } } }
    } })[1]?.detail;
    expect(detail).toContain('898 have selected formats ready');
    expect(detail).toContain('1 need retry');
    expect(detail).toContain('1 changed or are no longer eligible');
    expect(detail).not.toContain('all selected previews are ready');
    const refreshing = rows({ historicalStates: {
      [membership.library_id]: { state: 'ready', status: { ...historical, run: { ...historical.run!, readiness: { ...readiness, state: 'refreshing', initial_ready: 0, final_ready: 0, failed: 0, stale: 0 } } } }
    } })[1]?.detail;
    expect(refreshing).toContain('Checking current preview readiness');
    expect(refreshing).not.toContain('selected formats ready');
  });
});
