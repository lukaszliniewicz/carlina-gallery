import { describe, expect, it } from 'vitest';
import { choiceFrom, choose, comesIn, everything, isMixed, isSame, rulesFrom, takesAway, type Choice } from './folder-choice';
import type { SourceSelectionRule } from './sources';

const rule = (action: 'include' | 'exclude', pattern: string): SourceSelectionRule => ({ action, matcher: 'prefix', pattern });
const nothing: Choice = { all: false, folders: new Map() };

describe('the choice of folders', () => {
  it('goes by the nearest folder that is named', () => {
    const choice = choose(choose(everything, '/Work', false), '/Work/Party', true);
    expect(comesIn(choice, '')).toBe(true);
    expect(comesIn(choice, '/Work')).toBe(false);
    expect(comesIn(choice, '/Work/Invoices/2024')).toBe(false);
    expect(comesIn(choice, '/Work/Party/2024')).toBe(true);
    expect(comesIn(choice, '/Workshop')).toBe(true);
  });

  it('knows when a folder is treated differently from what lies in it', () => {
    const choice = choose(nothing, '/2024/Hel', true);
    expect(isMixed(choice, '')).toBe(true);
    expect(isMixed(choice, '/2024')).toBe(true);
    expect(isMixed(choice, '/2024/Hel')).toBe(false);
    expect(isMixed(choice, '/202')).toBe(false);
  });

  it('forgets what was said about folders below when it decides about one', () => {
    const choice = choose(choose(choose(everything, '/Work', false), '/Work/Party', true), '/Work', true);
    expect(rulesFrom(choice).rules).toEqual([]);
    expect(rulesFrom(choose(choose(everything, '/Work', false), '', false))).toMatchObject({ default_action: 'exclude', rules: [] });
  });

  it('writes rules in which the last one that fits decides', () => {
    const choice = choose(choose(choose(nothing, '/Family/Private', false), '/Family', true), '/Family/Private', false);
    expect(rulesFrom(choice)).toEqual({
      name: 'Folders',
      default_action: 'exclude',
      case_mode: 'sensitive',
      rules: [rule('include', '/Family'), rule('exclude', '/Family/Private')]
    });
  });

  it('reads rules in any order', () => {
    const read = (default_action: 'include' | 'exclude', ...rules: SourceSelectionRule[]) => choiceFrom({ default_action, case_mode: 'sensitive', rules })!;
    // The later rule for the whole folder also decides about the one below it.
    expect(rulesFrom(read('exclude', rule('exclude', '/a/b'), rule('include', '/a'))).rules).toEqual([rule('include', '/a')]);
    expect(rulesFrom(read('exclude', rule('include', '/a'), rule('exclude', '/a/b'))).rules).toEqual([rule('include', '/a'), rule('exclude', '/a/b')]);
    expect(rulesFrom(read('exclude', rule('include', '/'), rule('exclude', '/a')))).toMatchObject({ default_action: 'include', rules: [rule('exclude', '/a')] });
    expect(isSame(read('include', rule('include', '/a')), everything)).toBe(true);
  });

  it('knows whether photos leave', () => {
    const withoutWork = choose(everything, '/Work', false);
    expect(takesAway(everything, withoutWork)).toBe(true);
    expect(takesAway(withoutWork, everything)).toBe(false);
    expect(takesAway(withoutWork, choose(withoutWork, '/Work/Party', true))).toBe(false);
    expect(takesAway(choose(nothing, '/a', true), choose(nothing, '/b', true))).toBe(true);
    expect(takesAway(everything, choose(nothing, '/a', true))).toBe(true);
  });

  it('leaves rules alone that say more than ticks can', () => {
    expect(choiceFrom({ default_action: 'include', case_mode: 'sensitive', rules: [{ action: 'exclude', matcher: 'glob', pattern: '**/*.tmp' }] })).toBeNull();
    expect(choiceFrom({ default_action: 'include', case_mode: 'folded', rules: [rule('exclude', '/work')] })).toBeNull();
    expect(choiceFrom({ default_action: 'include', case_mode: 'folded', rules: [] })).toEqual(everything);
  });
});
