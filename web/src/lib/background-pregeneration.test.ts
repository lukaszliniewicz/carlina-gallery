import { describe, expect, it } from 'vitest';

import {
  activePolicyFormats,
  customPreparationSelectionError,
  getLibraryBackgroundPregeneration,
  isBackgroundPregenerationStatus,
  reconcileBackgroundPregenerationFormats,
  updateLibraryBackgroundPregeneration
} from './background-pregeneration';

const libraryID = '00000000-0000-4000-8000-000000000001';

const status = {
  generation: 4,
  mode: 'selected' as const,
  recipes: ['micro', 'dense', 'catalogue'] as const,
  formats: ['avif', 'jpeg'] as const,
  recent_days: 30,
  recent_limit: 1000,
  lightbox_recent_limit: 100,
  max_outstanding: 64,
  max_schedule_per_pass: 2
};

describe('background pregeneration client', () => {
  it('restricts formats to active policy choices', () => {
    expect(activePolicyFormats({ mode: 'recommended' })).toEqual(['avif', 'jpeg']);
    expect(activePolicyFormats({ mode: 'advanced', preferred_format: 'jxl', fallback_formats: ['jpeg'] })).toEqual(['jxl', 'jpeg']);
  });

  it('explains unusable custom size/format combinations before saving', () => {
    expect(customPreparationSelectionError({ mode: 'recommended' }, ['dense'], ['avif'])).toContain('JPEG for small sizes');
    expect(customPreparationSelectionError({ mode: 'recommended' }, ['dense'], ['avif', 'jpeg'])).toContain('no matching size');
    expect(customPreparationSelectionError({ mode: 'recommended' }, [], ['jpeg'])).toContain('at least one');
    expect(customPreparationSelectionError({ mode: 'recommended' }, ['dense'], ['jpeg'])).toBe('');
    expect(customPreparationSelectionError({ mode: 'recommended' }, ['dense', 'lightbox'], ['avif', 'jpeg'])).toBe('');
    expect(customPreparationSelectionError({
      mode: 'advanced', preferred_format: 'jxl', jpeg_compatibility: 'on_demand', fallback_formats: ['jpeg'], quality: 'balanced'
    }, ['catalogue'], ['jxl'])).toBe('');
  });

  it('round-trips recommended formats and surfaces a skewed current JXL selection', () => {
    const recommendedFormats = activePolicyFormats({ mode: 'recommended' });
    expect(reconcileBackgroundPregenerationFormats(['avif', 'jpeg'], recommendedFormats)).toEqual({
      selected: ['avif', 'jpeg'],
      unavailable: []
    });
    expect(reconcileBackgroundPregenerationFormats(['jxl', 'jpeg'], recommendedFormats)).toEqual({
      selected: ['jxl', 'jpeg'],
      unavailable: ['jxl']
    });
  });

  it('uses the library path, no-store, CAS body, and CSRF header', async () => {
    const calls: Array<[RequestInfo | URL, RequestInit | undefined]> = [];
    const fetcher = async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push([input, init]);
      return new Response(JSON.stringify(status), { status: 200 });
    };
    await getLibraryBackgroundPregeneration(libraryID, fetcher);
    expect(calls[0]?.[0]).toBe(`/api/v1/libraries/${libraryID}/background-pregeneration`);
    expect(calls[0]?.[1]?.cache).toBe('no-store');
    await updateLibraryBackgroundPregeneration(libraryID, {
      expected_generation: 4,
      profile: {
        mode: status.mode,
        recipes: [...status.recipes],
        formats: [...status.formats],
        recent_days: 30,
        recent_limit: 1000,
        lightbox_recent_limit: 100,
        max_outstanding: 64,
        max_schedule_per_pass: 2
      }
    }, 'csrf', { fetcher });
    expect(calls[1]?.[1]?.method).toBe('PUT');
    expect(calls[1]?.[1]?.headers).toMatchObject({ 'X-CSRF-Token': 'csrf' });
    expect(JSON.parse(String(calls[1]?.[1]?.body))).toMatchObject({ expected_generation: 4, profile: { max_schedule_per_pass: 2 } });
  });

  it('round-trips policy-following mode with no hardcoded output lists', async () => {
    const policyStatus = { ...status, mode: 'policy' as const, recipes: [], formats: [] };
    expect(isBackgroundPregenerationStatus(policyStatus)).toBe(true);
    expect(isBackgroundPregenerationStatus({ ...policyStatus, recipes: ['catalogue'] })).toBe(false);
    expect(isBackgroundPregenerationStatus({ ...policyStatus, formats: ['jpeg'] })).toBe(false);
    expect(isBackgroundPregenerationStatus({ ...policyStatus, mode: 'all', formats: ['jpeg'] })).toBe(false);
    const bodies: unknown[] = [];
    const fetcher = async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.body) bodies.push(JSON.parse(String(init.body)));
      return new Response(JSON.stringify(policyStatus), { status: 200 });
    };
    expect(await getLibraryBackgroundPregeneration(libraryID, fetcher)).toEqual(policyStatus);
    const { generation, ...profile } = policyStatus;
    await updateLibraryBackgroundPregeneration(libraryID, { expected_generation: generation, profile }, 'csrf', { fetcher });
    expect(bodies).toEqual([{ expected_generation: generation, profile }]);
    await expect(updateLibraryBackgroundPregeneration(libraryID, {
      expected_generation: generation,
      profile: { ...profile, formats: ['jpeg'] }
    }, 'csrf', { fetcher })).rejects.toMatchObject({ code: 'invalid_background_pregeneration_input' });
    expect(bodies).toHaveLength(1);
  });

  it('round-trips refinement as a distinct empty-list intent without changing primary-only profiles', async () => {
    const refinement = { ...status, mode: 'policy_refinement' as const, recipes: [], formats: [] };
    expect(isBackgroundPregenerationStatus(refinement)).toBe(true);
    expect(isBackgroundPregenerationStatus({ ...refinement, mode: 'policy' })).toBe(true);
    expect(isBackgroundPregenerationStatus({ ...refinement, formats: ['avif'] })).toBe(false);
    const bodies: unknown[] = [];
    const fetcher = async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.body) bodies.push(JSON.parse(String(init.body)));
      return new Response(JSON.stringify(refinement), { status: 200 });
    };
    const { generation, ...profile } = refinement;
    expect(await updateLibraryBackgroundPregeneration(libraryID, { expected_generation: generation, profile }, 'csrf', { fetcher })).toEqual(refinement);
    expect(bodies).toEqual([{ expected_generation: generation, profile }]);
  });
});
