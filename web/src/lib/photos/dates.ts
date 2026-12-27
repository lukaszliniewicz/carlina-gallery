import { locale, t } from '../text';
import { undated } from './api';

// Dates of photos have no time zone. They are read and written as if they were all in UTC, so nothing shifts.
const formats = new Map<string, Intl.DateTimeFormat>();

function write(date: string, options: Intl.DateTimeFormatOptions): string {
  const key = JSON.stringify(options);
  let format = formats.get(key);
  if (!format) formats.set(key, (format = new Intl.DateTimeFormat(locale, { ...options, timeZone: 'UTC' })));
  return format.format(new Date(`${date.length === 7 ? `${date}-01` : date.slice(0, 10)}T${date.slice(11) || '00:00:00'}Z`));
}

// Many languages write months and weekdays small. These names stand alone, though, and begin with a capital letter.
const capital = (name: string) => name.charAt(0).toLocaleUpperCase(locale) + name.slice(1);

/** July 2024 */
export const monthName = (month: string) =>
  month === undated ? t.photos.undated : capital(write(month, { month: 'long', year: 'numeric' }));

/** A day above its photos, as long as the room allows. The year is left out in the present one. In any other, it matters more than the weekday. */
export function dayName(day: string, room: number, today = new Date()): string {
  if (!day) return room > 130 ? t.photos.undated : t.photos.undatedShort;
  const year = Number(day.slice(0, 4)) === today.getFullYear() ? undefined : 'numeric';
  if (room > 250) return capital(write(day, { weekday: 'long', day: 'numeric', month: 'long', year }));
  return capital(write(day, { weekday: room > 130 && !year ? 'short' : undefined, day: 'numeric', month: 'short', year: room > 90 ? year : year && '2-digit' }));
}

/** 19 July 2024, 14:03 */
export const moment = (taken: string, dayOnly = false) =>
  write(taken, { day: 'numeric', month: 'long', year: 'numeric', ...(dayOnly ? {} : { hour: '2-digit', minute: '2-digit' }) });

/** The day for a title: Friday, 19 July 2024, or 19 Jul 2024 where there is little room */
export const dayTitle = (taken: string, short: boolean) =>
  capital(write(taken, short ? { day: 'numeric', month: 'short', year: 'numeric' } : { weekday: 'long', day: 'numeric', month: 'long', year: 'numeric' }));

/** 14:03 */
export const clock = (taken: string) => write(taken, { hour: '2-digit', minute: '2-digit' });

/** The same clock some minutes later, or earlier. */
export const moved = (taken: string, minutes: number) =>
  new Date(Date.parse(`${taken.length === 10 ? `${taken}T00:00` : taken.slice(0, 19)}Z`) + minutes * 60_000).toISOString().slice(0, 19);

/** The time that some photos cover: 19 July 2024, or 1 to 19 July 2024. The language decides how much is written twice. */
export function period(from: string, until: string): string {
  const [first, last] = [from, until].map((day) => new Date(`${day.slice(0, 10)}T00:00:00Z`));
  return new Intl.DateTimeFormat(locale, { day: 'numeric', month: 'long', year: 'numeric', timeZone: 'UTC' }).formatRange(first, last);
}
