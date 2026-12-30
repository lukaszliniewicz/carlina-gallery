import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { config, library, session, uuid } from '../../test/fixtures';
import Consents from './Consents.svelte';
import Library from './Library.svelte';

const consents = `/api/v1/libraries/${library.library_id}/consents`;
const search = `/api/v1/libraries/${library.library_id}/search`;
const approvals = [
  { source_id: '', allowed: false, outdated: false, yours: true },
  { source_id: uuid(11), allowed: false, outdated: false, yours: false }
];
const rented = { provider: 'rented', name: 'Rented model', approvals };
const google = { provider: 'google', name: 'Google Cloud', approvals };
const allowed = (one: typeof google) => ({ ...one, approvals: [{ ...approvals[0], allowed: true }, approvals[1]] });

function show(providers: unknown[], searching = false, routes: Record<string, unknown> = {}) {
  const model = { space_id: uuid(2), provider: 'google', name: 'Google Cloud', external: true, works: true, ready: 0, waiting: 0, failed: 0, approvals };
  const server = fakeServer({
    [`GET ${consents}`]: { providers }, [`GET ${search}`]: { enabled: true, paused: false, models: [model] },
    'GET /api/v1/sources': { sources: [{ source_binding_id: uuid(11), kind: 'nextcloud_dav', connector_display_name: 'Ben', root_path: '/Photos' }] }, ...routes
  });
  render(Library, { auth: session(), membership: { ...library, role: 'manager' }, config: { ...config, search_results_enabled: searching } });
  return { server, user: userEvent.setup() };
}

