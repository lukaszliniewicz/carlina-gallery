import { render, screen, waitFor } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it } from 'vitest';
import { fakeServer, status } from '../../test/fake-server';
import { session as signedIn, uuid } from '../../test/fixtures';
import { monthOfPhotos } from '../../test/photos';
import { session } from '../session.svelte';
import Seen from './Seen.svelte';

const photo = { ...monthOfPhotos('2026-07', 1)[0], id: uuid(5), version: uuid(6) };
const review = {
  asset_id: photo.id, revision_id: photo.version, expected_generation: 3, request_key: 'earlier', blocked_node_ids: null, blocked_landmark_names: ['Big Ben'],
  caption_override: null, text_override: null, landmark_override: null
};
const from = (published_at: string) => ({ run_id: uuid(7), model: 'Some Model', executor: 'mcp', published_at, taxonomy_version_id: uuid(8), picture: 'medium' });
const analysis = (can_review: boolean) => ({
  asset_id: photo.id, revision_id: photo.version, library_id: uuid(100), generation: 3, can_review, tags: [], blocked_tags: [],
  components: {
    caption: { status: 'ok', source: 'model', data: { text: 'Two boats' } },
    ocr: { status: 'ok', source: 'model', data: { text: 'HEL 24', assessment: 'read', languages: ['pl'], truncated: false } },
    landmarks: { status: 'ok', source: 'model', data: { candidates: [{ name: 'Hel Lighthouse', context: 'direct' }] } }
  },
  provenance: { caption: from('2026-12-20T10:00:00Z') },
  review: { generation: 3, input: review }
});
const address = `/api/v1/gallery/assets/${photo.id}`;

beforeEach(() => session.signedIn(signedIn()));

describe('what a model has seen', () => {
  it('asks only when somebody opens it, and takes corrections', async () => {
    const server = fakeServer({ [`GET ${address}/analysis`]: analysis(true), [`PUT ${address}/analysis-review`]: { generation: 4, input: review } });
    const user = userEvent.setup();
    render(Seen, { photo, description: 'Two boats', readonly: false });
    expect(server.requests).toEqual([]);
    await user.click(screen.getByText('Description by AI'));
    expect(await screen.findByText('Some Model, 20 December 2026')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Remove Hel Lighthouse' }));
    await waitFor(() => expect(server.calls(`GET ${address}/analysis`)).toHaveLength(2));
    expect(server.calls(`PUT ${address}/analysis-review`)[0].body).toMatchObject({ expected_generation: 3, blocked_landmark_names: ['Big Ben', 'Hel Lighthouse'], text_override: null });

    await user.click(screen.getByRole('button', { name: 'Change the text in the photo' }));
    await user.clear(screen.getByLabelText('Text in the photo'));
    await user.type(screen.getByLabelText('Text in the photo'), 'HEL 42');
    server.on(`PUT ${address}/analysis-review`, status(409, { error: { code: 'conflict', message: 'No.' } }));
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toBe('This could not be saved. Try again.');
    expect(screen.getByLabelText<HTMLTextAreaElement>('Text in the photo').value).toBe('HEL 42');
    expect(server.calls(`PUT ${address}/analysis-review`)[1].body).toMatchObject({ text_override: 'HEL 42', blocked_landmark_names: ['Big Ben'] });
  });

  it('only shows it to somebody who may not change it', async () => {
    fakeServer({ [`GET ${address}/analysis`]: analysis(false) });
    render(Seen, { photo, description: 'Two boats', readonly: false });
    await userEvent.setup().click(screen.getByText('Description by AI'));
    expect(await screen.findByText('HEL 24')).toBeTruthy();
    expect(screen.queryByRole('button')).toBeNull();
  });
});
