import { describe, expect, it } from 'vitest';

import { getFolder, getFolders } from './folders';
import { status } from '../test/fake-server';
import { uuid } from '../test/fixtures';

const source = { id: uuid(1), name: 'Photos', photos: 3, library: uuid(100), kind: 'nextcloud' };
const folder = {
  id: uuid(2), name: '2024', library: uuid(100), path: [{ id: uuid(1), name: 'Photos' }],
  folders: [{ id: uuid(3), name: ' Café\t\\ ', photos: 1 }], photos: 2
};

describe('folders', () => {
  it('reads the folders of all sources', async () => {
    expect(await getFolders(async () => status(200, { folders: [source] }))).toEqual([source]);
    for (const wrong of [{}, { folders: [{ ...source, photos: -1 }] }, { folders: [{ ...source, kind: 'other' }] }]) {
      await expect(getFolders(async () => status(200, wrong))).rejects.toThrow('invalid list of folders');
    }
  });

  it('reads one folder, whatever the name of a folder in it', async () => {
    let asked = '';
    expect(await getFolder(folder.id, async (address) => { asked = String(address); return status(200, folder); })).toEqual(folder);
    expect(asked).toBe(`/api/v1/folders/${folder.id}`);
    for (const wrong of [source, { ...folder, id: uuid(9) }, { ...folder, path: [{ id: uuid(1) }] }]) {
      await expect(getFolder(folder.id, async () => status(200, wrong))).rejects.toThrow('invalid folder');
    }
  });

  it('passes on what the server says about a folder that is gone', async () => {
    const gone = { error: { code: 'not_found', message: 'this folder is gone, or you may not see it' } };
    await expect(getFolder(folder.id, async () => status(404, gone))).rejects.toMatchObject({ status: 404, code: 'not_found' });
  });
});
