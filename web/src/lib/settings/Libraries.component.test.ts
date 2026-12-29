import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { library, session as signedIn, user as person, uuid } from '../../test/fixtures';
import { session } from '../session.svelte';
import Libraries from './Libraries.svelte';
import LibraryName from './LibraryName.svelte';

it('says which library is there, whatever somebody writes meanwhile', async () => {
  const { promise, resolve } = Promise.withResolvers<unknown>();
  const server = fakeServer({ 'POST /api/v1/admin/libraries': () => promise });
  render(Libraries, { people: [person(11, 'Bea')], libraries: [], onchanged: async () => {} });
  const user = userEvent.setup();
  await user.click(screen.getByRole('button', { name: 'Add a library' }));
  const name = screen.getByLabelText('Name of the library');
  await user.type(name, 'Family{Enter}');
  await user.clear(name);
  await user.type(name, 'Holidays');
  resolve(status(201, { library_id: uuid(200) }));
  expect((await screen.findByRole('status')).textContent).toContain('Family');
  expect(server.calls('POST /api/v1/admin/libraries')[0].body).toMatchObject({ name: 'Family' });
});

it('keeps the name that somebody is writing when another library gets a new one', async () => {
  session.signedIn(signedIn());
  const page = render(LibraryName, { membership: library });
  const name = screen.getByRole<HTMLInputElement>('textbox');
  await userEvent.type(name, ' of the sea');
  await page.rerender({ membership: { ...library } });
  await page.rerender({ membership: { ...library, library_name: 'Pictures' } });
  await waitFor(() => expect(name.value).toBe('My photos of the sea'));
});
