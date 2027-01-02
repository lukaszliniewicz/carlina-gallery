import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import Keys from '../frame/Keys.svelte';
import type { UsedModel } from '../photos/looks';
import Help from './Help.svelte';
import Search from './Search.svelte';

const own: UsedModel = { for: 'search', name: 'SigLIP 2', where: 'here' };

async function open(models?: UsedModel[]) {
  const server = fakeServer({
    'GET /api/v1/photos/looks': { models: [] }, 'GET /api/v1/photos/labels': { labels: [] }, 'GET /api/v1/photos/suggestions': { suggestions: [] },
    'GET /api/v1/photos/models': models ? { models } : status(500)
  });
  const user = userEvent.setup();
  render(Help);
  render(Keys);
  render(Search);
  const help = async () => within(await screen.findByRole('dialog', { name: 'How search works' }));
  return { server, user, help };
}

beforeEach(() => history.pushState({}, '', '/'));

describe('the help for the search', () => {
  it('opens from the field, and says which models get the photos and where', async () => {
    const { server, user, help } = await open([own, { for: 'second_look', name: 'd1-2b', where: 'network' }, { for: 'second_look', name: 'qwen4-35b', where: 'outside', service: 'OpenRouter' }]);
    const field = screen.getByRole('combobox');
    await user.type(field, 'boats');
    expect(server.calls('GET /api/v1/photos/models')).toEqual([]);
    await user.click(screen.getByRole('button', { name: 'How search works' }));
    const shown = await help();
    expect(await shown.findByText('SigLIP 2 does this on the computer of the gallery.')).toBeTruthy();
    expect(shown.getByText('d1-2b does this on a computer in the network of the gallery.')).toBeTruthy();
    expect(shown.getByText('qwen4-35b does this outside, at OpenRouter, and gets your words and small copies of the photos.')).toBeTruthy();
    expect([shown.getByText('date:"July 2024"'), shown.getByText('-tag:Meme')]).toHaveLength(2);
    // What somebody has typed is still there.
    await user.click(shown.getByRole('button', { name: 'Close' }));
    expect((field as HTMLInputElement).value).toBe('boats');
  });

  it('opens from the window with more choices and from the list of keys', async () => {
    const { user, help } = await open([own]);
    await user.click(screen.getByRole('button', { name: 'Search with more choices' }));
    await user.click(within(await screen.findByRole('dialog', { name: 'Search' })).getByRole('button', { name: 'How search works' }));
    await user.click((await help()).getByRole('button', { name: 'Close' }));
    await user.click(within(screen.getByRole('dialog', { name: 'Search' })).getByRole('button', { name: 'Close' }));
    await user.keyboard('?');
    await user.click(within(await screen.findByRole('dialog', { name: 'Keys' })).getByRole('button', { name: 'How search works' }));
    await help();
    expect(screen.queryByRole('dialog', { name: 'Keys' })).toBeNull();
  });

  it('does not promise a search that the libraries do not have', async () => {
    const { user, help } = await open([]);
    await user.click(screen.getByRole('combobox'));
    await user.click(screen.getByRole('button', { name: 'How search works' }));
    const shown = await help();
    expect(await shown.findByText(/^Your libraries do not have this yet/)).toBeTruthy();
    expect(shown.queryByText(/^The model has not looked/)).toBeNull();
    expect(shown.queryByText(/^A second model/)).toBeNull();
  });

  it('says when it cannot find out which models there are', async () => {
    const { user, help } = await open();
    await user.click(screen.getByRole('combobox'));
    await user.click(screen.getByRole('button', { name: 'How search works' }));
    await waitFor(async () => expect((await help()).getByRole('alert').textContent).toBe('The gallery cannot say at the moment which models it uses.'));
  });
});
