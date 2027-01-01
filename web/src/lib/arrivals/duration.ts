import { locale } from '../text';

/** A time that somebody waits for, in words. Ten seconds and more are rounded, because nobody can know it better in advance. */
export function shortly(seconds: number): string {
  const whole = Math.max(1, Math.round(seconds));
  return (whole >= 90 ? roughly(whole / 60) : undefined)
    ?? new Intl.NumberFormat(locale, { style: 'unit', unit: 'second', unitDisplay: 'long' }).format(whole < 10 ? whole : Math.round(whole / 5) * 5);
}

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
