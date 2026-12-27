import { describe, expect, it } from 'vitest';

import { APIError, initialLibraryErrorMessage } from './auth';

describe('first-library error messages', () => {
  it('gives focused, actionable messages for expected failure states', () => {
    expect(initialLibraryErrorMessage(new APIError('Invalid name', 400, 'invalid_library_name'))).toBe(
      'Invalid name'
    );
    expect(initialLibraryErrorMessage(new APIError('Expired', 401, 'session_expired'))).toContain('Sign in again');
    expect(initialLibraryErrorMessage(new APIError('Forbidden', 403, 'forbidden'))).toContain('cannot create');
    expect(initialLibraryErrorMessage(new APIError('Conflict', 409, 'library_conflict'))).toContain(
      'Refresh this session'
    );
    expect(initialLibraryErrorMessage(new APIError('Unavailable', 503, 'unavailable'))).toContain(
      'temporarily unavailable'
    );
  });
});
