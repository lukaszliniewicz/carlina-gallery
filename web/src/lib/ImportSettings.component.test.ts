import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import ImportSettings from './ImportSettings.svelte';
import { fakeServer, type RecordedRequest } from '../test/fake-server';
import { session } from '../test/fixtures';

const path = '/api/v1/admin/settings/importing';
const GB = 1024 ** 3;

const computer = { processors: 6, memory_bytes: 12e9, at_once: { full: 6, background: 1 } };

async function show(limits = { largest_file_bytes: 2 * GB, temporary_space_bytes: 4 * GB, rescan_minutes: 15 }) {
  const server = fakeServer({
    [`GET ${path}`]: { ...limits, pace: 'full', computer },
    [`PUT ${path}`]: ({ body }: RecordedRequest) => ({ ...(body as object), computer })
  });
  render(ImportSettings, { auth: session() });
  const field = (name: string) => screen.getByRole<HTMLSelectElement>('combobox', { name });
  await waitFor(() => expect(field('Largest file').closest('fieldset')?.disabled).toBe(false));
  return { server, field, user: userEvent.setup() };
}

const options = (field: HTMLSelectElement) => [...field.options].map((option) => option.text);

describe('import settings', () => {
  it('saves the limits', async () => {
    const { server, field, user } = await show();
    expect(field('Largest file').selectedOptions[0].text).toBe('2 GB');
    await user.selectOptions(field('Look for new photos'), 'every hour');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('status')).textContent).toContain('Saved.');
    expect(server.calls(`PUT ${path}`).map((request) => request.body)).toEqual([
      { largest_file_bytes: 2 * GB, temporary_space_bytes: 4 * GB, rescan_minutes: 60, pace: 'full' }
    ]);
  });

  it('keeps room for the largest file', async () => {
    const { field, user } = await show();
    await user.selectOptions(field('Largest file'), '10 GB');
    expect(options(field('Space for files on their way'))).toEqual(['10 GB', '20 GB', '50 GB', '100 GB']);
    expect(field('Space for files on their way').selectedOptions[0].text).toBe('10 GB');
  });

  it('shows a value that is not on the list', async () => {
    const { field } = await show({ largest_file_bytes: 3 * GB, temporary_space_bytes: 7 * GB, rescan_minutes: 45 });
    expect(field('Largest file').selectedOptions[0].text).toBe('3 GB');
    expect(field('Space for files on their way').selectedOptions[0].text).toBe('7 GB');
    expect(field('Look for new photos').selectedOptions[0].text).toBe('every 45 minutes');
  });

  it('leads back to such a value until another one is saved', async () => {
    const { field, user } = await show({ largest_file_bytes: 3 * GB, temporary_space_bytes: 7 * GB, rescan_minutes: 45 });
    await user.selectOptions(field('Largest file'), '2 GB');
    await user.selectOptions(field('Look for new photos'), 'every hour');
    await user.selectOptions(field('Largest file'), '3 GB');
    expect(options(field('Look for new photos'))).toContain('every 45 minutes');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByRole('status');
    expect(options(field('Look for new photos'))).not.toContain('every 45 minutes');
  });

  it('leaves a part of the computer to others', async () => {
    const { server, user } = await show();
    expect(screen.getByRole<HTMLInputElement>('radio', { name: /6 photos at a time/ }).checked).toBe(true);
    await user.click(screen.getByRole('radio', { name: /^Only a part of it.*One photo at a time/ }));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByRole('status');
    expect(server.calls(`PUT ${path}`)[0].body).toMatchObject({ pace: 'background' });
    expect(screen.getByRole<HTMLInputElement>('radio', { name: /^Only a part/ }).checked).toBe(true);
  });
});
