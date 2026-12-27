import { describe, expect, it, vi } from 'vitest';

import type { AdvancedDerivativePolicySelection, Fetcher } from './auth';
import {
  activateLibraryDerivativePolicy,
  createDerivativePolicyIdempotencyKey,
  getLibraryDerivativePolicy,
  isLibraryDerivativePolicyActivationInput,
  isDerivativePolicySelection,
  isLibraryDerivativePolicyStatus,
  summarizeLibraryDerivativePolicy
} from './library-derivative-policy';

const libraryID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';

function response(value: unknown, status = 200) {
  return new Response(JSON.stringify(value), {
    status,
    headers: { 'Content-Type': 'application/json' }
  });
}

const recommended = {
  mode: 'recommended' as const
};

const advanced: AdvancedDerivativePolicySelection = {
  mode: 'advanced' as const,
  preferred_format: 'jxl' as const,
  jpeg_compatibility: 'on_demand' as const,
  fallback_formats: ['avif', 'jpeg'],
  quality: 'balanced' as const
};

const v2 = {
  state: 'active' as const,
  generation: 2,
  selection: advanced,
  future_automatic_outputs_max: 8,
  future_storage_estimate: 'media_required' as const,
  future_duration_estimate: 'measurements_required' as const
};

describe('library derivative policy client', () => {
  it('strictly validates legacy and active projections without private policy metadata', () => {
    expect(isLibraryDerivativePolicyStatus({ state: 'legacy', generation: 1 })).toBe(true);
    expect(isLibraryDerivativePolicyStatus({ state: 'legacy', policy_id: 'private' })).toBe(false);
    expect(isLibraryDerivativePolicyStatus(v2)).toBe(true);
    const pendingWithoutSelection = { ...v2, state: 'pending_activation' as const };
    delete (pendingWithoutSelection as { selection?: unknown }).selection;
    expect(isLibraryDerivativePolicyStatus(pendingWithoutSelection)).toBe(false);
    expect(isLibraryDerivativePolicyStatus({ ...v2, state: 'pending_activation', selection: recommended, future_automatic_outputs_max: 0 })).toBe(true);
    expect(isLibraryDerivativePolicyStatus({ ...v2, future_automatic_outputs_max: -1 })).toBe(false);
    expect(isLibraryDerivativePolicyStatus({ ...v2, future_automatic_outputs_max: 9 })).toBe(false);
    expect(isLibraryDerivativePolicyStatus({ ...v2, future_duration_estimate: '12 minutes' })).toBe(false);
    expect(isLibraryDerivativePolicyStatus({ ...v2, source_path: '/private/photos' })).toBe(false);
  });

  it('validates the exact selection shape and canonical advanced choices', () => {
    expect(isDerivativePolicySelection(recommended)).toBe(true);
    expect(isDerivativePolicySelection({ mode: 'recommended', quality: 'balanced' })).toBe(false);
    expect(isDerivativePolicySelection(advanced)).toBe(true);
    expect(isDerivativePolicySelection({ ...advanced, fallback_formats: ['jpeg', 'avif'] })).toBe(false);
    expect(isDerivativePolicySelection({ ...advanced, fallback_formats: ['avif'] })).toBe(false);
    expect(isDerivativePolicySelection({ ...advanced, fallback_formats: ['avif', 'avif'] })).toBe(false);
    expect(isDerivativePolicySelection({ ...advanced, private_digest: 'not-safe' })).toBe(false);
  });

  it('requests the authorization-bound projection with no-store and no CSRF mutation header', async () => {
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      expect(String(input)).toBe(`/api/v1/libraries/${libraryID}/derivative-policy`);
      expect(init?.cache).toBe('no-store');
      expect(init?.credentials).toBe('same-origin');
      expect(init?.method).toBeUndefined();
      expect(init?.headers).toEqual({ Accept: 'application/json' });
      return response(v2);
    });
    await expect(getLibraryDerivativePolicy(libraryID, fetcher)).resolves.toEqual(v2);
  });

  it('passes abort signals through and rejects invalid identifiers or server shapes', async () => {
    const controller = new AbortController();
    const fetcher: Fetcher = vi.fn(async (_input, init) => {
      expect(init?.signal).toBe(controller.signal);
      return response({ state: 'active', selection: recommended });
    });
    await expect(getLibraryDerivativePolicy(libraryID, fetcher, controller.signal)).rejects.toMatchObject({
      code: 'invalid_derivative_policy_status'
    });
    await expect(getLibraryDerivativePolicy(libraryID.toUpperCase(), fetcher)).rejects.toMatchObject({
      code: 'invalid_library_id'
    });
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it('keeps legacy distinct and reuses the onboarding summary for v2', () => {
    expect(summarizeLibraryDerivativePolicy({ state: 'legacy', generation: 1 })).toBe('Legacy image preparation');
    expect(summarizeLibraryDerivativePolicy(v2)).toContain('Preferred format: JPEG XL');
  });

  it('posts a strict activation with CSRF, no-store, and a caller-held replay key', async () => {
    const key = 'activation-test-key';
    const fetcher: Fetcher = vi.fn(async (input, init) => {
      expect(String(input)).toBe(`/api/v1/libraries/${libraryID}/derivative-policy/activations`);
      expect(init?.method).toBe('POST');
      expect(init?.cache).toBe('no-store');
      expect(init?.body).toBe(JSON.stringify({ expected_generation: 2, derivative_policy: recommended }));
      expect(init?.headers).toEqual({
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-CSRF-Token': 'csrf-token',
        'Idempotency-Key': key
      });
      return response(v2);
    });
    await expect(activateLibraryDerivativePolicy(libraryID, {
      expected_generation: 2,
      derivative_policy: recommended
    }, 'csrf-token', { fetcher, idempotencyKey: key })).resolves.toEqual(v2);
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it('rejects zero generations in status and activation inputs', () => {
    expect(isLibraryDerivativePolicyStatus({ ...v2, generation: 0 })).toBe(false);
    expect(isLibraryDerivativePolicyActivationInput({
      expected_generation: 0,
      derivative_policy: recommended
    })).toBe(false);
  });

  it('keeps the caller-supplied replay key reusable after an ambiguous transport failure', async () => {
    const key = 'ambiguous-activation-key';
    const calls: RequestInit[] = [];
    let attempts = 0;
    const fetcher: Fetcher = async (_input, init) => {
      calls.push(init ?? {});
      attempts += 1;
      if (attempts === 1) throw new TypeError('network interrupted');
      return response(v2);
    };
    const input = { expected_generation: 2, derivative_policy: recommended };
    await expect(activateLibraryDerivativePolicy(libraryID, input, 'csrf-token', { fetcher, idempotencyKey: key })).rejects.toThrow('network interrupted');
    await expect(activateLibraryDerivativePolicy(libraryID, input, 'csrf-token', { fetcher, idempotencyKey: key })).resolves.toEqual(v2);
    expect((calls[0].headers as Record<string, string>)['Idempotency-Key']).toBe(key);
    expect((calls[1].headers as Record<string, string>)['Idempotency-Key']).toBe(key);
  });

  it('generates only bounded secure-looking keys', () => {
    expect(createDerivativePolicyIdempotencyKey()).toMatch(/^[0-9a-f-]{36}$/);
  });
});
