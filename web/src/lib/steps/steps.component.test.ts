import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { library, session as signedIn, user } from '../../test/fixtures';
import { session } from '../session.svelte';
import Next from './Next.svelte';

const search = `GET /api/v1/libraries/${library.library_id}/search`;
const faces = 'GET /api/v1/admin/settings/faces';
const people = 'GET /api/v1/admin/users';
const choices = 'GET /api/v1/admin/settings/previews/choices';
const chosen = { format: 'jpeg', quality: 'balanced', large_in_advance: true };
/** What the previews take, and how many of the photos have theirs. */
const meanings = (photos: number, ready: number) => ({ photos, ready, measured: false, free_bytes: 1e12, choices: [{ ...chosen, bytes: 80.4e9, seconds: 172_800, opens_ms: 330, first_opens_ms: 330 }] });
const heading = () => screen.queryByRole('heading')?.textContent;

beforeEach(() => {
  localStorage.clear();
  session.signedIn(signedIn({ user: { system_role: 'admin' } }));
});

describe('the next step in a new gallery', () => {
  it('offers one step after the other, and none of them twice', async () => {
    const server = fakeServer({ [choices]: meanings(5000, 5000), [search]: { enabled: false, models: [] }, [faces]: { enabled: false }, [people]: { users: [user(1, 'Ada')] } });
    const page = render(Next);
    const person = userEvent.setup();
    expect((await screen.findByRole('link', { name: 'Set up this search' })).getAttribute('href')).toBe('/settings/ai');
    expect(server.requests).toHaveLength(2);

    await person.click(screen.getByRole('button', { name: 'Not now' }));
    await vi.waitFor(() => expect(heading()).toBe('Find people'));
    await person.click(screen.getByRole('button', { name: 'Not now' }));
    expect((await screen.findByRole('link', { name: 'Add an account' })).getAttribute('href')).toBe('/settings/accounts');
    await person.click(screen.getByRole('button', { name: 'Not now' }));
    await vi.waitFor(() => expect(heading()).toBeUndefined());

    page.unmount();
    const before = server.requests.length;
    render(Next);
    await Promise.resolve();
    expect(server.requests).toHaveLength(before);
  });

  it('leaves out what is done and what cannot be told, and asks later about that', async () => {
    const server = fakeServer({ [choices]: meanings(5000, 5000), [search]: { enabled: true, models: [{}] }, [faces]: () => status(404), [people]: { users: [user(1, 'Ada')] } });
    const page = render(Next);
    await vi.waitFor(() => expect(heading()).toBe('Let others in'));
    page.unmount();
    server.on(faces, { enabled: false });
    render(Next);
    await vi.waitFor(() => expect(heading()).toBe('Find people'));
    expect(server.calls(search)).toHaveLength(1);
  });

  it('leads to the library when there is a model already', async () => {
    fakeServer({ [choices]: meanings(5000, 5000), [search]: { enabled: false, models: [{}] } });
    render(Next);
    expect((await screen.findByRole('link', { name: 'Set up this search' })).getAttribute('href')).toBe('/settings/library');
  });

  it('asks about the previews first, while most of them are still to be made', async () => {
    const server = fakeServer({ [choices]: meanings(142_000, 1200), 'GET /api/v1/admin/settings/previews': { ...chosen, waiting: 0, failed: 0, others: 0 }, [search]: { enabled: false, models: [] } });
    const page = render(Next);
    expect((await screen.findByRole('link', { name: 'Look at the choices' })).getAttribute('href')).toBe('/settings/previews');
    expect(screen.getByText(/they take about 80 GB and 2 days/)).toBeTruthy();
    page.unmount();

    // As long as folders are looked through, nobody knows how many there will be.
    server.on(choices, meanings(150, 0));
    const early = render(Next);
    await vi.waitFor(() => expect(heading()).toBe('Find photos by what they show'));
    early.unmount();
    server.on(choices, meanings(142_000, 90_000));
    render(Next);
    await vi.waitFor(() => expect(heading()).toBe('Find photos by what they show'));
    expect(localStorage.getItem('steps-behind')).toBe('previews');
  });

  it('has nothing to say to others', async () => {
    const server = fakeServer();
    session.signedIn(signedIn({ user: { system_role: 'user' } }));
    render(Next);
    await Promise.resolve();
    expect(server.requests).toHaveLength(0);
    expect(heading()).toBeUndefined();
  });
});
