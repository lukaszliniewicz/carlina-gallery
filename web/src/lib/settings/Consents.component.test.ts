import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { library, uuid } from '../../test/fixtures';
import Approvals from './Approvals.svelte';
import Consents from './Consents.svelte';

const consents = `/api/v1/libraries/${library.library_id}/consents`;
const folder = (n: number) => ({ source_id: uuid(n), allowed: false, outdated: false, yours: true });
const asked = (...approvals: unknown[]) => ({ providers: [{ provider: 'far', name: 'Example', approvals }] });
const sources = [11, 12].map((n) => ({ source_binding_id: uuid(n), kind: 'nextcloud_dav', connector_display_name: 'Ada', root_path: `/${n}` }));

describe('what somebody lets providers have of their own folders', () => {
  it('forgets that it could not ask once it has an answer', async () => {
    const server = fakeServer({ 'GET /api/v1/sources': { sources }, [`GET ${consents}`]: status(503) });
    const { rerender } = render(Consents, { membership: library, own: true, version: 0 });
    expect(await screen.findByRole('alert')).toBeTruthy();
    server.on(`GET ${consents}`, asked(folder(11)));
    await rerender({ version: 1 });
    expect(await screen.findByRole('group', { name: 'Which photos may Example have?' })).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('saves the rest when a ticked folder is gone', async () => {
    fakeServer({ 'GET /api/v1/sources': { sources } });
    const onsave = vi.fn(async () => true);
    const { rerender } = render(Approvals, { title: 'Example', help: '', approvals: [folder(11), folder(12)], busy: false, onsave });
    const user = userEvent.setup();
    await user.click(await screen.findByRole('checkbox', { name: /folder 11/ }));
    await user.click(screen.getByRole('checkbox', { name: /folder 12/ }));
    await rerender({ approvals: [folder(12)] });
    expect(screen.getByRole<HTMLInputElement>('checkbox').checked).toBe(true);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect(onsave).toHaveBeenCalledExactlyOnceWith({ uploaded: false, source_ids: [uuid(12)] });
  });
});
