import { describe, expect, it } from 'vitest';

import { parseStructuredQuery, resolveStructuredTags } from './structured-query';

const root = '00000000-0000-4000-8000-000000000001';
const lake = '00000000-0000-4000-8000-000000000002';
const forest = '00000000-0000-4000-8000-000000000003';
const otherLake = '00000000-0000-4000-8000-000000000004';
const otherRoot = '00000000-0000-4000-8000-000000000005';

function nodes() {
  return [
    { id: root, label: 'Nature', slug: 'nature', cardinality: 'single' as const },
    { id: lake, parent_id: root, label: 'Lake', slug: 'lake', cardinality: 'multiple' as const },
    { id: forest, parent_id: root, label: 'Forest', slug: 'forest', cardinality: 'multiple' as const },
    { id: otherRoot, label: 'Places', slug: 'places', cardinality: 'single' as const },
    { id: otherLake, parent_id: otherRoot, label: 'Lake', slug: 'lake-other', cardinality: 'multiple' as const }
  ];
}

describe('structured command query parser', () => {
  it('leaves ordinary unqualified text on the existing semantic path', () => {
    expect(parseStructuredQuery('mountain lake')).toEqual({ mode: 'semantic', query: 'mountain lake' });
    expect(parseStructuredQuery('rock and roll')).toEqual({ mode: 'semantic', query: 'rock and roll' });
    expect(parseStructuredQuery('black or white')).toEqual({ mode: 'semantic', query: 'black or white' });
  });

  it('parses implicit and explicit AND, quoted filename phrases, dates, and sort aliases', () => {
    const result = parseStructuredQuery('name:"family   lake" AND after:2026-02-03 before:2026-02-04 sort:filename', new Date(2026, 0, 1));
    expect(result).toMatchObject({
      mode: 'command',
      command: {
        filenameQuery: '"family lake"',
        filenameTerms: ['family lake'],
        sort: 'filename_ascending'
      }
    });
    if (result.mode !== 'command') throw new Error('expected command');
    expect(result.command.after).toBe(new Date(2026, 1, 3).toISOString());
    expect(result.command.before).toBe(new Date(2026, 1, 4).toISOString());
  });

  it('supports tag and under values as quoted paths or unquoted labels', () => {
    expect(parseStructuredQuery('tag:"Nature / Lake" under:Forest')).toMatchObject({
      mode: 'command',
      command: { tagQueries: ['Nature / Lake'], underQueries: ['Forest'] }
    });
    expect(parseStructuredQuery('tag:Nature/Lake')).toMatchObject({
      mode: 'command',
      command: { tagQueries: ['Nature / Lake'] }
    });
    expect(parseStructuredQuery('name:family name:"summer lake"')).toMatchObject({
      mode: 'command',
      command: { filenameQuery: 'family "summer lake"', filenameTerms: ['family', 'summer lake'] }
    });
  });

  it('chooses command mode for unknown fields and supports bounded uppercase OR', () => {
    expect(parseStructuredQuery('people:alice')).toMatchObject({ mode: 'error' });
    expect(parseStructuredQuery('people : alice')).toMatchObject({ mode: 'error' });
    expect(parseStructuredQuery('lake OR forest')).toMatchObject({
      mode: 'command',
      command: { orClauses: [{ filenameTerms: ['lake'] }, { filenameTerms: ['forest'] }] }
    });
    expect(parseStructuredQuery('(lake)')).toEqual({ mode: 'error', error: 'Parentheses are not supported in command search yet.' });
    expect(parseStructuredQuery('NOT lake')).toEqual({ mode: 'error', error: 'Negation is not supported in command search yet.' });
    expect(parseStructuredQuery('-lake')).toEqual({ mode: 'error', error: 'Negation is not supported in command search yet.' });
    expect(parseStructuredQuery('name:AND')).toEqual({ mode: 'error', error: 'The name command needs a value.' });
    expect(parseStructuredQuery('AND after:2026-01-01')).toEqual({ mode: 'error', error: 'AND must join two command terms.' });
    expect(parseStructuredQuery('after:2026-01-01 AND')).toEqual({ mode: 'error', error: 'AND must join two command terms.' });
    expect(parseStructuredQuery('after:2026-01-01 AND AND before:2026-02-01')).toEqual({ mode: 'error', error: 'AND must join two command terms.' });
  });

  it('keeps AND inside each OR branch, with quoted phrases and a global sort', () => {
    const result = parseStructuredQuery('name:"summer lake" AND after:2026-02-03 OR tag:Forest under:"Nature / Lake" sort:filename', new Date(2026, 0, 1));
    expect(result).toMatchObject({
      mode: 'command',
      command: {
        sort: 'filename_ascending',
        orClauses: [
          { filenameTerms: ['summer lake'], after: new Date(2026, 1, 3).toISOString() },
          { tagQueries: ['Forest'], underQueries: ['Nature / Lake'] }
        ]
      }
    });
  });

  it('requires uppercase OR and rejects empty or repeated sort branches', () => {
    expect(parseStructuredQuery('name:lake or name:forest')).toEqual({
      mode: 'error',
      error: 'Use uppercase OR for Boolean command search; lowercase “or” is not an operator.'
    });
    expect(parseStructuredQuery('name:lake OR')).toEqual({ mode: 'error', error: 'OR must join two command clauses.' });
    expect(parseStructuredQuery('OR name:lake')).toEqual({ mode: 'error', error: 'OR must join two command clauses.' });
    expect(parseStructuredQuery('sort:newest name:lake OR sort:newest name:forest')).toEqual({ mode: 'error', error: 'Use sort only once in a command.' });
  });

  it('rejects malformed values, duplicate scalar fields, bad ranges, and bounded overflow', () => {
    expect(parseStructuredQuery('name:"open')).toMatchObject({ mode: 'error', error: 'Quoted values must use closed ASCII double quotes.' });
    expect(parseStructuredQuery('after:2026-02-31')).toEqual({ mode: 'error', error: 'The after command must use a real calendar date.' });
    expect(parseStructuredQuery('after:2026-02-04 before:2026-02-03')).toEqual({ mode: 'error', error: 'The before date must be later than the after date.' });
    expect(parseStructuredQuery('sort:newest sort:oldest')).toEqual({ mode: 'error', error: 'Use sort only once in a command.' });
    expect(parseStructuredQuery('tag:a tag:b tag:c tag:d tag:e tag:f tag:g tag:h tag:i')).toEqual({ mode: 'error', error: 'Use no more than eight tag or under predicates.' });
    expect(parseStructuredQuery('sort:newest aaa bbb ccc ddd eee')).toMatchObject({ mode: 'error', error: 'Use no more than four filename terms or phrases.' });
  });

  it('resolves full paths, unique labels, and stable IDs without accepting deprecated branches', () => {
    expect(resolveStructuredTags({ tagQueries: ['nature / lake'], underQueries: ['Forest'] }, nodes())).toEqual({
      tagIDs: [lake],
      tagBranchIDs: [forest]
    });
    expect(resolveStructuredTags({ tagQueries: ['Lake'], underQueries: [] }, nodes())).toEqual({ error: 'That tag label is ambiguous; use its full path.' });
    expect(resolveStructuredTags({ tagQueries: ['does not exist'], underQueries: [] }, nodes())).toEqual({ error: 'No active taxonomy node matched that tag predicate.' });
    const deprecatedRoot = [{ ...nodes()[0], deprecated: true }, nodes()[1], nodes()[2], nodes()[3]];
    expect(resolveStructuredTags({ tagQueries: [], underQueries: ['Nature / Lake'] }, deprecatedRoot)).toEqual({ error: 'No active taxonomy node matched that under predicate.' });
    expect(resolveStructuredTags({ tagQueries: ['Lake'], underQueries: [] }, deprecatedRoot)).toEqual({ error: 'No active taxonomy node matched that tag predicate.' });
  });
});
