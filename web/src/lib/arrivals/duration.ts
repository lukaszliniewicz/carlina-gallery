import { locale } from '../text';

/** A rough time in words, or nothing if it is hardly worth waiting for. There is never just one hour or day, because Polish would need another form of it. */
export function roughly(minutes: number): string | undefined {
  const say = (count: number, unit: 'minute' | 'hour' | 'day') =>
    new Intl.NumberFormat(locale, { style: 'unit', unit, unitDisplay: 'long' }).format(count);
  if (minutes < 1.5) return undefined;
  if (minutes < 10) return say(Math.round(minutes), 'minute');
  if (minutes < 90) return say(Math.round(minutes / 5) * 5, 'minute');
  if (minutes < 36 * 60) return say(Math.round(minutes / 60), 'hour');
  return say(Math.round(minutes / 60 / 24), 'day');
}
