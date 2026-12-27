import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import AdminView from './AdminView.svelte';
import { fakeServer } from '../test/fake-server';
import { library, session, user as person } from '../test/fixtures';

const bea = person(11, 'Bea');
const cyril = person(12, 'Cyril');
const directory = {
  libraries: [
    {
      library_id: library.library_id,
      library_key: library.library_key,
      name: library.library_name,
      members: [{ user_id: bea.id, username: 'bea', display_name: 'Bea', user_state: 'active', role: 'viewer', location_precision: 'exact', revision: 1 }]
    }
  ]
};
const members = `/api/v1/admin/libraries/${library.library_id}/members`;

function show() {
  const server = fakeServer({
    'GET /api/v1/admin/users': { users: [session().user, bea, cyril] },
    'GET /api/v1/admin/libraries': directory,
    [`PUT ${members}/${cyril.id}`]: library,
    [`DELETE ${members}/${bea.id}`]: {}
  });
  render(AdminView, { auth: session() });
  return { server, user: userEvent.setup() };
}

describe('people and access', () => {
  it('adds exactly the chosen person as a contributor', async () => {
    const { server, user } = show();
    const add = await screen.findByRole<HTMLButtonElement>('button', { name: 'Add as contributor' });
    expect(add.disabled).toBe(true);

    await user.selectOptions(screen.getByRole('combobox', { name: 'Add an active person' }), 'Cyril (@cyril)');
    await user.click(add);

    await waitFor(() => expect(server.requests.filter((r) => r.method === 'PUT')).toHaveLength(1));
    const [sent] = server.requests.filter((r) => r.method === 'PUT');
    expect(sent.path).toBe(`${members}/${cyril.id}`);
    expect(sent.body).toEqual({ role: 'contributor', location_precision: 'exact' });
  });

  it('asks before removing someone from a library', async () => {
    const answer = vi.fn(() => false);
    vi.stubGlobal('confirm', answer);
    const { server, user } = show();
    const remove = await screen.findByRole('button', { name: 'Remove' });

    await user.click(remove);
    expect(answer).toHaveBeenCalledOnce();
    expect(server.requests.filter((r) => r.method === 'DELETE')).toEqual([]);

    answer.mockReturnValue(true);
    await user.click(remove);
    await waitFor(() => expect(server.calls(`DELETE ${members}/${bea.id}`)).toHaveLength(1));
  });
});
