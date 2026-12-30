import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn } from '../../test/fixtures';
import { session } from '../session.svelte';
import Webhook from './Webhook.svelte';

const at = '/api/v1/admin/settings/change-hook';
const address = 'https://backup.example.org/changes';

async function show(hook: unknown, answer?: unknown) {
  const server = fakeServer({ [`GET ${at}`]: hook, [`PUT ${at}`]: answer });
  session.signedIn(signedIn());
  render(Webhook);
  const field = await screen.findByRole<HTMLInputElement>('textbox', { name: 'Address' });
  await expect.poll(() => field.matches(':disabled')).toBe(false);
  return { server, user: userEvent.setup(), field, secret: screen.getByRole<HTMLInputElement>('textbox', { name: 'Secret' }) };
}
const save = () => screen.getByRole('button', { name: 'Save' });

it('saves an address with a secret that nobody has to think of', async () => {
  const { server, user, field, secret } = await show({ address: '' }, { address, worked_at: '2026-12-28T12:00:00Z' });
  await user.type(field, address);
  await user.click(screen.getByRole('button', { name: 'Make up a secret' }));
  const made = secret.value;
  expect(made).toMatch(/^[0-9a-f]{48}$/);
  await user.click(save());
  expect((await screen.findByRole('status')).textContent).toContain('It works.');
  expect(server.calls(`PUT ${at}`)[0].body).toEqual({ address, secret: made });
  expect(secret.value).toBe(made);
});

it('asks for the secret again only for another address', async () => {
  const { user, field, secret } = await show({ address });
  expect(secret.required).toBe(false);
  await user.type(field, '/new');
  expect(secret.required).toBe(true);
});

it('never sends a saved secret to another address by accident', async () => {
  const other = 'https://media.example.org/changes';
  const { server, user, field, secret } = await show({ address: '' }, { address, worked_at: '2026-12-28T12:00:00Z' });
  await user.type(field, address);
  await user.type(secret, 'the secret of the first');
  await user.click(save());
  await screen.findByRole('status');
  await user.clear(field);
  await user.type(field, other);
  expect(secret.value).toBe('');
  expect(secret.matches(':invalid')).toBe(true);
  await user.clear(field);
  await user.type(field, address);
  expect(secret.value).toBe('the secret of the first');
  await user.clear(field);
  await user.type(field, other);
  // The program can have moved, and then it is the same secret on purpose.
  await user.click(secret);
  await user.paste('the secret of the first');
  server.on(`PUT ${at}`, { address: other });
  await user.click(save());
  await expect.poll(() => server.calls(`PUT ${at}`).length).toBe(2);
  expect(server.calls(`PUT ${at}`)[1].body).toEqual({ address: other, secret: 'the secret of the first' });
});

it('leaves it to the server how long a secret may be', async () => {
  const { server, user, secret } = await show({ address }, status(400, { error: { code: 'invalid_secret', message: '' } }));
  for (const wanted of ['🗝'.repeat(8), '🗝'.repeat(256)]) {
    await user.clear(secret);
    await user.click(secret);
    await user.paste(wanted);
    expect(secret.validity.valid).toBe(true);
    await user.click(save());
    expect((await screen.findByRole('alert')).textContent).toContain('16 to 256 characters');
    expect(server.calls(`PUT ${at}`).at(-1)!.body).toEqual({ address, secret: wanted });
  }
});

it('says what is wrong with an address that it has saved', async () => {
  const { user } = await show({ address }, { address, problem: 'certificate' });
  await user.click(save());
  expect((await screen.findByRole('status')).textContent).toMatch(/no valid certificate\. The address is saved/);
});

it('stops, and says why something is not saved', async () => {
  const { server, user } = await show({ address }, status(400, { error: { code: 'invalid_address', message: '' } }));
  await user.click(save());
  expect((await screen.findByRole('alert')).textContent).toContain('Enter it in full');
  server.on(`PUT ${at}`, { address: '' });
  await user.click(screen.getByRole('button', { name: 'Stop sending' }));
  expect((await screen.findByRole('status')).textContent).toContain('sends nothing any more');
  expect(server.calls(`PUT ${at}`).at(-1)?.body).toEqual({ address: '' });
});
