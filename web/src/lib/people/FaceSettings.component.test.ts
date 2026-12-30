import { cleanup, render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { session } from '../session.svelte';
import FaceSettings from './FaceSettings.svelte';

const path = '/api/v1/admin/settings/faces';
const builtIn = { name: 'sface', state: 'in_use', bytes: 160_260_914, fetched_bytes: 0, problem: '' };
const stronger = { ...builtIn, name: 'buffalo_l' };
const off = { enabled: false, searched: 0, waiting: 0, failed: 0, faces: 0, by_hand: 0, model: builtIn };

async function show(current: Partial<typeof off>, routes: Record<string, unknown> = {}) {
  const server = fakeServer({ [`GET ${path}`]: { ...off, ...current }, 'GET /api/v1/config/public': { people: true }, ...routes });
  render(FaceSettings, { auth: signedIn() });
  const choice = (name: RegExp) => screen.getByRole<HTMLInputElement>('radio', { name });
  await waitFor(() => expect(choice(/^No/).closest('fieldset')?.disabled).toBe(false));
  const chosen = () => screen.getAllByRole<HTMLInputElement>('radio').find(({ checked }) => checked)?.value;
  return { server, choice, chosen, user: userEvent.setup() };
}

describe('settings for faces', () => {
  it('starts the search and says how far it is', async () => {
    const { server, choice, chosen, user } = await show({}, { [`PUT ${path}`]: { ...off, enabled: true, waiting: 1200 } });
    expect(chosen()).toBe('off');
    expect(screen.queryByRole('status')).toBeNull();
    expect(screen.queryByRole('button')).toBeNull();
    await user.click(choice(/built-in/));
    expect(await screen.findByText(/^1,200 photos are still to be searched\./)).toBeTruthy();
    expect(server.calls(`PUT ${path}`)[0].body).toEqual({ enabled: true, model: 'sface' });
    // The list on the left shows the page "People" from now on.
    await waitFor(() => expect(session.config?.people).toBe(true));
  });

  it('keeps the former choice when the new one could not be saved', async () => {
    const { server, choice, chosen, user } = await show({ enabled: true, searched: 3, faces: 2 }, { [`PUT ${path}`]: status(503) });
    expect(screen.getByText('All photos have been searched.')).toBeTruthy();
    await user.click(choice(/^No/));
    expect((await screen.findByRole('alert')).textContent).toContain('could not be saved');
    expect(server.calls(`PUT ${path}`)[0].body).toEqual({ enabled: false });
    expect(chosen()).toBe('sface');
  });

  it('gets the stronger model only after somebody has accepted its terms', async () => {
    const { server, choice, chosen, user } = await show({ enabled: true, searched: 3, faces: 2 }, {
      [`PUT ${path}`]: { ...off, enabled: true, faces: 2, model: { ...stronger, state: 'fetching', fetched_bytes: 40_000_000 } }
    });
    await user.click(choice(/stronger/));
    expect(screen.getByText(/for non-commercial research purposes only/)).toBeTruthy();
    expect(screen.getByText(/GitHub once, 160 MB/)).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Read the terms' }).getAttribute('href')).toContain('insightface');
    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(chosen()).toBe('sface');
    expect(server.calls(`PUT ${path}`)).toHaveLength(0);

    await user.click(choice(/stronger/));
    await user.click(screen.getByRole('button', { name: 'Accept and download' }));
    expect(await screen.findByText(/40 of 160 MB are here\. Until it is ready, the built-in one is at work\./)).toBeTruthy();
    expect(server.calls(`PUT ${path}`)[0].body).toEqual({ enabled: true, model: 'buffalo_l', terms_accepted: true });
    expect(screen.queryByRole('button', { name: 'Accept and download' })).toBeNull();
    expect(chosen()).toBe('buffalo_l');
  });

  it('says why the stronger model does not come, and tries again', async () => {
    const { server, user } = await show({ enabled: true, model: { ...stronger, state: 'fetching', problem: 'no_room' } }, {
      [`PUT ${path}`]: { ...off, enabled: true, waiting: 1200, model: { ...stronger, state: 'learning' } }
    });
    expect(screen.getByText(/not enough space for the model/)).toBeTruthy();
    expect(screen.queryByRole('progressbar')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText(/^The stronger model still has to look at the faces in 1,200 photos\./)).toBeTruthy();
    expect(server.calls(`PUT ${path}`)[0].body).toEqual({ enabled: true, model: 'buffalo_l', terms_accepted: true });
  });

  it('does not promise that a model takes over that could not look at all faces', async () => {
    await show({ enabled: true, searched: 9, model: { ...stronger, state: 'learning' } });
    expect(screen.getByText(/takes over in a few minutes\.$/)).toBeTruthy();
    cleanup();
    await show({ enabled: true, searched: 9, failed: 2, model: { ...stronger, state: 'learning' } });
    expect(screen.getByText(/^The new model could not look at all faces\./)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Try again' })).toBeTruthy();
  });

  it('does not ask again about terms that were accepted before', async () => {
    const { server, choice, user } = await show({ faces: 2, model: stronger }, { [`PUT ${path}`]: { ...off, enabled: true, model: stronger } });
    await user.click(choice(/stronger/));
    await waitFor(() => expect(server.calls(`PUT ${path}`)).toHaveLength(1));
    expect(screen.queryByRole('button', { name: 'Accept and download' })).toBeNull();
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
