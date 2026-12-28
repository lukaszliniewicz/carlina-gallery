import { ask } from '../request';
import { language, t } from '../text';

/** A browser in which this person is signed in. */
export type Device = {
  id: string;
  /** What the browser said about itself */
  browser: string;
  signed_in: string;
  last_seen: string;
  current: boolean;
};

export const changePassword = (present: string, next: string) =>
  ask('/api/v1/account/password', { method: 'POST', body: { present, next } });
export const setPassword = (person: string, next: string) =>
  ask(`/api/v1/admin/users/${encodeURIComponent(person)}/password`, { method: 'POST', body: { next } });
export const switchOn = (person: string) =>
  ask(`/api/v1/admin/users/${encodeURIComponent(person)}/enable`, { method: 'POST', body: {} });

export const allowPrograms = (person: string, allowed: boolean) =>
  ask(`/api/v1/admin/users/${encodeURIComponent(person)}/programs`, { method: 'PUT', body: { allowed } });

/** Only this person sees what is in it, until others get access. Its first tags are in the language of the page. */
export const createLibrary = (name: string, owner: string) =>
  ask('/api/v1/admin/libraries', { method: 'POST', body: { name, owner_id: owner, language } });
export const renameLibrary = (library: string, name: string) =>
  ask(`/api/v1/libraries/${encodeURIComponent(library)}/name`, { method: 'PUT', body: { name } });

export const devices = async () => (await ask<{ devices: Device[] }>('/api/v1/account/devices')).devices;
/** Without a device, all others are signed out. */
export const signOut = (device?: string) =>
  ask('/api/v1/account/devices/sign-out', { method: 'POST', body: device ? { id: device } : {} });

// The first one that fits is right. Most browsers also name others that they are like.
const browsers: [RegExp, string][] = [
  [/Edg/, 'Edge'], [/OPR|Opera/, 'Opera'], [/SamsungBrowser/, 'Samsung Internet'], [/Firefox|FxiOS/, 'Firefox'], [/Chrome|CriOS/, 'Chrome'], [/Safari/, 'Safari']
];
const systems: [RegExp, string][] = [
  [/iPhone/, 'iPhone'], [/iPad/, 'iPad'], [/Android/, 'Android'], [/Windows/, 'Windows'], [/CrOS/, 'ChromeOS'], [/Macintosh/, 'Mac'], [/Linux/, 'Linux']
];

/** Firefox on Windows */
export function deviceName(browser: string): string {
  const [program, system] = [browsers, systems].map((names) => names.find(([sign]) => sign.test(browser))?.[1]);
  return program && system ? t.devices.browserOn(program, system) : (program ?? system ?? t.devices.unknown);
}
