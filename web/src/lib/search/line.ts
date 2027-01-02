import { moved } from '../photos/dates';
import type { Suggestion } from '../photos/changes';
import { t } from '../text';
import { absenceOf, alternatives, eitherOf, filterOf, groupsOf, inCalendar, isEither, leavesOut, nameOf, starred, things, turned, types, type Condition } from './labels';

/** What can stand before a colon. People can also write these words in the language of the page. */
export const words = ['person', 'tag', 'place', 'album', 'folder', 'camera', 'after', 'before', 'date', 'format', 'stars', 'has', 'file', 'is'] as const;
export type Word = (typeof words)[number];

/** A condition or a piece of text, where it stands in the line. */
export type Piece = {
  from: number;
  /** After the last letter, and after the spaces behind it if the name can still go on */
  to: number;
  /** Without quotation marks */
  value: string;
  /** Where the value begins, with its quotation mark */
  at: number;
  /** A piece without one is text. */
  word?: Word;
  quoted?: boolean;
  /** Nothing more belongs to it, because its second quotation mark is there. */
  closed?: boolean;
  not?: boolean;
  /** What stands before it */
  or?: boolean;
  and?: boolean;
};

/** As the server compares names */
export const folded = (text: string) => text.normalize('NFD').replace(/\p{Mn}/gu, '').toLowerCase().replaceAll('ł', 'l');

const not = () => folded(t.search.without);

/** “or” and “and”, also in the language of the page */
const isOr = (written = '') => ['or', t.search.or].includes(written.toLowerCase());
const isAnd = (written = '') => ['and', t.search.and].includes(written.toLowerCase());

/** In capitals, this is no ordinary word of a text that somebody looks for. */
const beginsWithOr = (text: string) => ['OR', t.search.or.toUpperCase()].some((or) => text === or || text.startsWith(`${or} `));

const wordFor = (typed: string) => words.find((word) => [word, folded(t.search.typed[word])].includes(folded(typed)));

/** Telephones write other quotation marks and dashes. Each of these is one letter too, so every place in the line stays the same. */
const plainly = (line: string) => line.replace(/[“”„‟«»]/g, '"').replace(/[−–—]/g, '-');

/** Reads `person:"John Smith" -camera:Xiaomi beach`. What has no known word before a colon is text. */
export function piecesIn(line: string): Piece[] {
  const letters = plainly(line);
  const pieces: Piece[] = [];
  // Right before a condition, these words mean what they say, also in small letters: nobody who writes “not tag:Meme” wants to see memes.
  const beginning = new RegExp(`(^|\\s)(?:(and|or|${t.search.and}|${t.search.or})\\s+)?(?:(not|${not()})\\s+|(-)\\s*)?(\\p{L}+):\\s*`, 'giu');
  /** The next condition, which has the beginning of the line or a space before it */
  const next = (from: number) => {
    beginning.lastIndex = Math.max(0, from - 1);
    for (let found = beginning.exec(letters); found; found = beginning.exec(letters)) {
      const word = wordFor(found[5]);
      if (word) return { word, from: found.index + found[1].length, at: beginning.lastIndex, or: isOr(found[2]), and: isAnd(found[2]), not: !!(found[3] || found[4]) };
      beginning.lastIndex = found.index + 1;
    }
    return undefined;
  };
  const addText = (from: number, to: number) => {
    const written = line.slice(from, to);
    const at = from + written.length - written.trimStart().length;
    if (at < to) pieces.push({ from: at, to, at, value: written.trim() });
  };

  let end = 0;
  for (let found = next(0); found; found = next(end)) {
    addText(end, found.from);
    const { at } = found;
    const quoted = letters[at] === '"';
    const closing = quoted ? letters.indexOf('"', at + 1) : -1;
    end = quoted ? (closing < 0 ? line.length : closing + 1) : (next(at)?.from ?? line.length);
    const value = quoted ? line.slice(at + 1, closing < 0 ? line.length : closing) : line.slice(at, end);
    pieces.push({ ...found, to: end, quoted, closed: closing >= 0, value: value.trim() });
  }
  addText(end, line.length);
  return pieces;
}

