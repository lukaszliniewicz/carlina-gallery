import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { session } from '../session.svelte';
import FaceSettings from './FaceSettings.svelte';

const path = '/api/v1/admin/settings/faces';
const off = { enabled: false, searched: 0, waiting: 0, failed: 0, faces: 0, by_hand: 0 };

async function show(current: Partial<typeof off>, routes: Record<string, unknown> = {}) {
  const server = fakeServer({ [`GET ${path}`]: { ...off, ...current }, 'GET /api/v1/config/public': { people: true }, ...routes });
  render(FaceSettings, { auth: signedIn() });
  const choice = screen.getByRole<HTMLInputElement>('checkbox', { name: /Find faces in the photos/ });
  await waitFor(() => expect(choice.closest('fieldset')?.disabled).toBe(false));
  return { server, choice, user: userEvent.setup() };
}

describe('settings for faces', () => {
  it('starts the search and says how far it is', async () => {
    const { server, choice, user } = await show({}, { [`PUT ${path}`]: { ...off, enabled: true, waiting: 1200 } });
    expect(choice.checked).toBe(false);
    expect(screen.queryByRole('status')).toBeNull();
    expect(screen.queryByRole('button')).toBeNull();
    await user.click(choice);
    expect(await screen.findByText(/^1,200 photos are still to be searched\./)).toBeTruthy();
    expect(server.calls(`PUT ${path}`)[0].body).toEqual({ enabled: true });
    // The list on the left shows the page "People" from now on.
    await waitFor(() => expect(session.config?.people).toBe(true));
  });

  it('keeps the former choice when the new one could not be saved', async () => {
    const { choice, user } = await show({ enabled: true, searched: 3, faces: 2 }, { [`PUT ${path}`]: status(503) });
    expect(screen.getByText('All photos have been searched.')).toBeTruthy();
    await user.click(choice);
    expect((await screen.findByRole('alert')).textContent).toContain('could not be saved');
    expect(choice.checked).toBe(true);
  });

  it('tries photos again that could not be searched', async () => {
    const { user } = await show({ enabled: true, searched: 3, failed: 1 }, { [`POST ${path}/retry`]: { ...off, enabled: true, searched: 3, waiting: 1 } });
    await user.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText(/^One photo is still to be searched\./)).toBeTruthy();
  });

  it('deletes everything only after a question', async () => {
    const { server, user } = await show({ searched: 3, faces: 2100 }, { [`DELETE ${path}`]: off });
    expect(screen.getByText('2,100 faces from before are still stored.')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Delete everything about faces' }));
    expect(screen.queryByText(/marked by hand/)).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(server.calls(`DELETE ${path}`)).toHaveLength(0);
    await user.click(screen.getByRole('button', { name: 'Delete everything about faces' }));
    await user.click(screen.getByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(screen.queryByRole('button')).toBeNull());
    expect(server.calls(`DELETE ${path}`)).toHaveLength(1);
  });

  it('can also delete faces of which all were marked by hand', async () => {
    const { server, user } = await show({ by_hand: 1 }, { [`DELETE ${path}`]: off });
    await user.click(screen.getByRole('button', { name: 'Delete everything about faces' }));
    await user.click(screen.getByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(server.calls(`DELETE ${path}`)).toHaveLength(1));
  });

  it('says before that which faces would never come back', async () => {
    const { user } = await show({ searched: 3, faces: 2100, by_hand: 12 });
    await user.click(screen.getByRole('button', { name: 'Delete everything about faces' }));
    expect(screen.getByText('12 of the faces were marked by hand. The gallery will not find them again by itself.')).toBeTruthy();
  });
});
