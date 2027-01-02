import { describe, expect, it, vi } from 'vitest';
import type { Suggestion } from '../photos/changes';
import { folded, Names, piecesIn, read } from './line';

const things: [kind: Suggestion['kind'], label: string, condition: Suggestion['condition'], others?: string[]][] = [
  ['person', 'John', { person: 'john' }], ['person', 'Eve', { person: 'eve' }], ['person', 'Eve (Friends)', { person: 'friend' }, ['Eve']], ['person', 'Johanna', { person: 'johanna' }], ['person', 'Jan Paweł I', { person: 'jan' }],
  ['tag', 'Sea', { tag: 'sea' }], ['tag', 'Sea beach', { tag: 'both' }], ['tag', 'Seaside', { tag: 'side' }], ['tag', 'Meme', { tag: 'meme' }],
  ['tag', 'Vacation', { tag: 'vacation' }], ['tag', 'Old town walls', { tag: 'walls' }], ['tag', 'Old', { tag: 'old' }], ['tag', 'sąd', { tag: 'court' }], ['tag', 'sad', { tag: 'orchard' }],
  ['place', 'Hel (Opolskie)', { place: 21 }, ['Hel']], ['place', 'Hel (Pomorskie)', { place: 11 }, ['Hel']], ['place', 'Gdańsk', { place: 12 }, ['Danzig']], ['place', 'Poland', { country: 'PL' }],
  ['album', 'Summer', { album: 'a' }], ['folder', 'Phone/Camera', { folder: 'f', subfolders: true }, ['Camera']],
  ['camera', 'Xiaomi', { camera: 'Xiaomi' }], ['camera', 'Canon EOS R6', { camera: 'Canon EOS R6' }, ['EOS R6']],
  ['date', 'July 2024', { taken: '2024-07' }], ['date', 'Winter 2023/24', { taken: '2023-winter' }, ['zima 2023']]
];

const names = (known = things) => new Names(async (kind, text) => known.filter(([one]) => one === kind).flatMap(([, label, condition, others = []]) => {
  const all = [label, ...others].map(folded);
  const typed = folded(text);
  return all.some((name) => name.includes(typed)) ? [{ kind, label, condition, ...(all.includes(typed) && { exact: true }) }] : [];
}));

/** The address that a line leads to, with the text that is left */
async function of(line: string) {
  const { conditions, text, problem } = await read(line, names());
  return problem ? `! ${problem.says}` : [...conditions.map((one) => one.join('=')), ...(text ? [`“${text}”`] : [])].join(' ');
}

