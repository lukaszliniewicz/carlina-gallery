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

/** July 2024 */
export const monthName = (month: string) =>
  month === undated ? t.photos.undated : write(month, { month: 'long', year: 'numeric' });

/** A day above its photos, as long as the room allows. The year is left out in the present one. */
export function dayName(day: string, room: number, today = new Date()): string {
  if (!day) return room > 130 ? t.photos.undated : t.photos.undatedShort;
  const year = Number(day.slice(0, 4)) === today.getFullYear() ? undefined : 'numeric';
  if (room > 250) return write(day, { weekday: 'long', day: 'numeric', month: 'long', year });
  return write(day, { weekday: room > 130 ? 'short' : undefined, day: 'numeric', month: 'short' });
}

/** 19 July 2024, 14:03 */
export const moment = (taken: string, dayOnly = false) =>
  write(taken, { day: 'numeric', month: 'long', year: 'numeric', ...(dayOnly ? {} : { hour: '2-digit', minute: '2-digit' }) });
