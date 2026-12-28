import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import AISettings from './AISettings.svelte';
import { fakeServer, status } from '../test/fake-server';
import { session, uuid } from '../test/fixtures';

const path = '/api/v1/admin/settings/ai';
const local = {
  key: 'local', kind: 'openclip', name: 'Search service', endpoint: 'http://search.home:8096', has_credential: true, timeout_seconds: 60, can_describe: false,
  models: [{ space_id: uuid(1), name: 'SigLIP2', dimension: 768, state: 'ready', problem: '' }]
};

const google = {
  key: 'google', kind: 'vertex', name: 'Google Cloud', endpoint: '', has_credential: true, timeout_seconds: 60, can_describe: false,
  models: [{ space_id: uuid(2), name: 'Gemini Embedding 2', dimension: 768, state: 'ready', problem: '' }]
};
const search = { space_id: uuid(1), next_space_id: '', ready: 0, waiting: 0, failed: 0, libraries_to_allow: 0 };

function show(providers: unknown[], routes: Record<string, unknown> = {}) {
  const server = fakeServer({ [`GET ${path}`]: { providers }, [`GET ${path}/search`]: search, ...routes });
  render(AISettings, { auth: session() });
  return { server, user: userEvent.setup() };
}

describe('AI providers', () => {
  it('connects the search service from an empty page', async () => {
    const { server, user } = show([], { [`POST ${path}/providers`]: local });
    await user.type(await screen.findByRole('textbox', { name: 'Address' }), 'http://search.home:8096/');
    await user.click(screen.getByRole('button', { name: 'Connect' }));

    expect(await screen.findByRole('heading', { name: 'Search service' })).toBeTruthy();
    expect(screen.getByRole('status').textContent).toContain('No photos have been sent');
    expect(server.calls(`POST ${path}/providers`)[0].body).toEqual({ kind: 'openclip', endpoint: 'http://search.home:8096' });
    expect(screen.queryByRole('button', { name: 'Connect' })).toBeNull();
  });

  it('says why a model could not be connected and keeps what was typed', async () => {
    const refused = status(422, { error: { code: 'provider_no_images', message: 'text only' } });
    const { user } = show([], { [`POST ${path}/providers`]: refused });
    await user.click(await screen.findByRole('radio', { name: /Another model/ }));
    await user.type(screen.getByRole('textbox', { name: 'Address' }), 'https://models.example.com');
    await user.type(screen.getByRole('textbox', { name: 'Name of the model' }), 'text-only');
    await user.click(screen.getByRole('button', { name: 'Connect' }));

    expect((await screen.findByRole('alert')).textContent).toContain('cannot see pictures');
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Name of the model' }).value).toBe('text-only');
  });

  it('changes an address and sends the key only when it was entered again', async () => {
    const { server, user } = show([local], { [`PUT ${path}/providers/local`]: { ...local, endpoint: 'http://new.home:8096' } });
    await user.click(await screen.findByRole('button', { name: 'Change' }));
    const address = screen.getByRole('textbox', { name: 'Address' });
    await user.clear(address);
    await user.type(address, 'http://new.home:8096');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(server.calls(`PUT ${path}/providers/local`)).toHaveLength(1));
    expect(server.calls(`PUT ${path}/providers/local`)[0].body).toEqual({ name: 'Search service', endpoint: 'http://new.home:8096', timeout_seconds: 60 });
  });

  it('asks before it removes a provider', async () => {
    const { server, user } = show([local], { [`DELETE ${path}/providers/local`]: {} });
    vi.stubGlobal('confirm', () => false);
    await user.click(await screen.findByRole('button', { name: 'Remove' }));
    expect(server.calls(`DELETE ${path}/providers/local`)).toHaveLength(0);

    vi.stubGlobal('confirm', () => true);
    await user.click(screen.getByRole('button', { name: 'Remove' }));
    expect((await screen.findByRole('status')).textContent).toBe('Search service has been removed.');
    expect(screen.getByRole('button', { name: 'Connect' })).toBeTruthy();
  });

  it('changes the model for search and shows how far it is', async () => {
    const changing = { ...search, next_space_id: uuid(2), ready: 1200, waiting: 300, libraries_to_allow: 1 };
    const { server, user } = show([local, google], { [`PUT ${path}/search`]: changing });
    const present = await screen.findByRole<HTMLInputElement>('radio', { name: /Search service.*in use now/ });
    const button = screen.getByRole<HTMLButtonElement>('button', { name: 'Change the model' });
    expect([present.checked, button.disabled]).toEqual([true, true]);

    server.on(`GET ${path}/search`, changing);
    await user.click(screen.getByRole('radio', { name: /Google Cloud/ }));
    await user.click(button);
    expect(await screen.findByText(/Google Cloud is looking at the photos: 1,200 done, 300 to go\./)).toBeTruthy();
    expect(screen.getByText(/One library has\s+not allowed it/)).toBeTruthy();
    expect(server.calls(`PUT ${path}/search`)[0].body).toEqual({ space_id: uuid(2) });

    server.on(`PUT ${path}/search`, search);
    server.on(`GET ${path}/search`, search);
    await user.click(screen.getByRole('button', { name: 'Stay with Search service' }));
    await waitFor(() => expect(screen.queryByText(/is looking at the photos/)).toBeNull());
    expect(server.calls(`PUT ${path}/search`)[1].body).toEqual({ space_id: uuid(1) });
    expect(present.checked).toBe(true);
  });

  it('offers no choice between one model', async () => {
    show([local]);
    expect(await screen.findByRole('heading', { name: 'Search service' })).toBeTruthy();
    expect(screen.queryByText('Which model should search use?')).toBeNull();
  });
});