describe('what a library lets providers have', () => {
  it('asks which photos may be described outside the gallery', async () => {
    const { server, user } = show([rented], false, { [`PUT ${consents}/rented`]: { providers: [allowed(rented)] } });
    const form = within(await screen.findByRole('group', { name: 'Which photos may Rented model have?' }));
    expect((await form.findByRole<HTMLInputElement>('checkbox', { name: /Ben, folder Photos/ })).disabled).toBe(true);
    const save = form.getByRole<HTMLButtonElement>('button', { name: 'Save' });
    expect(save.disabled).toBe(true);
    await user.click(form.getByRole('checkbox', { name: 'Uploaded photos' }));
    await user.click(save);
    await waitFor(() => expect(save.disabled).toBe(true));
    expect(server.calls(`PUT ${consents}/rented`)[0].body).toEqual({ uploaded: true, source_ids: [] });
    expect(form.getByRole<HTMLInputElement>('checkbox', { name: 'Uploaded photos' }).checked).toBe(true);
  });

  it('keeps what was ticked when it could not be saved', async () => {
    const { user } = show([rented], false, { [`PUT ${consents}/rented`]: status(403, { error: { code: 'consent_forbidden', message: '' } }) });
    const uploaded = await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Uploaded photos' });
    await user.click(uploaded);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toContain('You cannot decide this');
    expect(uploaded.checked).toBe(true);
  });

  it('lets somebody take back what is out of date', async () => {
    const former = { ...rented, approvals: [{ ...approvals[0], outdated: true }] };
    const { server, user } = show([former], false, { [`PUT ${consents}/rented`]: { providers: [{ ...rented, approvals: [approvals[0]] }] } });
    const uploaded = await screen.findByRole<HTMLInputElement>('checkbox', { name: /Uploaded photos/ });
    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' });
    expect([uploaded.checked, save.disabled]).toEqual([true, false]);
    await user.click(uploaded);
    await user.click(save);
    await waitFor(() => expect(save.disabled).toBe(true));
    expect(server.calls(`PUT ${consents}/rented`)[0].body).toEqual({ uploaded: false, source_ids: [] });
  });

  it('asks only once about a provider that also searches', async () => {
    show([google, rented], true);
    expect(await screen.findByText(/It may also describe the photos/)).toBeTruthy();
    await waitFor(() => expect(screen.getAllByRole('group', { name: /Which photos may/ })).toHaveLength(2));
    expect(screen.getAllByRole('group', { name: 'Which photos may Google Cloud have?' })).toHaveLength(1);
  });

  it('lets somebody confirm what is only out of date for descriptions', async () => {
    const [uploaded] = allowed(google).approvals;
    const path = `PUT ${search}/models/${uuid(2)}`;
    const model = { space_id: uuid(2), provider: 'google', name: 'Google Cloud', external: true, works: true, ready: 0, waiting: 0, failed: 0, approvals: [uploaded] };
    const { server, user } = show([{ ...google, approvals: [{ ...uploaded, allowed: false, outdated: true }] }], true, {
      [`GET ${search}`]: { enabled: true, paused: false, models: [model] }, [path]: { enabled: true, paused: false, models: [model] }
    });
    expect(await screen.findByText(/Confirm it again/)).toBeTruthy();
    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' });
    expect(save.disabled).toBe(false);
    server.on(`GET ${consents}`, { providers: [{ ...google, approvals: [uploaded] }] });
    await user.click(save);
    await waitFor(() => expect(screen.queryByText(/Confirm it again/)).toBeNull());
    expect(server.calls(path)[0].body).toEqual({ uploaded: true, source_ids: [] });
    expect(save.disabled).toBe(true);
  });

  describe('while both parts are at work', () => {
    const put = `PUT ${search}/models/${uuid(2)}`;
    const model = { space_id: uuid(2), provider: 'google', name: 'Google Cloud', external: true, works: true, ready: 0, waiting: 0, failed: 0, approvals: allowed(google).approvals };
    const searched = { enabled: true, paused: false, models: [model] };
    const part = async (name: string) => {
      const form = within(await screen.findByRole('group', { name: `Which photos may ${name} have?` }));
      return {
        uploaded: () => form.getByRole<HTMLInputElement>('checkbox', { name: 'Uploaded photos' }),
        save: () => form.getByRole<HTMLButtonElement>('button', { name: 'Save' })
      };
    };

    it('waits until the page knows what was saved, and keeps what was ticked if it does not hear of it', async () => {
      const { user, server } = show([google], true, { [put]: searched });
      await screen.findByText(/It may also describe the photos/);
      const { uploaded, save } = await part('Google Cloud');
      let answer = (_: unknown) => {};
      server.on(`GET ${consents}`, () => new Promise((resolve) => (answer = resolve)));
      await user.click(uploaded());
      await user.click(save());
      await waitFor(() => expect(server.calls(`GET ${consents}`).length).toBeGreaterThan(2));
      expect(uploaded().closest('fieldset')!.disabled).toBe(true);
      answer(status(503));
      expect(await screen.findByRole('alert')).toBeTruthy();
      await waitFor(() => expect(uploaded().closest('fieldset')!.disabled).toBe(false));
      expect([uploaded().checked, save().disabled]).toEqual([true, false]);

      server.on(`GET ${consents}`, { providers: [allowed(google)] });
      await user.click(save());
      await waitFor(() => expect(save().disabled).toBe(true));
      expect(uploaded().checked).toBe(true);
      expect(screen.queryByRole('alert')).toBeNull();
    });

    it('does not go back to what one of them knew before the other one', async () => {
      let answer = (_: unknown) => {};
      const { user, server } = show([google, rented], true, { [put]: searched, [`PUT ${consents}/rented`]: () => new Promise((resolve) => (answer = resolve)) });
      await screen.findByText(/It may also describe the photos/);
      const [other, both] = [await part('Rented model'), await part('Google Cloud')];
      await user.click(other.uploaded());
      await user.click(other.save());
      server.on(`GET ${consents}`, { providers: [allowed(google), rented] });
      await user.click(both.uploaded());
      await user.click(both.save());
      await waitFor(() => expect(both.save().disabled).toBe(true));
      server.on(`GET ${consents}`, { providers: [allowed(google), allowed(rented)] });
      answer({ providers: [google, allowed(rented)] });
      await waitFor(() => expect(other.uploaded().closest('fieldset')!.disabled).toBe(false));
      expect([both.uploaded().checked, other.uploaded().checked, both.save().disabled, other.save().disabled]).toEqual([true, true, true, true]);
    });
  });

  it('keeps what was ticked when the page asks again and gets no answer', async () => {
    const [saved, read] = [Promise.withResolvers<unknown>(), Promise.withResolvers<unknown>()];
    const server = fakeServer({ 'GET /api/v1/sources': { sources: [] }, [`GET ${consents}`]: { providers: [rented] }, [`PUT ${consents}/rented`]: () => saved.promise });
    const { component } = render(Consents, { membership: library });
    const user = userEvent.setup();
    const box = () => screen.getByRole<HTMLInputElement>('checkbox', { name: 'Uploaded photos' });
    await user.click(await screen.findByRole('checkbox', { name: 'Uploaded photos' }));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    // The page asks while this is being saved, so it asks once more after that. Then something else changes, too.
    await component.load();
    server.on(`GET ${consents}`, () => read.promise);
    saved.resolve({ providers: [allowed(rented)] });
    await waitFor(() => expect(server.calls(`GET ${consents}`)).toHaveLength(3));
    server.on(`GET ${consents}`, status(503));
    void component.load();
    expect(await screen.findByRole('alert')).toBeTruthy();
    read.resolve({ providers: [allowed(rented)] });
    await waitFor(() => expect(box().closest('fieldset')!.disabled).toBe(false));
    expect([box().checked, screen.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled]).toEqual([true, false]);
  });

  it('keeps what was saved when an older answer comes late', async () => {
    const { promise, resolve } = Promise.withResolvers<unknown>();
    // With search, the page asks twice.
    const answers = [promise, { providers: [google, rented] }];
    const { user, server } = show([], true, { [`GET ${consents}`]: () => answers.shift(), [`PUT ${consents}/rented`]: { providers: [google, allowed(rented)] } });
    const form = within(await screen.findByRole('group', { name: 'Which photos may Rented model have?' }));
    await user.click(form.getByRole('checkbox', { name: 'Uploaded photos' }));
    await user.click(form.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(form.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true));
    expect(server.calls(`GET ${consents}`)).toHaveLength(2);
    resolve({ providers: [google, rented] });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(form.getByRole<HTMLInputElement>('checkbox', { name: 'Uploaded photos' }).checked).toBe(true);
  });

  it('lets the owner choose another name', async () => {
    const address = `PUT /api/v1/libraries/${library.library_id}/name`;
    const server = fakeServer({
      [`GET ${consents}`]: { providers: [] }, [`GET /api/v1/libraries/${library.library_id}/time-zone`]: { time_zone: 'UTC', choices: ['UTC'] },
      [address]: status(204), 'GET /api/v1/auth/session': session()
    });
    render(Library, { auth: session(), membership: library, config });
    const user = userEvent.setup();
    const name = screen.getByLabelText<HTMLInputElement>('Name of the library');
    const save = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Save' })[0];
    expect([name.value, save.disabled]).toEqual(['My photos', true]);
    await user.clear(name);
    await user.type(name, 'Family ');
    await user.click(save);
    expect(await screen.findByText('The name was changed.')).toBeTruthy();
    expect(server.calls(address)[0].body).toEqual({ name: 'Family' });
  });

  it('says nothing when no provider needs a consent', async () => {
    const { server } = show([]);
    await waitFor(() => expect(server.calls(`GET ${consents}`)).toHaveLength(1));
    expect(screen.queryByRole('heading')).toBeNull();
  });
});
