import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import MapSettings from './MapSettings.svelte';
import { OPEN_FREE_MAP_STYLE } from './maps';
import { fakeServer } from '../test/fake-server';
import { session } from '../test/fixtures';

const settingPath = '/api/v1/admin/settings/map';

function show(current: string, answer: unknown = { style_url: '' }) {
  const server = fakeServer({ 'GET /api/v1/maps/config': { style_url: current }, [`PUT ${settingPath}`]: answer });
  const onsaved = vi.fn();
  render(MapSettings, { auth: session(), onsaved });
  return { server, onsaved, user: userEvent.setup() };
}

describe('map setting', () => {
  it('shows no choice until the saved one has arrived', async () => {
    show(OPEN_FREE_MAP_STYLE);
    const chosen = () => screen.getAllByRole<HTMLInputElement>('radio').filter((radio) => radio.checked).map((radio) => radio.value);

    expect(chosen()).toEqual([]);
    await waitFor(() => expect(chosen()).toEqual(['free']));
  });

  it('saves the free map with two clicks and links to it', async () => {
    const { server, onsaved, user } = show('');
    await waitFor(() => expect(screen.getByRole<HTMLInputElement>('radio', { name: /No map/ }).checked).toBe(true));

    await user.click(screen.getByRole('radio', { name: /OpenFreeMap/ }));
    await user.click(screen.getByRole('button', { name: 'Save' }));

    const link = await screen.findByRole('link', { name: 'Open the map' });
    expect(link.getAttribute('href')).toBe('/?view=places');
    expect(onsaved).toHaveBeenCalledOnce();
    expect(server.requests.filter((r) => r.method === 'PUT').map((r) => r.body)).toEqual([{ style_url: OPEN_FREE_MAP_STYLE }]);
  });

  it('shows the address of another map and removes the map again', async () => {
    const { server, user } = show('https://maps.example.org/style.json');
    const address = await screen.findByRole<HTMLInputElement>('textbox', { name: 'Address of the map style' });
    expect(address.value).toBe('https://maps.example.org/style.json');

    await user.click(screen.getByRole('radio', { name: /No map/ }));
    await user.click(screen.getByRole('button', { name: 'Save' }));

    expect((await screen.findByRole('status')).textContent).toContain('Saved.');
    expect(screen.queryByRole('link', { name: 'Open the map' })).toBeNull();
    expect(server.requests.at(-1)?.body).toEqual({ style_url: '' });
  });
});
