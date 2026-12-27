import { describe, expect, it } from 'vitest';

import {
  isSourceIntakeActivity,
  sourceIntakeActivityDelay,
  sourceIntakeActivityIsTransient,
  sourceIntakeMessage
} from './source-intake-activity';

describe('source intake activity contract', () => {
  it('admits the closed state matrix and no extra response fields', () => {
    for (const state of [
      'no_source',
      'discovery',
      'discovered_not_started',
      'caching',
      'inspecting',
      'partial_ready',
      'complete',
      'failed',
      'reauthorization_required',
      'limited'
    ]) {
      expect(isSourceIntakeActivity({ state })).toBe(true);
    }
    expect(
      isSourceIntakeActivity({ state: 'discovery', source_id: 'private' })
    ).toBe(false);
    expect(isSourceIntakeActivity({ state: 'unknown' })).toBe(false);
    expect(isSourceIntakeActivity(null)).toBe(false);
  });

  it('polls only genuinely changing aggregate states with bounded backoff', () => {
    expect(sourceIntakeActivityIsTransient('discovery')).toBe(true);
    expect(sourceIntakeActivityIsTransient('caching')).toBe(true);
    expect(sourceIntakeActivityIsTransient('inspecting')).toBe(true);
    expect(sourceIntakeActivityIsTransient('partial_ready')).toBe(true);
    expect(sourceIntakeActivityIsTransient('no_source')).toBe(false);
    expect(sourceIntakeActivityIsTransient('limited')).toBe(false);
    expect(sourceIntakeActivityDelay(-4)).toBe(1500);
    expect(sourceIntakeActivityDelay(1)).toBe(3000);
    expect(sourceIntakeActivityDelay(99)).toBe(48000);
  });

  it('reserves Connect a source for a proven no-source result', () => {
    expect(sourceIntakeMessage('no_source')).toContain('Connect a source');
    expect(sourceIntakeMessage('limited')).not.toContain(
      'Connect a source'
    );
    expect(sourceIntakeMessage('unavailable')).not.toContain(
      'Connect a source'
    );
    expect(sourceIntakeMessage('partial_ready')).toContain(
      'Ready photographs'
    );
  });

  it('promises automatic first arrivals only for an empty view', () => {
    for (const state of ['discovery', 'caching', 'inspecting', 'partial_ready'] as const) {
      expect(sourceIntakeMessage(state)).toContain('automatically');
      expect(sourceIntakeMessage(state, true)).not.toContain('automatically');
      expect(sourceIntakeMessage(state, true)).toContain('Refresh');
    }
    expect(sourceIntakeMessage('unavailable')).not.toContain('automatically');
    expect(sourceIntakeMessage('unavailable', true)).not.toContain('automatically');
  });
});
