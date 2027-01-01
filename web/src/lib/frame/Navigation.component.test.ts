import { render, screen, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { tick } from 'svelte';
import { expect, it, onTestFinished } from 'vitest';
import { visit } from '../../test/app-state';
import { config, session as signedIn } from '../../test/fixtures';
import { setNarrow } from '../appearance';
import { session } from '../session.svelte';
import Navigation from './Navigation.svelte';

function open(path: string) {
  window.history.replaceState({}, '', path);
  session.config = config;
  session.signedIn(signedIn());
  onTestFinished(() => setNarrow(false));
  return { ...render(Navigation), user: userEvent.setup() };
}
const root = document.documentElement;

it('has the list of settings beside the places, and leads back to where somebody was', async () => {
  open('/albums/a?order=name');
  expect(screen.queryByRole('navigation', { name: 'Settings' })).toBeNull();
  visit('/settings/account');
  const list = await screen.findByRole('navigation', { name: 'Settings' });
  expect(within(list).getByRole('link', { name: 'My account' }).getAttribute('aria-current')).toBe('page');
  expect(root.dataset.column).toBe('settings');
  visit('/settings/map');
  await tick();
  expect(screen.getByRole('link', { name: 'Back to the gallery' }).getAttribute('href')).toBe('/albums/a?order=name');
  visit('/');
  await tick();
  expect(root.dataset.column).toBeUndefined();
});

it('stays narrow if somebody wants it so', async () => {
  const { user, unmount } = open('/');
  await user.click(screen.getByRole('button', { name: 'Narrower' }));
  expect([root.dataset.side, localStorage.getItem('side')]).toEqual(['narrow', 'narrow']);
  unmount();
  render(Navigation);
  await user.click(screen.getByRole('button', { name: 'Wider' }));
  expect([root.dataset.side, localStorage.getItem('side')]).toEqual([undefined, null]);
});