/** The pieces that stand in one row of ORs with this one. One of them is enough, so they do not limit each other. */
export function besideOr(pieces: Piece[], piece: Piece | undefined): Piece[] {
  const index = pieces.indexOf(piece!);
  if (index < 0) return [];
  let [first, last] = [index, index];
  while (pieces[first].or && first > 0) first--;
  while (pieces[last + 1]?.or) last++;
  return pieces.slice(first, last + 1);
}

/** How a name stands in the line, so that it ends where it should. */
export const inQuotes = (name: string) => `"${plainly(name).replaceAll('"', '').trim()}"`;

/** With its accents: “sąd” and “sad” are two tags. */
const nameKey = (word: Word, value: string) => `${word} ${plainly(value).replaceAll('"', '').trim().normalize('NFC').toLowerCase()}`;

/** Whether a name or a word in it begins with this. “vacation” is not what somebody means with “cat”. */
const begins = (name: string, typed: string) => ` ${folded(name).replace(/[^\p{L}\p{N}]+/gu, ' ')}`.includes(` ${folded(typed).replace(/[^\p{L}\p{N}]+/gu, ' ').trim()}`);

const seasons: Record<string, string> = { spring: '03', summer: '06', autumn: '09', winter: '12' };

/** 2024, 2024-07, 2024-07-19 or 19.07.2024 */
function timeIn(value: string): string | undefined {
  const [, day, month, year] = /^(\d{1,2})\.(\d{1,2})\.(\d{4})$/.exec(value) ?? [];
  const time = year ? `${year}-${month.padStart(2, '0')}-${day.padStart(2, '0')}` : value;
  return /^\d{4}(-\d\d){0,2}$/.test(time) && inCalendar(time) ? time : undefined;
}

/** `after` begins with the first day of a time, and `before` ends on the day before it. */
function timeOf(word: Word, time: string): string {
  if (word === 'date') return time;
  const [year, part = '01', day = '01'] = time.split('-');
  const first = `${year}-${seasons[part] ?? part}-${day}`;
  return word === 'after' ? `${first}..` : `..${moved(first, -24 * 60).slice(0, 10)}`;
}

/** What can stand after a word of which the page has the list itself. Other names count as well, and are not shown. */
type Choice = { name: string; condition: Condition; others?: string[] };

const synonyms: Record<string, string[]> = { heic: ['heif'], people: ['person', 'face', 'faces'], caption: ['title'], tag: ['tags'], album: ['albums'], favourite: ['favorite', 'favourites'] };

function listFor(word: Word): Choice[] {
  if (word === 'format') return [...Object.entries(types).map(([ending, name]): Choice => ({ name, condition: ['type', ending], others: [ending, ...(synonyms[ending] ?? [])] })), { name: 'RAW', condition: ['is', 'raw'] }];
  if (word === 'stars') return starred.map((name, index) => ({ name: String(index + 1), condition: ['is', name] }));
  if (word === 'is') return [{ name: t.search.values.favourite, condition: ['is', 'favourite'], others: ['favourite', ...synonyms.favourite] }];
  if (word !== 'has') return [];
  return [...things.map((thing): Choice => ({ name: t.search.values[thing], condition: ['has', thing], others: [thing, ...(synonyms[thing] ?? [])] })), { name: t.search.values.place, condition: ['is', 'located'], others: ['place'] }];
}

const namesOf = ({ name, others = [] }: Choice) => [name, ...others].map(folded);

/** What can be told without asking */
function told(word: Word, value: string): Condition | undefined {
  if (word === 'file') return ['name', value];
  const one = listFor(word).find((choice) => namesOf(choice).includes(folded(value)));
  if (one) return one.condition;
  const time = word === 'after' || word === 'before' || word === 'date' ? timeIn(value) : undefined;
  return time ? ['taken', timeOf(word, time)] : undefined;
}

/** The choices for a word of which the page has the list itself */
export const choicesFor = (word: Word, value: string) => listFor(word).filter((choice) => namesOf(choice).some((name) => name.startsWith(folded(value))));