describe('a typed line', () => {
  it.each([
    // What has no word is a text, also with a colon or an operator in it.
    ['two boats', '“two boats”'], ['10:30', '“10:30”'], ['Re: Hel', '“Re: Hel”'], ['TO BE OR NOT TO BE', '“TO BE OR NOT TO BE”'], ['rock -n- roll', '“rock -n- roll”'], ['xperson:John', '“xperson:John”'],
    // Names
    ['person:John', 'person=john'], ['Person: john', 'person=john'], ['person:"John" beach', 'person=john “beach”'], ['person:“John” beach', 'person=john “beach”'], ['person:„John”', 'person=john'],
    ['tag:Sea', 'tag=sea'], ['tag:Sea beach', 'tag=both'], ['tag:Sea two boats', 'tag=sea “two boats”'], ['tag:"Sea" beach', 'tag=sea “beach”'], ['boats tag:Sea on it', 'tag=sea “boats on it”'],
    ['person:Jan Paweł I tag:Sea', 'person=jan tag=sea'], ['place:Danzig', 'place=12'], ['place:poland', 'country=PL'], ['album:Summer', 'in-album=a'], ['folder:Camera', 'folder=f'],
    ['camera:eos r6', 'camera=Canon EOS R6'], ['camera:can', 'camera=Canon EOS R6'],
    // The letters of a name alone are not enough, and an accent tells two names apart.
    ['tag:vac', 'tag=vacation'], ['tag:sąd', 'tag=court'], ['tag:walls', 'tag=walls'],
    // To leave something out. Whoever forgets the capitals, or has a space after the minus, must not get the opposite.
    ['person:John not tag:Meme', 'person=john -tag=meme'], ['- tag:Meme', '-tag=meme'], ['beach and tag:Sea', 'tag=sea “beach”'],
    ['person:John NOT camera:xiaomi', 'person=john -camera=Xiaomi'], ['person:John -camera:xiaomi', 'person=john -camera=Xiaomi'], ['person:John –tag:Meme', 'person=john -tag=meme'],
    ['beach NOT tag:Meme', '-tag=meme “beach”'], ['person:John AND tag:Sea', 'person=john tag=sea'], ['place:Danzig OR place:Poland', 'place=12 country=PL'], ['format:raw OR format:jpeg', 'is=raw type=jpg'],
    // One of them is enough, in one label.
    ['tag:Sea OR tag:Meme', 'tag=sea.or.meme'], ['tag:Sea or tag:Meme OR tag:Old beach', 'tag=sea.or.meme.or.old “beach”'], ['person:John OR person:Johanna tag:Sea', 'person=john.or.johanna tag=sea'], ['album:Summer OR album:Summer', 'in-album=a'],
    ['tag:Sea lub tag:Meme', 'tag=sea tag=meme “lub”'], ['tag:Old tag:Sea OR tag:Meme -tag:Vacation', 'tag=old tag=sea.or.meme -tag=vacation'], ['tag:Sea tag:Sea OR tag:Meme', 'tag=sea tag=sea.or.meme'],
    // Times
    ['after:2020 before:2023', 'taken=2020-01-01..2022-12-31'], ['after:2024-07', 'taken=2024-07-01..'], ['before:19.7.2024', 'taken=..2024-07-18'], ['after:July 2024 beach', 'taken=2024-07-01.. “beach”'],
    ['after:"Winter 2023/24"', 'taken=2023-12-01..'], ['date:2024', 'taken=2024'], ['date:zima 2023', 'taken=2023-winter'], ['after:2023 before:2020', 'taken=2023-01-01.. taken=..2019-12-31'],
    ['-after:2020', '-taken=2020-01-01..'], ['date:2024 date:2025', 'taken=2024 taken=2025'],
    ['format:JPG', 'type=jpg'], ['format:heif stars:4', 'type=heic is=four-stars'], ['format:jpeg xl', 'type=jxl'], ['-stars:5 stars:3', '-is=five-stars is=three-stars'],
    // What a photo has, whatever it is
    ['has:people', 'has=people'], ['-has:faces', '-has=people'], ['NOT has:text beach', '-has=text “beach”'], ['has:tags has:Album', 'has=tag has=album'], ['has:place', 'is=located'], ['-has:place', 'is=no-place'],
    ['has:title', 'has=caption'], ['-has:date', '-has=date'], ['has:camera', 'has=camera'],
    ['file:Screenshot', 'name=Screenshot'], ['-file:Screenshot beach', '-name=Screenshot “beach”'], ['file:"my trip" beach', 'name=my trip “beach”'], ['file:IMG_2024 tag:Sea', 'name=IMG_2024 tag=sea'],
    ['is:favourite', 'is=favourite'], ['-is:favorite stars:3', '-is=favourite is=three-stars'],
    ['tag:Sea tag:Sea', 'tag=sea'], ['', '']
  ])('means: %s', async (line, address) => {
    expect(await of(line)).toBe(address);
  });

  it.each([
    ['tag:Sae', 'There is no tag called “Sae”.'], ['person:eve', 'Several things are called “eve”. Choose one from the list.'], ['tag:cat', 'There is no tag called “cat”.'], ['-tag:cat', 'There is no tag called “cat”.'], ['tag:"ation"', 'There is no tag called “ation”.'],
    // The tag “Old” and a text, or the beginning of “Old town walls”?
    ['tag:Old town', /^Nothing is called just “Old town”/], ['place:Hel', 'Several things are called “Hel”. Choose one from the list.'],
    ['person:Joh', 'Nothing is called just “Joh”. Choose something from the list, or write the whole name in quotation marks.'],
    ['person:', 'Write what you are looking for after “person:”.'], ['tag: person:John', 'Write what you are looking for after “tag:”.'],
    ['after:2024-13', '“2024-13” is no date. Write it as 2024, 2024-07 or 2024-07-19.'], ['stars:6', '“6” is no number of stars. Write a number from 1 to 5.'], ['format:doc', /^The gallery does not know the format “doc”/],
    ['has:dog', 'The gallery cannot look for photos that have “dog”. Choose something from the list.'], ['is:raw', 'The gallery does not know “is:raw”. You can write “is:favourite”.'], ['has:', 'Write what you are looking for after “has:”.'],
    ['has:text OR has:people', /^OR only works right between/], ['tag:Sea OR person:John', /^OR only works right between/], ['tag:Sea OR beach', /^OR only works right between/], ['tag:"Sea" OR beach', /^OR only works right between/],
    ['tag:Old AND tag:Sea OR tag:Meme', /^With AND and OR beside each other/], ['tag:Old OR tag:Sea and tag:Meme', /^With AND and OR beside each other/], ['-tag:Sea OR tag:Meme', /^OR only works right between/], ['-tag:Sea OR -tag:Meme', /^OR only works right between/], ['tag:Sea two boats OR tag:Meme', /^OR only works right between/], ['after:2020 OR before:2010', /^OR only works right between/], ['person:John OR place:Danzig', /^OR only works right between/], ['beach OR format:jpeg', /^OR only works right between/], ['-camera:Xiaomi OR camera:can', /^OR only works right between/]
  ])('says what is not clear: %s', async (line, says) => {
    expect(await of(line)).toMatch(typeof says === 'string' ? `! ${says}` : new RegExp(says.source.replace('^', '^! ')));
  });

  it('means the one that somebody has chosen', async () => {
    const known = names();
    known.choose('place', 'Hel (Opolskie)', { kind: 'place', label: 'Hel (Opolskie)', condition: { place: 21 } });
    known.choose('before', 'July 2024', { kind: 'date', label: 'July 2024', condition: { taken: '2024-07' } });
    expect((await read('place:"Hel (Opolskie)" before:"July 2024"', known)).conditions).toEqual([['place', '21'], ['taken', '..2024-06-30']]);
  });

  it('keeps two things apart that have the same name', async () => {
    const known = names();
    const album = (id: string) => ({ kind: 'album' as const, label: 'Summer', condition: { album: id } });
    expect([known.choose('album', 'Summer', album('a')), known.choose('album', 'Summer', album('b')), known.choose('album', 'Summer', album('a'))]).toEqual(['Summer', 'Summer (2)', 'Summer']);
    expect((await read('-album:"Summer" -album:"Summer (2)"', known)).conditions).toEqual([['-in-album', 'a'], ['-in-album', 'b']]);
    known.choose('tag', 'sąd', { kind: 'tag', label: 'sąd', condition: { tag: 'court' } });
    known.choose('tag', 'sad', { kind: 'tag', label: 'sad', condition: { tag: 'orchard' } });
    expect((await read('-tag:"sąd" tag:"sad"', known)).conditions).toEqual([['-tag', 'court'], ['tag', 'orchard']]);
  });

  it('knows the words of a Polish page, and the English ones as well', async () => {
    vi.resetModules();
    localStorage.setItem('language', 'pl');
    await (await import('../text')).chooseTexts();
    const polish = await import('./line');
    const known = new polish.Names(async (kind, text) => things.filter(([one, label]) => one === kind && folded(label) === folded(text)).map(([, label, condition]) => ({ kind, label, condition, exact: true })));
    const meaning = async (line: string) => {
      const { conditions, text, problem } = await polish.read(line, known);
      return problem ? problem.says : [...conditions.map((one) => one.join('=')), text].join(' ').trim();
    };
    expect(await meaning('osoba:John lub osoba:Johanna')).toBe('person=john.or.johanna');
    expect(await meaning('tag:Sea LUB tag:Meme i -osoba:John')).toMatch(/^Gdy AND i OR/);
    expect(await meaning('osoba:John i tag:Sea nie tag:Meme')).toBe('person=john tag=sea -tag=meme');
    expect(await meaning('tag:Sea LUB plaża')).toMatch(/^OR działa tylko/);
    expect(await meaning('tag:Sea OR tag:Meme ma:podpis -ma:osoby jest:ulubione plik:"moja wycieczka" morze i plaża')).toBe('tag=sea.or.meme has=caption -has=people is=favourite name=moja wycieczka morze i plaża');
    localStorage.removeItem('language');
    vi.resetModules();
  });

  it('asks again for a later line', async () => {
    const some = [...things];
    const known = names(some);
    expect((await read('tag:vac', known)).conditions).toEqual([['tag', 'vacation']]);
    some.push(['tag', 'Vac', { tag: 'new' }]);
    known.forget();
    expect((await read('tag:vac', known)).conditions).toEqual([['tag', 'new']]);
  });

  it('knows where each piece is', () => {
    const line = 'boats -person:"Jo" tag:Sea ';
    expect(piecesIn(line).map(({ from, at, to, value }) => [line.slice(from, at), line.slice(at, to), value])).toEqual([['', 'boats ', 'boats'], ['-person:', '"Jo"', 'Jo'], ['tag:', 'Sea ', 'Sea']]);
    expect(piecesIn('tag:"Sea"  sop')[1]).toMatchObject({ from: 11, at: 11, to: 14 });
    expect(piecesIn('person:"John Sm')).toMatchObject([{ value: 'John Sm', closed: false }]);
  });
});
