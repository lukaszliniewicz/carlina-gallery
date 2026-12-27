import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import TrashView from './TrashView.svelte';
import { fakeServer } from '../test/fake-server';
import { library, photo } from '../test/fixtures';

const item = photo(1, 'old.jpg');
const asset = `/api/v1/gallery/assets/${item.asset_id}`;
const trashed = {
  asset_id: item.asset_id,
  current_revision_id: item.revision_id,
  library_id: library.library_id,
  library_name: library.library_name,
  filename: item.filename,
  trashed_at: '2026-08-04T12:00:00Z',
  lifecycle_state: 'trashed',
  retention_state: 'retention_eligible',
  generation: 2
};
const lifecycle = {
  asset_id: item.asset_id,
  current_revision_id: item.revision_id,
  library_id: library.library_id,
  generation: 2,
  lifecycle_state: 'trashed',
  editable: true,
  allowed_operations: ['restore'],
  history: []
};

async function select(owner = true) {
  let listed = [trashed];
  const server = fakeServer({
    'GET /api/v1/gallery/trash': () => ({ items: listed }),
    [`GET ${asset}/source-mutation`]: lifecycle,
    [`POST ${asset}/source-mutation/commands`]: () => {
      listed = [];
      return { ...lifecycle, generation: 3, lifecycle_state: 'active', allowed_operations: ['trash'] };
    },
    [`GET /api/v1/libraries/${library.library_id}/retention-policy`]: { enabled: true, generation: 1, managed_eligibility_after_days: 30 },
    [`GET ${asset}/retention-hold`]: { retention_state: 'retention_eligible', held: false, generation: 1 },
    [`POST ${asset}/managed-purge/confirmations`]: { confirmation_token: 'test-confirmation', expires_at: '2099-01-01T00:00:00Z' },
    [`POST ${asset}/managed-purge/commands`]: () => {
      listed = [];
      return { asset_id: item.asset_id, current_revision_id: item.revision_id, library_id: library.library_id, lifecycle_generation: 3, state: 'completed' };
    }
  });
  const user = userEvent.setup();
  render(TrashView, {
    libraryIDs: [library.library_id],
    ownerLibraries: owner ? [library] : [],
    ownerLibraryIDs: owner ? [library.library_id] : [],
    retentionPolicyEnabled: true,
    managedPurgeEnabled: true,
    csrfToken: 'test-csrf-token'
  });
  await user.click(await screen.findByRole('button', { name: /old\.jpg/ }));
  await screen.findByRole('button', { name: 'Restore' });
  await screen.findByText('Retention state:', { exact: false });
  const sent = () => server.requests.filter((r) => r.method !== 'GET').map((r) => r.path);
  return { server, user, sent };
}

describe('Trash', () => {
  it('restores a photo after confirmation', async () => {
    const { user, sent } = await select();

    await user.click(screen.getByRole('button', { name: 'Restore' }));
    expect(sent()).toEqual([]);
    await user.click(screen.getByRole('button', { name: 'Confirm restore' }));

    expect(await screen.findByText('Trash is empty.')).toBeTruthy();
    expect(sent()).toEqual([`${asset}/source-mutation/commands`]);
  });

  it('deletes permanently only after PURGE has been typed', async () => {
    const { user, sent } = await select();
    await user.click(await screen.findByRole('button', { name: 'Permanently delete' }));
    const confirm = screen.getByRole<HTMLButtonElement>('button', { name: 'Permanently delete' });
    await user.type(screen.getByRole('textbox', { name: /to confirm/ }), 'purge');
    expect(confirm.disabled).toBe(true);
    expect(sent()).toEqual([]);

    await user.clear(screen.getByRole('textbox', { name: /to confirm/ }));
    await user.type(screen.getByRole('textbox', { name: /to confirm/ }), 'PURGE');
    await user.click(confirm);

    await waitFor(() =>
      expect(sent()).toEqual([`${asset}/managed-purge/confirmations`, `${asset}/managed-purge/commands`])
    );
    expect([localStorage.length, sessionStorage.length]).toEqual([0, 0]);
  });

  it('offers permanent deletion and holds to owners only', async () => {
    await select(false);

    expect(screen.queryByRole('button', { name: 'Permanently delete' })).toBeNull();
    expect(screen.queryByRole('button', { name: /administrative hold/ })).toBeNull();
  });
});
