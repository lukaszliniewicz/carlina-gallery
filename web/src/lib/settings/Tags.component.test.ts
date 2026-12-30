import { render, screen, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { fakeServer, status, type RecordedRequest } from '../../test/fake-server';
import { library, session, uuid } from '../../test/fixtures';
import Tags from './Tags.svelte';
import type { Tag } from './taxonomy';

const address = `/api/v1/libraries/${library.library_id}/taxonomy`;
const [things, kites, kite, box] = [1, 2, 3, 4].map(uuid);
const tag = (id: string, label: string, more: Partial<Tag> = {}): Tag => ({ id, label, cardinality: 'multiple', ...more });
const separate = [
  tag(things, 'Things'), tag(kites, 'Kites', { parent_id: things, description: 'Also dragons made of paper' }),
  tag(kite, 'Kite', { parent_id: things }), tag(box, 'Box kite', { parent_id: kite })
];
const joined = [...separate.slice(0, 2), tag(kite, 'Kite', { parent_id: kites, deprecated: true, merged: true }), tag(box, 'Box kite', { parent_id: kites })];
const answer = (nodes: Tag[], generation = 7) => ({ generation, nodes, history: [] });

function show(nodes: Tag[], after: unknown) {
  const server = fakeServer({ [`GET ${address}`]: answer(nodes), [`POST ${address}/commands`]: after });
  render(Tags, { auth: session(), membership: { ...library, role: 'manager' } });
  return { user: userEvent.setup(), sent: () => server.calls(`POST ${address}/commands`).map(({ body }) => body) };
}

describe('the tags of a library', () => {
  it('joins two tags, and says before what happens to the photos', async () => {
    const { user, sent } = show(separate, answer(joined, 8));
    await user.click(await screen.findByRole('button', { name: 'Kite' }));
    await user.click(screen.getByText('Join with another tag'));
    const stays = screen.getByRole('combobox', { name: 'Which one stays?' });
    // Neither the group nor the tag below it.
    expect(within(stays).getAllByRole('option').map(({ textContent }) => textContent)).toEqual(['Choose a tag', 'Things / Kites']);
    await user.selectOptions(stays, 'Things / Kites');
    expect(screen.getByText(/Photos with “Kite” then show “Kites” instead.*The tags below “Kite” move below “Kites”/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Join' }));
    expect((await screen.findByRole('status')).textContent).toBe('Kite is now a part of Kites.');
    expect(sent()).toEqual([{ operation: 'merge', node_id: kite, into_node_id: kites, expected_generation: 7 }]);
    expect(screen.queryByRole('button', { name: 'Kite' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Kites with Kite' })).toBeTruthy();
  });

  it('separates them again', async () => {
    const { user, sent } = show(joined, answer(separate, 8));
    await user.click(await screen.findByRole('button', { name: 'Kites with Kite' }));
    await user.click(screen.getByRole('button', { name: 'Separate Kite again' }));
    expect((await screen.findByRole('status')).textContent).toBe('Kite is a tag of its own again.');
    expect(sent()).toEqual([{ operation: 'reactivate', node_id: kite, expected_generation: 7 }]);
  });

  it('shows a hidden tag that could not move with the others', async () => {
    const hidden = uuid(5);
    const { user, sent } = show([...joined, tag(hidden, 'Box kite', { parent_id: kite, deprecated: true })], answer(joined, 8));
    await user.click(await screen.findByRole('button', { name: /^Box kite .+/ }));
    expect(screen.getByRole<HTMLSelectElement>('combobox', { name: 'Belongs to' }).value).toBe(kites);
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true);
    const name = screen.getByRole('textbox', { name: 'Name' });
    await user.clear(name);
    await user.type(name, 'Old box kite');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByRole('status');
    expect(sent()).toEqual([
      { operation: 'rename', node_id: hidden, label: 'Old box kite', expected_generation: 7 },
      { operation: 'move', node_id: hidden, parent_node_id: kites, expected_generation: 8 }
    ]);
  });

  it('still moves a tag that has got its new name but could not move at once', async () => {
    const hidden = uuid(5);
    const named = (label: string) => [...joined, tag(hidden, label, { parent_id: kite, deprecated: true })];
    const { user } = show(named('Box kite'), answer(joined));
    await user.click(await screen.findByRole('button', { name: /^Box kite .+/ }));
    const name = screen.getByRole('textbox', { name: 'Name' });
    await user.clear(name);
    await user.type(name, 'Old box kite');
    let works = false;
    const server = fakeServer({
      [`GET ${address}`]: answer(named('Old box kite'), 8),
      [`POST ${address}/commands`]: ({ body }: RecordedRequest) => {
        if ((body as { operation: string }).operation === 'rename') return answer(named('Old box kite'), 8);
        return works ? answer(joined, 9) : status(503);
      }
    });
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByRole('alert');
    works = true;
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByRole('status');
    const move = { operation: 'move', node_id: hidden, parent_node_id: kites, expected_generation: 8 };
    expect(server.calls(`POST ${address}/commands`).map(({ body }) => body))
      .toEqual([{ operation: 'rename', node_id: hidden, label: 'Old box kite', expected_generation: 7 }, move, move]);
  });

  it('says what to do when both have a tag of the same name below them', async () => {
    const { user } = show(separate, status(400, { error: { code: 'invalid_taxonomy_input', message: '' } }));
    await user.click(await screen.findByRole('button', { name: 'Kites' }));
    await user.click(screen.getByText('Join with another tag'));
    await user.selectOptions(screen.getByRole('combobox', { name: 'Which one stays?' }), 'Things / Kite');
    await user.click(screen.getByRole('button', { name: 'Join' }));
    expect((await screen.findByRole('alert')).textContent).toContain('join those two first');
  });

  it('leaves alone what somebody else has changed meanwhile', async () => {
    const { user } = show(separate, answer(separate));
    await user.click(await screen.findByRole('button', { name: 'Kite' }));
    const field = (name: string) => screen.getByRole<HTMLInputElement>('textbox', { name });
    await user.type(field('What it means'), 'On a string');
    const server = fakeServer({
      [`GET ${address}`]: answer(separate.map((one) => (one.id === kite ? { ...one, label: 'Flying kite' } : one)), 8),
      [`POST ${address}/commands`]: status(409, { error: { code: 'taxonomy_conflict', message: '' } })
    });
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByRole('button', { name: 'Flying kite' });
    expect(field('Name').value).toBe('Flying kite');
    expect(field('What it means').value).toBe('On a string');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    const wanted = { operation: 'describe', node_id: kite, description: 'On a string' };
    expect(server.calls(`POST ${address}/commands`).map(({ body }) => body))
      .toEqual([{ ...wanted, expected_generation: 7 }, { ...wanted, expected_generation: 8 }]);
  });

  it('keeps the form open that somebody opens while another one is being saved', async () => {
    const { promise, resolve } = Promise.withResolvers<unknown>();
    const { user } = show(separate, () => promise);
    await user.click(await screen.findByRole('button', { name: 'Kites' }));
    await user.clear(screen.getByRole('textbox', { name: 'What it means' }));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await user.click(screen.getByRole('button', { name: 'Kite' }));
    resolve(answer(separate, 8));
    await screen.findByRole('status');
    expect(screen.getByRole('button', { name: 'Kite' }).getAttribute('aria-expanded')).toBe('true');
  });

  it('keeps what a tag means', async () => {
    const { user, sent } = show(separate, answer(separate, 8));
    await user.click(await screen.findByRole('button', { name: 'Kites' }));
    const meaning = screen.getByRole<HTMLInputElement>('textbox', { name: 'What it means' });
    expect(meaning.value).toBe('Also dragons made of paper');
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true);
    await user.clear(meaning);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByRole('status');
    expect(sent()).toEqual([{ operation: 'describe', node_id: kites, description: '', expected_generation: 7 }]);
  });
});
