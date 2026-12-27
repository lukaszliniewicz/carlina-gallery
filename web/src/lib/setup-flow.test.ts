import { describe, expect, it } from 'vitest';

import {
  passwordMismatchMessage,
  setupPhaseAfterAdministratorFailure,
  setupPhaseForStatus,
  setupRouteForLocation
} from './setup-flow';

describe('setup flow transitions', () => {
  it('gates only the clean setup path', () => {
    expect(setupRouteForLocation('/setup')).toBe('setup');
    expect(setupRouteForLocation('/')).toBe('application');
    expect(setupRouteForLocation('/setup/')).toBe('application');
    expect(setupRouteForLocation('/setup', '?proof=never')).toBe('application');
    expect(setupRouteForLocation('/setup', '', '#proof=never')).toBe('application');
  });

  it('resumes an administrator form only from the claimed status cookie', () => {
    expect(setupPhaseForStatus({ state: 'claimed', expires_at: '2026-08-11T12:00:00Z' })).toBe('claimed');
    expect(setupPhaseForStatus({ state: 'closed' })).toBe('closed');
  });

  it('offers an anonymous browser a proof form without learning whether a proof exists', () => {
    expect(setupPhaseForStatus({ state: 'unavailable' })).toBe('claim');
  });

  it('distinguishes an ambiguous post-administrator response from a fresh claim', () => {
    expect(setupPhaseAfterAdministratorFailure({ state: 'closed' })).toBe('closed');
    expect(setupPhaseAfterAdministratorFailure({ state: 'claimed', expires_at: '2026-08-11T12:00:00Z' })).toBe('claimed');
    expect(setupPhaseAfterAdministratorFailure({ state: 'unavailable' })).toBe('unavailable');
  });

  it('blocks mismatched passwords before an administrator request', () => {
    expect(passwordMismatchMessage('first', 'second')).toBe('The passwords do not match.');
    expect(passwordMismatchMessage('same', 'same')).toBe('');
    expect(passwordMismatchMessage('', '')).toBe('');
  });
});
