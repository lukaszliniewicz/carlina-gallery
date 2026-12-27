import { describe, expect, it } from 'vitest';
import {
  MAX_CONFIGURED_LOCAL_PATH_BYTES,
  normalizeConfiguredLocalPath
} from './configured-local-path';

describe('configured local folder paths', () => {
  it('accepts the ASCII byte boundary and rejects paths beyond the UTF-8 limit', () => {
    const valid = `/${'a'.repeat(MAX_CONFIGURED_LOCAL_PATH_BYTES - 1)}`;
    const invalid = `/${'a'.repeat(MAX_CONFIGURED_LOCAL_PATH_BYTES)}`;
    expect(new TextEncoder().encode(valid).byteLength).toBe(MAX_CONFIGURED_LOCAL_PATH_BYTES);
    expect(normalizeConfiguredLocalPath(valid)).toBe(valid);
    expect(normalizeConfiguredLocalPath(invalid)).toBeNull();
  });

  it('uses UTF-8 bytes rather than JavaScript character count for multibyte paths', () => {
    const valid = `/${'é'.repeat(2047)}`;
    const invalid = `/${'é'.repeat(2048)}`;
    expect(new TextEncoder().encode(valid).byteLength).toBe(4095);
    expect(new TextEncoder().encode(invalid).byteLength).toBe(4097);
    expect(normalizeConfiguredLocalPath(valid)).toBe(valid);
    expect(normalizeConfiguredLocalPath(invalid)).toBeNull();
    expect(normalizeConfiguredLocalPath(`/${'e\u0301'}`)).toBeNull();
  });
});