/** The kind of suggestion that has the names for a word */
export const kindFor = (word: Word): Suggestion['kind'] | undefined =>
  word === 'after' || word === 'before' ? 'date' : word === 'format' || word === 'stars' || word === 'has' || word === 'file' || word === 'is' ? undefined : word;

/** A condition of the kind that a word makes, where several of a kind mean one or the other */
const examples: Partial<Record<Word, Condition>> = { place: ['place', '1'], camera: ['camera', 'X'], folder: ['folder', 'f'], date: ['taken', '2024'], after: ['taken', '2024'], before: ['taken', '2024'] };

/** The conditions that a suggestion for this word has to fit. Another place does not have to be in the same photo as the first one. */
export const besides = (word: Word | undefined, conditions: Condition[]) => {
  const example = word && examples[word];
  return example ? conditions.filter((one) => !alternatives(one, example)) : conditions;
};

/** The word for a suggestion, if there is one. */
export const wordOf = ({ kind }: Suggestion): Word | undefined => (kind === 'meaning' || kind === 'uploader' ? undefined : kind);

/** What a suggestion means after this word */
function meant(word: Word, suggestion: Suggestion): Condition | undefined {
  const condition = filterOf(suggestion.condition);
  return condition?.[0] === 'taken' ? ['taken', timeOf(word, condition[1])] : condition;
}

/** Names that somebody has chosen or that the server has told. What was asked for once does not have to be asked for again. */
export class Names {
  #chosen = new Map<string, Condition>();
  #asked = new Map<string, Promise<Suggestion[]>>();
  #ask: (kind: Suggestion['kind'], text: string) => Promise<Suggestion[]>;

  constructor(ask: (kind: Suggestion['kind'], text: string) => Promise<Suggestion[]>) {
    this.#ask = ask;
  }

  /** The name under which this thing stands in the line from now on. A second one of the same name gets a number. */
  choose(word: Word, name: string, suggestion: Suggestion): string {
    const condition = meant(word, suggestion);
    if (!condition) return name;
    for (let number = 1; ; number++) {
      const own = number > 1 ? `${name} (${number})` : name;
      const other = this.#chosen.get(nameKey(word, own));
      if (other && String(other) !== String(condition)) continue;
      this.#chosen.set(nameKey(word, own), condition);
      return own;
    }
  }

  /** For the next line, because there can be new names by then. */
  forget() {
    this.#chosen.clear();
    this.#asked.clear();
  }

  known = (word: Word, name: string): Condition | undefined => this.#chosen.get(nameKey(word, name)) ?? told(word, name);

  /** `fitting` is how many things can be meant. */
  async find(word: Word, name: string): Promise<{ condition?: Condition; exact: boolean; fitting: number }> {
    const condition = this.known(word, name);
    const kind = kindFor(word);
    if (condition || !kind) return { condition, exact: !!condition, fitting: 0 };
    const key = `${kind} ${folded(name)}`;
    const asked = this.#asked.get(key) ?? this.#ask(kind, name);
    this.#asked.set(key, asked);
    try {
      const all = await asked;
      const exact = all.filter((one) => one.exact);
      // For the server, “sąd” and “sad” are the same, and the accents decide. With “John (Friends)” there is a second John.
      const same = exact.filter(({ label }) => nameKey(word, label.replace(/ \(.*\)$/, '')) === nameKey(word, name));
      const some = same.length === 1 ? same : exact.length ? exact : all.filter(({ label }) => begins(label, name));
      return { condition: some.length === 1 ? meant(word, some[0]) : undefined, exact: exact.length > 0, fitting: some.length };
    } catch (failure) {
      this.#asked.delete(key);
      throw failure;
    }
  }
}

/** What Enter will do with a line */
export type Reading = {
  conditions: Condition[];
  /** What is left of the line */
  text: string;
  /** Why it cannot be searched like this, and for which piece. A name can still become clear while somebody writes on. */
  problem?: { says: string; piece: Piece; name: boolean };
};

/** Nobody writes a longer name without quotation marks. */
const longest = 5;

