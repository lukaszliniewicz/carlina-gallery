import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import PreviewSettings from './PreviewSettings.svelte';
import { fakeServer, status } from '../test/fake-server';
import { session } from '../test/fixtures';

const path = '/api/v1/admin/settings/previews';

async function show(current: { waiting?: number; failed?: number } = {}) {
  const state = { format: 'jpeg', quality: 'balanced', large_in_advance: false, waiting: 0, failed: 0, ...current };
  const server = fakeServer({
    [`GET ${path}`]: () => ({ ...state }),
    [`PUT ${path}`]: { ...state, large_in_advance: true, waiting: 1200 },
    [`POST ${path}/retry`]: { ...state, waiting: state.failed, failed: 0 },
    [`POST ${path}/remake`]: { ...state, waiting: 900 }
  });
  render(PreviewSettings, { auth: session() });
  const advance = screen.getByRole<HTMLInputElement>('checkbox', { name: /large previews in advance/ });
  await waitFor(() => expect(advance.disabled || advance.closest('fieldset')?.disabled).toBe(false));
  return { server, advance, user: userEvent.setup() };
}

describe('preview settings', () => {
  it('saves the choice at once and shows what is left to do', async () => {
    const { server, advance, user } = await show();
    expect(screen.getByText('All previews are ready.')).toBeTruthy();
    await user.click(advance);
    expect(await screen.findByText('1,200 photos are waiting for previews.')).toBeTruthy();
    expect(server.calls(`PUT ${path}`).map((request) => request.body)).toEqual([{ format: 'jpeg', quality: 'balanced', large_in_advance: true }]);
  });

  it('undoes the choice when it could not be saved', async () => {
    const { server, advance, user } = await show();
    server.on(`PUT ${path}`, status(503));
    await user.click(advance);
    expect((await screen.findByRole('alert')).textContent).toContain('could not be saved');
    expect(advance.checked).toBe(false);
  });

  it('no longer asks to reload the page once the setting has arrived', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = fakeServer({ [`GET ${path}`]: status(503) });
    render(PreviewSettings, { auth: session() });
    expect((await screen.findByRole('alert')).textContent).toContain('could not be loaded');
    server.on(`GET ${path}`, { large_in_advance: false, waiting: 0, failed: 0 });
    await vi.advanceTimersByTimeAsync(5_100);
    expect(await screen.findByText('All previews are ready.')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
    vi.useRealTimers();
  });

  it('tries photos again that could not be read', async () => {
    const { user } = await show({ failed: 1 });
    expect(screen.getByText('One photo could not be read.')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText('One photo is waiting for previews.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
  });

  it('makes everything again', async () => {
    const { user } = await show();
    await user.click(screen.getByRole('button', { name: 'Make all previews again' }));
    expect(await screen.findByText('900 photos are waiting for previews.')).toBeTruthy();
  });
});
