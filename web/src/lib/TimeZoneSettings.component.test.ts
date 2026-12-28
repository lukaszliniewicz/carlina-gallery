import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import TimeZoneSettings from './TimeZoneSettings.svelte';
import { fakeServer, status } from '../test/fake-server';
import { library } from '../test/fixtures';

const address = `/api/v1/libraries/${library.library_id}/time-zone`;

describe('time zone of a library', () => {
  it('can be changed, and says so', async () => {
    fakeServer({
      [`GET ${address}`]: { time_zone: 'UTC', choices: ['Europe/Warsaw', 'UTC'] },
      [`PUT ${address}`]: status(204)
    });
    const user = userEvent.setup();
    render(TimeZoneSettings, { membership: library, csrfToken: 'token' });
    const save = await screen.findByRole<HTMLButtonElement>('button', { name: 'Save' });
    expect(save.disabled).toBe(true);

    await user.selectOptions(screen.getByRole('combobox', { name: 'Time zone' }), 'Europe/Warsaw');
    await user.click(save);

    expect(await screen.findByText('The time zone was changed.')).toBeTruthy();
    expect(save.disabled).toBe(true);
  });

  it('keeps the choice when it could not be saved', async () => {
    fakeServer({
      [`GET ${address}`]: { time_zone: 'UTC', choices: ['Europe/Warsaw', 'UTC'] },
      [`PUT ${address}`]: status(500)
    });
    const user = userEvent.setup();
    render(TimeZoneSettings, { membership: library, csrfToken: 'token' });
    const choice = await screen.findByRole<HTMLSelectElement>('combobox', { name: 'Time zone' });
    await user.selectOptions(choice, 'Europe/Warsaw');
    await user.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(choice.value).toBe('Europe/Warsaw');
  });
});
