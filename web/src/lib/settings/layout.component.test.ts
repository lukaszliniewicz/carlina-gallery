import { render, screen } from '@testing-library/svelte';
import { createRawSnippet } from 'svelte';
import { expect, it } from 'vitest';
import Layout from '../../routes/(gallery)/settings/+layout.svelte';
import { config, library, session as signedIn } from '../../test/fixtures';
import { session } from '../session.svelte';

function open(path: string, role: 'owner' | 'viewer') {
  window.history.replaceState({}, '', path);
  session.config = config;
  session.signedIn(signedIn({ user: { system_role: 'user' }, memberships: [{ ...library, role }] }));
  render(Layout, { children: createRawSnippet(() => ({ render: () => '<p>Results</p>' })) });
}

it('leads back to the page above', () => {
  open('/settings/descriptions/a', 'owner');
  expect(screen.getByRole('link', { name: 'Descriptions', current: false }).getAttribute('href')).toBe('/settings/descriptions');
});

it('leads somebody to all settings who may not see the page above', () => {
  open('/settings/descriptions/a', 'viewer');
  expect(screen.queryByText('Results')).toBeNull();
  expect(screen.getByRole('link', { name: 'All settings' }).getAttribute('href')).toBe('/settings');
});
