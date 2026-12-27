import { expect, it } from 'vitest';
import { sourceSelectionDefinitionFromJSON } from './sources';

it('imports an ordered folder proposal without granting or activating source authority', () => {
  const definition = { name: 'Selected folders', default_action: 'exclude', case_mode: 'sensitive', rules: [
    { action: 'include', matcher: 'prefix', pattern: '/Trips' },
    { action: 'include', matcher: 'prefix', pattern: '/Family' },
    { action: 'exclude', matcher: 'glob', pattern: '/**/Private/**' }
  ] };
  expect(sourceSelectionDefinitionFromJSON(JSON.stringify(definition))).toEqual(definition);
  for (const value of [{ ...definition, active_policy_id: 'cannot-import-authority' }, { ...definition, rules: [{ ...definition.rules[0], id: 'hidden-rule-id' }] }, { ...definition, rules: Array(129).fill(definition.rules[0]) }]) {
    expect(() => sourceSelectionDefinitionFromJSON(JSON.stringify(value))).toThrow();
  }
});
