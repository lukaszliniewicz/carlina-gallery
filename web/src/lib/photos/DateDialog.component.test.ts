import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { expect, it } from 'vitest';
import { fakeServer } from '../../test/fake-server';
import { monthOfPhotos } from '../../test/photos';
import DateDialog from './DateDialog.svelte';
import { PhotoList } from './list.svelte';

it('says that a day without a time only moves by whole days', async () => {
  HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  fakeServer({});
  const user = userEvent.setup();
  const photos = monthOfPhotos('2024-07', 2).map((photo) => ({ ...photo, taken: '2024-07-28T00:00:00', day_only: true }));
  render(DateDialog, { props: { list: new PhotoList({}), target: { which: () => ({ photos: [] }), meant: () => () => true }, count: 2, photos, onclose: () => {} } });
  await user.selectOptions(screen.getByRole('combobox'), 'earlier');
  expect(screen.getByText(/becomes/).textContent).toBe('28 July 2024 becomes 28 July 2024.');
  const [days, hours] = screen.getAllByRole('spinbutton');
  await user.clear(hours);
  await user.clear(days);
  await user.type(days, '2');
  expect(screen.getByText(/becomes/).textContent).toBe('28 July 2024 becomes 26 July 2024.');
});
