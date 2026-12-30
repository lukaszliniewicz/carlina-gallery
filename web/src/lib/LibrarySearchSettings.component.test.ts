import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import LibrarySearchSettings from './LibrarySearchSettings.svelte';
import { fakeServer, status } from '../test/fake-server';
import { library, session, uuid } from '../test/fixtures';

const path = `/api/v1/libraries/${library.library_id}/search`;
const local = { space_id: uuid(1), provider: 'local', name: 'Local search service', external: false, works: true, ready: 1200, waiting: 1, failed: 0, approvals: [] };
const google = {
  space_id: uuid(2), provider: 'google', name: 'Google Cloud', external: true, works: true, ready: 0, waiting: 0, failed: 0,
  approvals: [
    { source_id: '', allowed: false, outdated: false, yours: true },
    { source_id: uuid(11), allowed: false, outdated: true, yours: true },
    { source_id: uuid(12), allowed: true, outdated: false, yours: false }
  ]
};
const sources = [
  { source_binding_id: uuid(11), kind: 'local_readonly', root_label: 'Family photos' },
  { source_binding_id: uuid(12), kind: 'nextcloud_dav', connector_display_name: 'Ben', root_path: '/Photos/Phone' }
];

async function show(current: Record<string, unknown>, routes: Record<string, unknown> = {}) {
  const server = fakeServer({ [`GET ${path}`]: { enabled: true, paused: false, models: [local], ...current }, 'GET /api/v1/sources': { sources }, ...routes });
  render(LibrarySearchSettings, { auth: session(), membership: library, describing: [], onasking: () => {}, onallowed: async () => true });
  await waitFor(() => expect(server.calls(`GET ${path}`)).toHaveLength(1));
  return { server, user: userEvent.setup() };
}

describe('search settings of a library', () => {
  it('switches search on', async () => {
    const { server, user } = await show({ enabled: false }, { [`PUT ${path}`]: { enabled: true, paused: false, models: [local] } });
    const choice = await screen.findByRole<HTMLInputElement>('checkbox', { name: /Find photos by what they show/ });
    await waitFor(() => expect(choice.closest('fieldset')?.disabled).toBe(false));
    expect(screen.queryByRole('status')).toBeNull();
    await user.click(choice);
    expect(await screen.findByText('1,200 photos can be found.')).toBeTruthy();
    expect(screen.getByText('One photo is waiting.')).toBeTruthy();
    expect(server.calls(`PUT ${path}`)[0].body).toEqual({ enabled: true });
  });

  it('undoes the choice when it could not be saved', async () => {
    const { user } = await show({}, { [`PUT ${path}`]: status(503) });
    const choice = await screen.findByRole<HTMLInputElement>('checkbox', { name: /Find photos/ });
    await waitFor(() => expect(choice.checked).toBe(true));
    await user.click(choice);
    expect((await screen.findByRole('alert')).textContent).toContain('could not be saved');
    expect(choice.checked).toBe(true);
  });

  it('tries failed photos again', async () => {
    const { user } = await show({ models: [{ ...local, failed: 3 }] }, { [`POST ${path}/retry`]: { enabled: true, paused: false, models: [{ ...local, waiting: 4 }] } });
    expect(await screen.findByText(/3 photos have failed/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText('4 photos are waiting.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
  });

  it('asks a manager to take over from somebody who has left', async () => {
    const { server, user } = await show({ paused: true }, { [`PUT ${path}`]: { enabled: true, paused: false, models: [local] } });
    await user.click(await screen.findByRole('button', { name: 'Switch it on again' }));
    expect(await screen.findByText('1,200 photos can be found.')).toBeTruthy();
    expect(server.calls(`PUT ${path}`)[0].body).toEqual({ enabled: true });
  });

  it('sends photos to an external model only after they were allowed', async () => {
    const allowed = { ...google, approvals: google.approvals.map((one) => ({ ...one, allowed: true, outdated: false })) };
    const { server, user } = await show({ models: [google] }, { [`PUT ${path}/models/${google.space_id}`]: { enabled: true, paused: false, models: [allowed] } });
    const form = await screen.findByRole('group', { name: 'Which photos may Google Cloud have?' });
    const uploaded = within(form).getByRole<HTMLInputElement>('checkbox', { name: 'Uploaded photos' });
    const outdated = await within(form).findByRole<HTMLInputElement>('checkbox', { name: /Family photos.*Confirm it again/ });
    const foreign = within(form).getByRole<HTMLInputElement>('checkbox', { name: /Ben, folder Phone/ });
    expect([uploaded.checked, outdated.checked, foreign.checked, foreign.disabled]).toEqual([false, true, true, true]);

    await user.click(uploaded);
    await user.click(within(form).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(within(form).getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true));
    expect(server.calls(`PUT ${path}/models/${google.space_id}`)[0].body).toEqual({ uploaded: true, source_ids: [uuid(11)] });
    expect(uploaded.checked).toBe(true);
  });

  it('saves one consent after the other', async () => {
    const other = { ...google, space_id: uuid(3), provider: 'other', name: 'Another model' };
    const { user, server } = await show({ models: [google, other] }, { [`PUT ${path}/models/${google.space_id}`]: () => new Promise(() => {}) });
    const [first, second] = await screen.findAllByRole<HTMLFieldSetElement>('group', { name: /Which photos may/ });
    await user.click(within(first).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect([first.disabled, second.disabled]).toEqual([true, true]));
    expect(server.calls(`PUT ${path}/models/${google.space_id}`)).toHaveLength(1);
  });

  it('asks about the next model while the present one still answers', async () => {
    await show({ models: [local, google] });
    expect(await screen.findByText('1,200 photos can be found.')).toBeTruthy();
    expect(screen.getByRole('group', { name: 'The gallery is changing to Google Cloud. Which photos may it have?' })).toBeTruthy();
  });

  it('says that the model of the gallery is still on its way', async () => {
    await show({ models: [{ ...local, name: 'SigLIP 2', works: false, fetching: true, ready: 0, waiting: 5 }] });
    expect(await screen.findByText(/SigLIP 2 is still on its way/)).toBeTruthy();
    expect(screen.queryByText(/does not answer/)).toBeNull();
  });

  it('says so when there is no model', async () => {
    await show({ enabled: false, models: [] });
    expect(await screen.findByText('There is no model for search yet.')).toBeTruthy();
    expect(screen.queryByRole('checkbox')).toBeNull();
  });
});
