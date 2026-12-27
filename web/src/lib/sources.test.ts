import { describe, expect, it, vi } from 'vitest';

import type { Fetcher } from './auth';
import {
  activateSourceSelectionPolicy,
  browseConfiguredLocalDirectories,
  browseNextcloudDirectories,
  continueConfiguredLocalDirectories,
  continueNextcloudDirectories,
  createSource,
  createSourceSelectionPolicy,
  cancelSourcePreparation,
  getLatestSourcePreparation,
  getSourceIntakeActivity,
  getSourcePreparation,
  getSourcePreparationStages,
  getSourceSelectionState,
  listConfiguredLocalRoots,
  listSourceMaterializations,
  listSourceObjects,
  previewSourceSelection,
  removeSource,
  requestSourceMaterialization,
  retrySourcePreparation,
  scanSource,
  startSourcePreparation,
  sourcePermissions,
  type SourceSelectionDefinition
} from './sources';

describe('source API client', () => {
  it('reads the aggregate intake activity without identifiers or a mutation credential', async () => {
    const controller = new AbortController();
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ state: 'partial_ready' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await getSourceIntakeActivity(fetcher, controller.signal);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/source-intake-activity');
    expect(init?.method).toBeUndefined();
    expect(init?.cache).toBe('no-store');
    expect(init?.signal).toBe(controller.signal);
    expect((init?.headers as Record<string, string>)['Accept']).toBe('application/json');
  });

  it('keeps the DAV provider scope in JSON and binds every mutation to CSRF', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ grant: { id: 'source/id' }, created: true }), {
        status: 201,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await createSource(
      {
        kind: 'nextcloud_dav',
        connector_account_id: 'connector/id',
        library_id: 'library/id',
        root_path: '/Photos'
      },
      'csrf-source',
      fetcher
    );
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/sources');
    expect(init?.body).toBe(
      JSON.stringify({
        kind: 'nextcloud_dav',
        connector_account_id: 'connector/id',
        library_id: 'library/id',
        root_path: '/Photos'
      })
    );
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-source');

    await scanSource('source/id', 'csrf-scan', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toContain('source%2Fid/scan');
    expect(init?.method).toBe('POST');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-scan');

    await removeSource('source/id', 'csrf-remove', fetcher);
    [, init] = vi.mocked(fetcher).mock.calls[2];
    expect(init?.method).toBe('DELETE');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-remove');
  });

  it('uses only configured local root IDs and drops server-only root fields', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(
        JSON.stringify({
          roots: [
            {
              id: 'family-photos',
              label: 'Family photos',
              fingerprint: 'should-not-reach-the-ui',
              path: '/operator/private/photos'
            }
          ]
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    const roots = await listConfiguredLocalRoots(fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe('/api/v1/sources/local-roots');
    expect(roots).toEqual({ roots: [{ id: 'family-photos', label: 'Family photos' }] });
    expect(roots.roots[0]).not.toHaveProperty('fingerprint');
    expect(roots.roots[0]).not.toHaveProperty('path');

    const createFetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ binding: { id: 'source/id' }, created: true }), {
        status: 201,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await createSource(
      { kind: 'local_readonly', library_id: 'library/id', root_id: 'family-photos', root_path: '/' },
      'csrf-local',
      createFetcher
    );
    const [url, init] = vi.mocked(createFetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/sources');
    expect(init?.body).toBe(
      JSON.stringify({ kind: 'local_readonly', library_id: 'library/id', root_id: 'family-photos', root_path: '/' })
    );
    expect(init?.body).not.toContain('fingerprint');
    expect(init?.body).not.toContain('/operator/private');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-local');
  });

  it('browses configured local-root descendants with strict path/cursor bodies and safe pagination', async () => {
    const controller = new AbortController();
    const responses = [
      {
        path: '/',
        directories: [{ name: '2026', path: '/2026', host_path: '/operator/private/2026' }],
        next_cursor: 'opaque-next'
      },
      {
        path: '/',
        directories: [{ name: '2025', path: '/2025' }],
        previous_cursor: 'opaque-previous'
      }
    ];
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(responses.shift()), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );

    await expect(
      browseConfiguredLocalDirectories('family-photos', '/', 'csrf-local-directories', fetcher, {
        signal: controller.signal
      })
    ).resolves.toEqual({
      path: '/',
      directories: [{ name: '2026', path: '/2026' }],
      next_cursor: 'opaque-next'
    });
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/sources/local-roots/family-photos/directories');
    expect(init?.body).toBe(JSON.stringify({ path: '/' }));
    expect(init?.signal).toBe(controller.signal);
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-local-directories');

    await expect(
      continueConfiguredLocalDirectories('family-photos', 'opaque-next', 'csrf-local-directories', fetcher, {
        signal: controller.signal
      })
    ).resolves.toEqual({
      path: '/',
      directories: [{ name: '2025', path: '/2025' }],
      previous_cursor: 'opaque-previous'
    });
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toBe('/api/v1/sources/local-roots/family-photos/directories');
    expect(init?.body).toBe(JSON.stringify({ cursor: 'opaque-next' }));
    expect(init?.body).not.toContain('path');
    expect(init?.signal).toBe(controller.signal);
  });

  it('preserves explicit stale-cursor and oversized-page API semantics for picker recovery', async () => {
    const staleFetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ error: { code: 'source_directory_cursor_stale', message: 'refresh' } }), {
        status: 410,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await expect(
      continueConfiguredLocalDirectories('family-photos', 'expired', 'csrf-local', staleFetcher)
    ).rejects.toMatchObject({ status: 410, code: 'source_directory_cursor_stale' });

    const oversizedFetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ error: { code: 'source_directory_page_too_large', message: 'type a path' } }), {
        status: 413,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await expect(
      browseConfiguredLocalDirectories('family-photos', '/', 'csrf-local', oversizedFetcher)
    ).rejects.toMatchObject({ status: 413, code: 'source_directory_page_too_large' });
  });

  it('browses one bounded Nextcloud directory page with CSRF and omits extra DAV metadata', async () => {
    const controller = new AbortController();
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(
        JSON.stringify({
          path: '/Photos',
          directories: [
            {
              name: '2026',
              path: '/Photos/2026',
              etag: 'not-for-the-picker',
              server_url: 'https://private.example.test'
            }
          ],
          next_cursor: 'opaque-next',
          previous_cursor: 'opaque-previous',
          remote_dav_metadata: { href: '/remote.php/dav/files/user/Photos' }
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    await expect(
      browseNextcloudDirectories('connector/id', '/Photos', 'csrf-directories', fetcher, {
        signal: controller.signal
      })
    ).resolves.toEqual({
      path: '/Photos',
      directories: [{ name: '2026', path: '/Photos/2026' }],
      next_cursor: 'opaque-next',
      previous_cursor: 'opaque-previous'
    });

    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/connectors/nextcloud/connector%2Fid/directories');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBe(JSON.stringify({ path: '/Photos' }));
    expect(init?.signal).toBe(controller.signal);
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-directories');
  });

  it('continues one opaque directory snapshot without sending a path', async () => {
    const controller = new AbortController();
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({
        path: '/Photos',
        directories: [{ name: '2030', path: '/Photos/2030' }],
        previous_cursor: 'opaque-previous'
      }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    );
    await expect(continueNextcloudDirectories('connector/id', 'opaque-next', 'csrf-directories', fetcher, {
      signal: controller.signal
    })).resolves.toEqual({
      path: '/Photos',
      directories: [{ name: '2030', path: '/Photos/2030' }],
      previous_cursor: 'opaque-previous'
    });
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/connectors/nextcloud/connector%2Fid/directories');
    expect(init?.body).toBe(JSON.stringify({ cursor: 'opaque-next' }));
    expect(init?.signal).toBe(controller.signal);
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-directories');
  });

  it('mirrors provider and role action gates before invoking source mutations', () => {
    const localOwnerAdmin = sourcePermissions({
      kind: 'local_readonly',
      systemRole: 'admin',
      membershipRole: 'owner'
    });
    expect(localOwnerAdmin).toMatchObject({
      canBrowse: true,
      canCreate: true,
      canManageSelection: true,
      canMaterialize: true,
      canRevoke: true,
      canScan: true
    });

    const localManagerAdmin = sourcePermissions({
      kind: 'local_readonly',
      systemRole: 'admin',
      membershipRole: 'manager'
    });
    expect(localManagerAdmin.canCreate).toBe(true);
    expect(localManagerAdmin.canRevoke).toBe(true);

    const localManagerUser = sourcePermissions({
      kind: 'local_readonly',
      systemRole: 'user',
      membershipRole: 'manager'
    });
    expect(localManagerUser).toMatchObject({
      canCreate: false,
      canManageSelection: true,
      canMaterialize: true,
      canRevoke: false,
      canScan: true
    });

    const localContributorAdmin = sourcePermissions({
      kind: 'local_readonly',
      systemRole: 'admin',
      membershipRole: 'contributor'
    });
    expect(localContributorAdmin).toMatchObject({
      canBrowse: true,
      canCreate: false,
      canManageSelection: false,
      canMaterialize: true,
      canRevoke: false,
      canScan: true
    });

    const localViewerAdmin = sourcePermissions({
      kind: 'local_readonly',
      systemRole: 'admin',
      membershipRole: 'viewer'
    });
    expect(localViewerAdmin).toMatchObject({
      canBrowse: true,
      canCreate: false,
      canManageSelection: false,
      canMaterialize: false,
      canRevoke: false,
      canScan: false
    });

    const localOwnerUser = sourcePermissions({
      kind: 'local_readonly',
      systemRole: 'user',
      membershipRole: 'owner'
    });
    expect(localOwnerUser).toMatchObject({
      canCreate: false,
      canManageSelection: true,
      canRevoke: false,
      canScan: true,
      canMaterialize: true
    });

    const unavailableLocalAdmin = sourcePermissions({
      kind: 'local_readonly',
      systemRole: 'admin',
      membershipRole: 'owner',
      runtimeAvailable: false
    });
    expect(unavailableLocalAdmin).toMatchObject({
      canBrowse: false,
      canCreate: true,
      canManageSelection: false,
      canMaterialize: false,
      canRevoke: true,
      canScan: false
    });

    const davContributor = sourcePermissions({
      kind: 'nextcloud_dav',
      systemRole: 'user',
      membershipRole: 'contributor',
      connectorOwned: true
    });
    expect(davContributor).toMatchObject({
      canBrowse: true,
      canCreate: true,
      canManageSelection: false,
      canMaterialize: true,
      canRevoke: true,
      canScan: true
    });

    const davOwnerWithoutConnector = sourcePermissions({
      kind: 'nextcloud_dav',
      systemRole: 'admin',
      membershipRole: 'owner',
      connectorOwned: false
    });
    expect(davOwnerWithoutConnector).toMatchObject({
      canBrowse: false,
      canCreate: true,
      canManageSelection: false,
      canMaterialize: false,
      canRevoke: false,
      canScan: false
    });
  });

  it('keeps discovery and source management available while inaccessible photographs stay hidden', () => {
    const actions = sourcePermissions({
      kind: 'nextcloud_dav',
      systemRole: 'user',
      membershipRole: 'owner',
      connectorOwned: true,
      state: 'inaccessible'
    });
    expect(actions).toMatchObject({
      canBrowse: false,
      canMaterialize: false,
      canManageSelection: true,
      canScan: true,
      canRevoke: true
    });
  });

  it('bounds object listing through an encoded query', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ objects: [] }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await listSourceObjects('source/id', 25, fetcher);
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).toBe(
      '/api/v1/sources/source%2Fid/objects?limit=25'
    );
  });

  it('encodes materialization identities and protects the request with CSRF', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ materializations: [], materialization: {}, created: true }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await listSourceMaterializations('source/id', 'object/id', 7, fetcher);
    const [url] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe(
      '/api/v1/sources/source%2Fid/objects/object%2Fid/materializations?limit=7'
    );

    await requestSourceMaterialization('source/id', 'object/id', 'csrf-cache', fetcher);
    const [requestURL, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(requestURL)).toBe(
      '/api/v1/sources/source%2Fid/objects/object%2Fid/materializations'
    );
    expect(init?.method).toBe('POST');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-cache');
  });

  it('uses the aggregate-only source preparation contract with encoded identities and CSRF', async () => {
    const preparation = {
      id: 'preparation/id',
      scan_id: 'scan/id',
      state: 'queued' as const,
      eligible_count: 250,
      processed_count: 0,
      enqueued_count: 0,
      replayed_count: 0,
      skipped_count: 0,
      run_revision: 1,
      created_at: '2026-08-14T00:00:00Z',
      updated_at: '2026-08-14T00:00:00Z'
    };
    const responses = [
      { preparation, created: true },
      preparation,
      preparation,
      { ...preparation, state: 'cancelled' },
      { ...preparation, state: 'queued', run_revision: 2 }
    ];
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(responses.shift()), {
        status: 202,
        headers: { 'Content-Type': 'application/json' }
      })
    );

    await startSourcePreparation('source/id', 'scan/id', 'csrf-start', fetcher);
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/preparations');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBe(JSON.stringify({ scan_id: 'scan/id' }));
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-start');

    await getSourcePreparation('source/id', 'preparation/id', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/preparations/preparation%2Fid');
    expect(init?.method).toBeUndefined();

    await getLatestSourcePreparation('source/id', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[2];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/preparations/latest');
    expect(init?.method).toBeUndefined();

    await cancelSourcePreparation('source/id', 'preparation/id', 'csrf-cancel', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[3];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/preparations/preparation%2Fid/cancel');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBeUndefined();
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-cancel');

    await retrySourcePreparation('source/id', 'preparation/id', 'csrf-retry', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[4];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/preparations/preparation%2Fid/retry');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBeUndefined();
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-retry');
  });

  it('reads exact source preparation stages with an encoded path, no body/query, no-store, and abort support', async () => {
    const preparation = {
      id: 'preparation/id',
      scan_id: 'scan/id',
      state: 'enqueued' as const,
      eligible_count: 3,
      processed_count: 3,
      enqueued_count: 3,
      replayed_count: 0,
      skipped_count: 0,
      run_revision: 1,
      created_at: '2026-08-14T00:00:00Z',
      updated_at: '2026-08-14T00:00:00Z'
    };
    const response = {
      preparation,
      projection_state: 'clean' as const,
      queued: 1,
      cached: 2,
      inspecting: 1,
      catalogue_ready: 1,
      failed: 0
    };
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(response), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    const controller = new AbortController();

    await expect(
      getSourcePreparationStages('source/id', 'preparation/id', fetcher, { signal: controller.signal })
    ).resolves.toEqual(response);

    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/preparations/preparation%2Fid/stages');
    expect(init?.method).toBeUndefined();
    expect(init?.body).toBeUndefined();
    expect(init?.signal).toBe(controller.signal);
    expect(init?.cache).toBe('no-store');
    expect(String(url)).not.toContain('?');
  });

  it('uses encoded source and policy identifiers for selection state and mutations', async () => {
    const policy = {
      id: 'policy/id',
      source_binding_id: 'source/id',
      version: 2,
      name: 'Photos without cache',
      default_action: 'include' as const,
      case_mode: 'sensitive' as const,
      digest: 'a'.repeat(64),
      rules: [{ ordinal: 0, action: 'exclude' as const, matcher: 'prefix' as const, pattern: '/cache' }],
      created_by: 'user/id',
      created_at: '2026-08-09T20:00:00Z'
    };
    const state = {
      grant_id: 'source/id',
      source_binding_id: 'source/id',
      state: 'active',
      selection_generation: 2,
      active_policy: policy,
      policies: [policy],
      activated_at: '2026-08-09T20:00:00Z'
    };
    const evaluation = {
      included: 1,
      excluded: 2,
      changed: 2,
      hidden: 2,
      reactivated: 0,
      evaluated: 3,
      truncated: false
    };
    const preview = {
      definition: {
        name: 'Photos without cache',
        default_action: 'include' as const,
        case_mode: 'sensitive' as const,
        rules: [{ action: 'exclude' as const, matcher: 'prefix' as const, pattern: '/cache' }]
      },
      digest: 'a'.repeat(64),
      caller_decisions: [{ path: '/cache/image.jpg', action: 'exclude' as const, included: false, winning_rule: policy.rules[0] }],
      inventory_samples: [{ source_object_id: 'object/id', decision: { path: '/cache/image.jpg', action: 'exclude' as const, included: false, winning_rule: policy.rules[0] }, previous_action: 'include' as const }],
      evaluation
    };
    const responses = [state, { policy, created: true }, preview, { state, activated: true, previous_policy_id: 'previous/id', evaluation }];
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify(responses.shift()), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    const definition: SourceSelectionDefinition = {
      name: 'Photos without cache',
      default_action: 'include',
      case_mode: 'sensitive',
      rules: [{ action: 'exclude', matcher: 'prefix', pattern: '/cache' }]
    };

    const receivedState = await getSourceSelectionState('source/id', fetcher);
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/selection');
    expect(init?.method).toBeUndefined();
    expect(receivedState).toEqual(state);

    const created = await createSourceSelectionPolicy('source/id', definition, 'csrf-create', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/selection');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBe(JSON.stringify({ definition }));
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-create');
    expect(created.policy.digest).toBe(policy.digest);

    const receivedPreview = await previewSourceSelection(
      'source/id',
      { definition, samples: ['/one.jpg', '/cache/two.jpg'] },
      'csrf-preview',
      fetcher
    );
    [url, init] = vi.mocked(fetcher).mock.calls[2];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/selection/preview');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBe(
      JSON.stringify({ definition, samples: ['/one.jpg', '/cache/two.jpg'] })
    );
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-preview');
    expect(receivedPreview.caller_decisions[0]).toEqual(preview.caller_decisions[0]);
    expect(receivedPreview.evaluation).toEqual(evaluation);

    const activation = await activateSourceSelectionPolicy('source/id', 'policy/id', 'csrf-activate', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[3];
    expect(String(url)).toBe('/api/v1/sources/source%2Fid/selection/policy%2Fid/activate');
    expect(init?.method).toBe('POST');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-activate');
    expect(activation).toEqual({ state, activated: true, previous_policy_id: 'previous/id', evaluation });
  });
});
