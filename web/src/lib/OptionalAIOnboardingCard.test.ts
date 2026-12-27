import { describe, expect, it } from 'vitest';

import { APIError, optionalAIOnboardingErrorMessage } from './auth';

describe('optional AI setup error messages', () => {
  it('has actionable retry messages for expected API failures', () => {
    expect(optionalAIOnboardingErrorMessage(new APIError('Expired', 401, 'session_expired'))).toContain(
      'Sign in again'
    );
    expect(optionalAIOnboardingErrorMessage(new APIError('Forbidden', 403, 'forbidden'))).toContain(
      'cannot manage'
    );
    expect(optionalAIOnboardingErrorMessage(new APIError('Unavailable', 503, 'unavailable'))).toContain(
      'temporarily unavailable'
    );
  });
});
