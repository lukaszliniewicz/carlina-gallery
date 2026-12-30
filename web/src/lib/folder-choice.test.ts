import { describe, expect, it } from 'vitest';
import { choiceFrom, choose, comesIn, everything, hasName, isMixed, isSame, leaveOut, rulesFrom, takesAway, without, type Choice } from './folder-choice';
import type { SourceSelectionRule } from './sources';

const rule = (action: 'include' | 'exclude', pattern: string): SourceSelectionRule => ({ action, matcher: 'prefix', pattern });
const nothing: Choice = { ...everything, all: false };
const regex = (pattern: string, action: 'include' | 'exclude' = 'exclude'): SourceSelectionRule => ({ action, matcher: 'regex', pattern });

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
    expect(isSame({ default_action: 'include', case_mode: 'sensitive', rules: [rule('include', '/a')] }, rulesFrom(everything))).toBe(true);
  });

  it('knows whether photos leave', () => {
    const withoutWork = choose(everything, '/Work', false);
    expect(takesAway(everything, withoutWork)).toBe(true);
    expect(takesAway(withoutWork, everything)).toBe(false);
    expect(takesAway(withoutWork, choose(withoutWork, '/Work/Party', true))).toBe(false);
    expect(takesAway(choose(nothing, '/a', true), choose(nothing, '/b', true))).toBe(true);
    expect(takesAway(everything, choose(nothing, '/a', true))).toBe(true);
  });

  it('leaves out what has a name, wherever it is', () => {
    const choice = leaveOut(leaveOut(choose(everything, '/Work', false), ' Camera (1) '), '*_cover.jpg');
    expect(choice.names).toEqual(['Camera (1)', '*_cover.jpg']);
    expect(leaveOut(choice, 'camera (1)')).toBe(choice);
    expect(leaveOut(choice, ' ')).toBe(choice);
    const { rules } = rulesFrom(choice);
    expect(rules).toEqual([rule('exclude', '/Work'), regex('(?i).*/Camera \\(1\\)(/.*)?'), regex('(?i).*/[^/]*_cover\\.jpg(/.*)?')]);
    expect(choiceFrom({ default_action: 'include', case_mode: 'sensitive', rules })).toEqual(choice);

    expect(hasName(choice, '/2024/CAMERA (1)')).toBe(true);
    expect(hasName(choice, '/Camera (1)/2024')).toBe(true);
    expect(hasName(choice, '/Camera (12)')).toBe(false);
    expect(hasName(choice, '/2024/my_cover.jpg')).toBe(true);
    expect(takesAway(choose(everything, '/Work', false), choice)).toBe(true);
    expect(takesAway(choice, choose(everything, '/Work', false))).toBe(false);
    expect(hasName(choice, '/2024/cover.jpg')).toBe(false);
    expect(hasName(leaveOut(everything, 'łódź ?*'), '/Trips/ŁÓDŹ 7')).toBe(true);
    expect(hasName(leaveOut(everything, 'łódź ?*'), '/Trips/ŁÓDŹ ')).toBe(false);
    expect(hasName(leaveOut(everything, '*'), '')).toBe(false);
    // For the server, these are two letters.
    expect(['/ı', '/I', '/i'].map((path) => hasName(leaveOut(everything, 'i'), path))).toEqual([false, true, true]);
    // A tick on another folder does not change them.
    expect(choose(choice, '', true).names).toEqual(choice.names);
  });

  it('finds out at once whether a name with many stars fits', () => {
    const choice = leaveOut(everything, `${'*a'.repeat(90)}b`);
    expect(hasName(choice, `/${'a'.repeat(250)}`)).toBe(false);
    expect(hasName(choice, `/${'a'.repeat(250)}b/2024`)).toBe(true);
  });

  it('takes a name that is there twice for one', () => {
    const camera = regex('(?i).*/Camera(/.*)?');
    expect(choiceFrom({ default_action: 'include', case_mode: 'sensitive', rules: [camera, camera] })).toEqual(leaveOut(everything, 'Camera'));
  });

  it('leaves one more folder out, whatever the rules are', () => {
    const plain = rulesFrom(choose(everything, '/2024/Hel', false));
    expect(without(plain, '/2024').rules).toEqual([rule('exclude', '/2024')]);
    const finer = { ...plain, rules: [regex('.*\\.png')] };
    expect(without(finer, '/2024').rules).toEqual([regex('.*\\.png'), rule('exclude', '/2024')]);
  });

  it('leaves rules alone that say more than ticks can', () => {
    const others = [[regex('.*\\.png')], [regex('(?i).*/a(/.*)?', 'include')], [regex('(?i).*/a+(/.*)?')], [regex('(?i).*/a/b(/.*)?')], [regex('(?i).*/a(/.*)?'), rule('include', '/a')]];
    for (const rules of others) expect(choiceFrom({ default_action: 'include', case_mode: 'sensitive', rules })).toBeNull();
    expect(choiceFrom({ default_action: 'include', case_mode: 'sensitive', rules: [{ action: 'exclude', matcher: 'glob', pattern: '**/*.tmp' }] })).toBeNull();
    expect(choiceFrom({ default_action: 'include', case_mode: 'folded', rules: [rule('exclude', '/work')] })).toBeNull();
    expect(choiceFrom({ default_action: 'include', case_mode: 'folded', rules: [] })).toEqual(everything);
  });
});