export async function read(line: string, names: Names): Promise<Reading> {
  const pieces = piecesIn(line);
  const found = await Promise.all(pieces.map(async (piece): Promise<{ condition?: Condition; text?: string; says?: string }> => {
    const { word, value, quoted } = piece;
    if (!word) return { text: value };
    if (!value) return { says: t.search.problems.empty(t.search.typed[word]) };
    // A part of a name of a file is one word, or stands in quotation marks.
    const parts = quoted ? [value] : value.split(/\s+/).slice(0, word === 'file' ? 1 : longest);
    const whole = await names.find(word, quoted ? value : parts.join(' '));
    const rest = (length: number) => (quoted ? '' : value.split(/\s+/).slice(length).join(' '));
    if (whole.exact) return whole.condition ? { condition: whole.condition, text: rest(parts.length) } : { says: t.search.problems.several(value) };
    // `tag:Sea beach` is the tag Sea and a text, unless it can also be the beginning of a longer name.
    for (let length = parts.length - 1; length; length--) {
      const name = parts.slice(0, length).join(' ');
      const answer = await names.find(word, name);
      if (!answer.exact) continue;
      if (whole.fitting) return { says: t.search.problems.unclear(value) };
      return answer.condition ? { condition: answer.condition, text: rest(length) } : { says: t.search.problems.several(name) };
    }
    if (whole.condition) return { condition: whole.condition, text: rest(parts.length) };
    return { says: whole.fitting ? t.search.problems.unclear(value) : t.search.problems.none[word as Exclude<Word, 'file'>](value) };
  }));

  const reading: Reading = { conditions: [], text: found.map(({ text }) => text).filter(Boolean).join(' ') };
  const conditions: Condition[] = [];
  /** What stands right before an OR, without a text between them */
  let before: Condition | undefined;
  for (const [index, { condition, text, says }] of found.entries()) {
    const piece = pieces[index];
    let wanted = condition && (piece.not ? turned(condition) : condition);
    const either = piece.or && before && wanted ? eitherOf(before, wanted) : undefined;
    // With an OR beside it, nobody can say what an AND belongs to.
    const mixed = piece.and && (pieces[index - 1]?.or || pieces[index + 1]?.or) ? t.search.problems.mixed : undefined;
    const apart = mixed ?? ((piece.or && !either && !(before && wanted && alternatives(before, wanted))) || ((condition || index) && beginsWithOr(text ?? '')) ? t.search.problems.or : undefined);
    if (says ?? apart) reading.problem ??= { says: (says ?? apart)!, piece, name: !!says };
    if (either) {
      conditions.pop();
      wanted = either;
    }
    if (wanted) conditions.push(wanted);
    before = text ? undefined : wanted;
  }
  reading.conditions = asOnePeriod(conditions.filter((one, index) => index === conditions.findIndex((other) => String(other) === String(one))));
  return reading;
}

/** `after:` and `before:` together are one label. */
function asOnePeriod(conditions: Condition[]): Condition[] {
  const from = conditions.filter(([kind, value]) => kind === 'taken' && value.endsWith('..'));
  const until = conditions.filter(([kind, value]) => kind === 'taken' && value.startsWith('..'));
  if (from.length !== 1 || until.length !== 1 || from[0][1].slice(0, 10) > until[0][1].slice(2)) return conditions;
  const both: Condition = ['taken', `${from[0][1]}${until[0][1].slice(2)}`];
  return conditions.flatMap((one) => (one === from[0] ? [both] : one === until[0] ? [] : [one]));
}

/** The conditions in words: “John Smith, (Sopot or Hel), not Xiaomi”. Without the brackets, this could mean any of the three. */
export const inWords = (conditions: Condition[]) => groupsOf(conditions).map((group, _, all) => {
  const said = group.map((one) => {
    const other = leavesOut(one) && !absenceOf(one) ? turned(one) : undefined;
    return other ? t.search.not(nameOf(other) ?? other[1]) : (nameOf(one) ?? one[1]);
  }).join(` ${t.search.or} `);
  return all.length > 1 && (group.length > 1 || isEither(group[0])) ? `(${said})` : said;
}).join(', ');
