import { describe, expect, it, vi } from 'vitest';

import {
  canContinueInitialLibraryAIOnboarding,
  canCreateInitialLibrary,
  cancelNextcloudFlow,
  createInitialLibrary,
  createUser,
  disconnectNextcloud,
  getOnboardingLibraryPreview,
  getOnboardingStatus,
  getPublicConfig,
  getSession,
  issueMapFilter,
  isOnboardingLibraryPreview,
  login,
  logout,
  pollNextcloudFlow,
  revokeMembership,
  setMembership,
  skipOptionalAIOnboarding,
  startNextcloudFlow,
  type Fetcher
} from './auth';
import { normalizeCatalogSelector } from './catalog-query';

describe('identity API client', () => {
  it('retains a text selector8 when creating a map filter', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ filter_token: 'opaque-filter-token', expires_at: '2026-10-29T12:00:00Z' }), { status: 201, headers: { 'Content-Type': 'application/json' } }));
    const normalized = normalizeCatalogSelector({ text: 'garden' });
    expect(normalized).not.toHaveProperty('error');
    if ('error' in normalized) return;
    await issueMapFilter([], normalized.selector, 'csrf-token', fetcher);
    expect(JSON.parse(String(vi.mocked(fetcher).mock.calls[0][1]?.body))).toEqual({ library_ids: [], selector: { version: 8, scalar: { text_terms: ['garden'] }, sort: 'capture_newest' } });
  });
  it('issues a map token with the normalized v7 selector and no URL authority', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({
      filter_token: 'opaque-filter-token',
      expires_at: '2026-08-26T12:00:00Z'
    }), { status: 201, headers: { 'Content-Type': 'application/json' } }));
    const selector = normalizeCatalogSelector({ q: '  mountain  ', sort: 'filename_ascending' });
    expect(selector).not.toHaveProperty('error');
    if ('error' in selector) return;
    await expect(issueMapFilter(
      ['BBBBBBBB-BBBB-4BBB-8BBB-BBBBBBBBBBBB', 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa'],
      selector.selector,
      'csrf-token',
      fetcher
    )).resolves.toMatchObject({ filter_token: 'opaque-filter-token' });
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toBe('/api/v1/maps/filter');
    expect(init).toEqual(expect.objectContaining({
      method: 'POST',
      body: JSON.stringify({
        library_ids: ['BBBBBBBB-BBBB-4BBB-8BBB-BBBBBBBBBBBB', 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa'],
        selector: selector.selector
      })
    }));
    expect(String(url)).not.toMatch(/(?:mountain|filename|library_id)/i);
  });
  it('reads the public runtime settings capability', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(
        JSON.stringify({
          product_name: 'Carlina Gallery',
          environment: 'test',
          authentication_enabled: true,
          nextcloud_linking_enabled: false,
          source_management_enabled: false,
          gallery_enabled: true,
          runtime_settings_enabled: true,
          browser_upload_enabled: true,
          capture_timezone_enabled: true,
          capture_date_correction_enabled: true,
          capture_date_candidate_backfill_enabled: true,
          taxonomy_tags_enabled: true,
          albums_enabled: true,
          album_covers_enabled: true,
          album_captions_enabled: true,
          album_reorder_enabled: true
        }),
        { headers: { 'Content-Type': 'application/json' } }
      )
    );
    await expect(getPublicConfig(fetcher)).resolves.toMatchObject({
      runtime_settings_enabled: true,
      browser_upload_enabled: true,
      capture_timezone_enabled: true,
      capture_date_correction_enabled: true,
      capture_date_candidate_backfill_enabled: true,
      albums_enabled: true,
      album_covers_enabled: true,
      album_captions_enabled: true,
      album_reorder_enabled: true
    });
    expect(fetcher).toHaveBeenCalledWith(
      '/api/v1/config/public',
      expect.objectContaining({ credentials: 'same-origin' })
    );
  });

  it('reads the administrator map-profile settings capability and defaults it off', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, map_profile_settings_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ map_profile_settings_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ map_profile_settings_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, map_profile_settings_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('reads the location-authority capability and defaults it off when absent', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, location_authority_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ location_authority_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ location_authority_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, location_authority_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('reads the collaborative library-preference capability and defaults it off when absent', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, library_preferences_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ library_preferences_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ library_preferences_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, library_preferences_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('reads the managed-original mutation capability and defaults it off when absent or malformed', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, source_mutation_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ source_mutation_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ source_mutation_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, source_mutation_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('reads the bounded bulk-mutation capability and defaults it off when absent or malformed', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, source_mutation_batches_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ source_mutation_batches_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ source_mutation_batches_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, source_mutation_batches_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('reads the metadata-only Trash view capability and defaults it off when absent or malformed', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, trash_view_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ trash_view_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ trash_view_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, trash_view_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('reads the Places result Timeline capability and defaults it off when absent or malformed', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, places_results_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ places_results_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ places_results_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, places_results_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('reads the Search result Timeline capability and defaults it off when absent or malformed', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, search_results_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ search_results_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ search_results_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, search_results_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('reads the managed retention capability and defaults it off when absent or malformed', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, retention_policy_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ retention_policy_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ retention_policy_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, retention_policy_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('reads the managed purge capability and defaults it off when absent or malformed', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, managed_purge_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ managed_purge_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ managed_purge_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, managed_purge_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('loads an anonymous session without inventing credentials', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ authenticated: false }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await expect(getSession(fetcher)).resolves.toEqual({ authenticated: false });
    expect(fetcher).toHaveBeenCalledWith(
      '/api/v1/auth/session',
      expect.objectContaining({ credentials: 'same-origin' })
    );
  });

  it('keeps rolling compatibility when the new taxonomy capability is absent while requiring existing capabilities', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(fetcher)).resolves.toMatchObject({ taxonomy_tags_enabled: false, albums_enabled: false, album_covers_enabled: false, search_results_enabled: false, derivative_preparation_enabled: false });
  });

  it('reads the historical derivative-preparation capability and defaults it off when absent or malformed', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const enabled: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, derivative_preparation_enabled: true }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(enabled)).resolves.toMatchObject({ derivative_preparation_enabled: true });
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ derivative_preparation_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, derivative_preparation_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('treats malformed optional album capability as invalid without exposing server-only config', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false, albums_enabled: 'yes', source_path: '/private'
    }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(fetcher)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('rejects a malformed optional album-cover capability', async () => {
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false, album_covers_enabled: 'yes'
    }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(fetcher)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('defaults the optional album-caption capability to false and rejects malformed values', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ album_captions_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, album_captions_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('defaults the optional album-reorder capability to false and rejects malformed values', async () => {
    const base = {
      product_name: 'Carlina Gallery', environment: 'test', authentication_enabled: true,
      nextcloud_linking_enabled: false, source_management_enabled: false, gallery_enabled: true,
      runtime_settings_enabled: false, browser_upload_enabled: false,
      capture_timezone_enabled: false, capture_date_correction_enabled: false,
      capture_date_candidate_backfill_enabled: false
    };
    const absent: Fetcher = vi.fn(async () => new Response(JSON.stringify(base), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(absent)).resolves.toMatchObject({ album_reorder_enabled: false });
    const malformed: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...base, album_reorder_enabled: 'yes' }), { headers: { 'Content-Type': 'application/json' } }));
    await expect(getPublicConfig(malformed)).rejects.toMatchObject({ code: 'invalid_public_config' });
  });

  it('sends login credentials only in a JSON body', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ authenticated: true, csrf_token: 'csrf' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await login('carlina', 'long password', fetcher);
    const [, init] = vi.mocked(fetcher).mock.calls[0];
    expect(init?.method).toBe('POST');
    expect(init?.body).toBe(JSON.stringify({ username: 'carlina', password: 'long password' }));
    expect(String(vi.mocked(fetcher).mock.calls[0][0])).not.toContain('password');
  });

  it('binds mutation requests to the in-memory CSRF token', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ authenticated: false }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await logout('csrf-token', fetcher);
    expect(fetcher).toHaveBeenCalledWith(
      '/api/v1/auth/logout',
      expect.objectContaining({
        method: 'POST',
        headers: expect.objectContaining({ 'X-CSRF-Token': 'csrf-token' })
      })
    );
  });

  it('only offers first-library onboarding to an administrator without memberships', () => {
    const session = authenticatedSession();
    expect(canCreateInitialLibrary(session)).toBe(true);
    expect(canCreateInitialLibrary({ ...session, memberships: [membership()] })).toBe(false);
    expect(canCreateInitialLibrary({ ...session, user: { ...session.user, system_role: 'user' } })).toBe(false);
  });

  it('only pre-gates optional AI continuation for an administrator who owns the active fixed Photos library', () => {
    const session = authenticatedSession();
    const photosOwner = { ...membership(), library_key: 'photos', role: 'owner' as const };
    expect(canContinueInitialLibraryAIOnboarding({ ...session, memberships: [photosOwner] })).toBe(true);
    expect(canContinueInitialLibraryAIOnboarding(session)).toBe(false);
    expect(
      canContinueInitialLibraryAIOnboarding({
        ...session,
        memberships: [{ ...photosOwner, library_key: 'some-other-library' }]
      })
    ).toBe(false);
    expect(
      canContinueInitialLibraryAIOnboarding({
        ...session,
        memberships: [{ ...photosOwner, role: 'manager' }]
      })
    ).toBe(false);
    expect(
      canContinueInitialLibraryAIOnboarding({
        ...session,
        user: { ...session.user, system_role: 'user' },
        memberships: [photosOwner]
      })
    ).toBe(false);
  });

  it('creates the initial library with the exact name-and-typed-policy payload and CSRF token', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ membership: membership(), created: true }), {
        status: 201,
        headers: { 'Content-Type': 'application/json' }
      })
    );

    await expect(createInitialLibrary('My photos', { mode: 'recommended' }, 'csrf-library', fetcher)).resolves.toEqual({
      membership: membership(),
      created: true
    });
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(url).toBe('/api/v1/onboarding/library');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBe(JSON.stringify({ name: 'My photos', derivative_policy: { mode: 'recommended' } }));
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-library');
    expect(String(url)).not.toContain('csrf-library');
  });

  it('requests a strict no-store onboarding preview without changing the create payload', async () => {
    const preview = {
      initial_automatic_outputs: 0,
      initial_generated_storage_bytes: 0,
      future_automatic_outputs_max: 0,
      future_storage_estimate: 'media_required',
      future_duration_estimate: 'measurements_required'
    } as const;
    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify(preview), {
      status: 200,
      headers: { 'Content-Type': 'application/json' }
    }));
    const signal = new AbortController().signal;

    await expect(getOnboardingLibraryPreview({ mode: 'recommended' }, 'csrf-preview', fetcher, signal)).resolves.toEqual(preview);
    const [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(url).toBe('/api/v1/onboarding/library/preview');
    expect(init).toMatchObject({
      method: 'POST',
      cache: 'no-store',
      credentials: 'same-origin',
      signal,
      body: JSON.stringify({ derivative_policy: { mode: 'recommended' } })
    });
    expect(init?.headers).toMatchObject({
      Accept: 'application/json',
      'Content-Type': 'application/json',
      'X-CSRF-Token': 'csrf-preview'
    });
  });

  it('rejects malformed onboarding preview envelopes instead of exposing server details', async () => {
    const valid = {
      initial_automatic_outputs: 0,
      initial_generated_storage_bytes: 0,
      future_automatic_outputs_max: 0,
      future_storage_estimate: 'media_required',
      future_duration_estimate: 'measurements_required'
    };
    expect(isOnboardingLibraryPreview(valid)).toBe(true);
    expect(isOnboardingLibraryPreview({ ...valid, extra: true })).toBe(false);
    expect(isOnboardingLibraryPreview({ ...valid, initial_automatic_outputs: 1 })).toBe(false);
    expect(isOnboardingLibraryPreview({ ...valid, future_automatic_outputs_max: 2 })).toBe(false);
    expect(isOnboardingLibraryPreview({ ...valid, future_automatic_outputs_max: 4 })).toBe(false);
    expect(isOnboardingLibraryPreview({ ...valid, future_automatic_outputs_max: 9 })).toBe(false);
    expect(isOnboardingLibraryPreview({ ...valid, future_automatic_outputs_max: -1 })).toBe(false);
    expect(isOnboardingLibraryPreview({ ...valid, future_storage_estimate: 'unknown' })).toBe(false);

    const fetcher: Fetcher = vi.fn(async () => new Response(JSON.stringify({ ...valid, extra: true }), {
      status: 200,
      headers: { 'Content-Type': 'application/json' }
    }));
    await expect(getOnboardingLibraryPreview({ mode: 'recommended' }, 'csrf-preview', fetcher)).rejects.toMatchObject({
      code: 'invalid_onboarding_library_preview',
      status: 200
    });
  });

  it('lets an authoritative active response win if optional-AI activation races an empty skip request', async () => {
    const fetcher: Fetcher = vi.fn(async (input) => {
      if (String(input) === '/api/v1/onboarding/status') {
        return new Response(
          JSON.stringify({ ai_active: false, ai_skipped: false }),
          { headers: { 'Content-Type': 'application/json' } }
        );
      }
      return new Response(JSON.stringify({ ai_active: true, ai_skipped: false }), {
        headers: { 'Content-Type': 'application/json' }
      });
    });

    await expect(getOnboardingStatus(fetcher)).resolves.toEqual({
      ai_active: false,
      ai_skipped: false
    });
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(url).toBe('/api/v1/onboarding/status');
    expect(init?.method).toBeUndefined();

    await expect(skipOptionalAIOnboarding('csrf-ai-skip', fetcher)).resolves.toEqual({
      ai_active: true,
      ai_skipped: false
    });
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(url).toBe('/api/v1/onboarding/ai/skip');
    expect(init?.method).toBe('POST');
    expect(init?.body).toBe(JSON.stringify({}));
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-ai-skip');
    expect(String(url)).not.toContain('csrf-ai-skip');
  });

  it('creates users through the administrator contract', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ id: 'user-id', display_name: 'A', system_role: 'user' }), {
        status: 201,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await createUser(
      { username: 'new.user', display_name: 'New User', system_role: 'user', password: 'password' },
      'csrf',
      fetcher
    );
    const [, init] = vi.mocked(fetcher).mock.calls[0];
    expect(init?.body).toContain('new.user');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf');
  });

  it('preserves structured API failures', async () => {
    const fetcher: Fetcher = async () =>
      new Response(
        JSON.stringify({ error: { code: 'invalid_credentials', message: 'Incorrect' } }),
        { status: 401, headers: { 'Content-Type': 'application/json' } }
      );
    await expect(login('x', 'y', fetcher)).rejects.toMatchObject({
      status: 401,
      code: 'invalid_credentials',
      message: 'Incorrect'
    });
  });

  it('keeps Nextcloud flow secrets in request bodies and binds linking to CSRF', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      if (String(input).includes('/flows/') && init?.method === 'DELETE') {
        return new Response(null, { status: 204 });
      }
      return new Response(JSON.stringify({ state: 'pending' }), {
        status: 202,
        headers: { 'Content-Type': 'application/json' }
      });
    });
    await startNextcloudFlow('link', 'csrf-link', fetcher);
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).not.toContain('csrf');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-link');

    await pollNextcloudFlow('flow/id', 'browser-secret', '', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toContain('flow%2Fid/poll');
    expect(String(url)).not.toContain('browser-secret');
    expect(init?.body).toBe(JSON.stringify({ browser_secret: 'browser-secret' }));

    await cancelNextcloudFlow('flow/id', 'browser-secret', 'csrf-cancel', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[2];
    expect(String(url)).toContain('flow%2Fid');
    expect(String(url)).not.toContain('browser-secret');
    expect(init?.method).toBe('DELETE');
    expect(init?.body).toBe(JSON.stringify({ browser_secret: 'browser-secret' }));
    expect(init?.keepalive).toBe(true);
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-cancel');

    await disconnectNextcloud('connector/id', 'csrf-delete', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[3];
    expect(String(url)).toContain('connector%2Fid');
    expect(init?.method).toBe('DELETE');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-delete');
  });

  it('updates and revokes memberships with encoded identifiers and CSRF', async () => {
    const fetcher: Fetcher = vi.fn(async () =>
      new Response(JSON.stringify({ library_id: 'library/id', role: 'contributor' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    await setMembership('library/id', 'user/id', 'contributor', 'coarse', 'csrf-membership', fetcher);
    let [url, init] = vi.mocked(fetcher).mock.calls[0];
    expect(String(url)).toContain('library%2Fid/members/user%2Fid');
    expect(init?.method).toBe('PUT');
    expect(init?.body).toBe(JSON.stringify({ role: 'contributor', location_precision: 'coarse' }));
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-membership');

    await revokeMembership('library/id', 'user/id', 'csrf-revoke', fetcher);
    [url, init] = vi.mocked(fetcher).mock.calls[1];
    expect(String(url)).toContain('library%2Fid/members/user%2Fid');
    expect(init?.method).toBe('DELETE');
    expect((init?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf-revoke');
  });
});

function authenticatedSession() {
  const user = {
    id: 'admin-id',
    username: 'admin',
    display_name: 'Administrator',
    state: 'active' as const,
    system_role: 'admin' as const,
    created_at: '2026-08-13T12:00:00Z',
    updated_at: '2026-08-13T12:00:00Z'
  };
  return {
    authenticated: true as const,
    user,
    session: {
      id: 'session-id',
      user,
      created_at: '2026-08-13T12:00:00Z',
      last_seen_at: '2026-08-13T12:00:00Z',
      idle_expires_at: '2026-08-13T13:00:00Z',
      absolute_expires_at: '2026-08-14T12:00:00Z'
    },
    memberships: [],
    csrf_token: 'csrf'
  };
}

function membership() {
  return {
    library_id: 'library-id',
    library_key: 'my-photos',
    library_name: 'My photos',
    role: 'owner' as const,
    location_precision: 'exact' as const,
    revision: 1
  };
}
