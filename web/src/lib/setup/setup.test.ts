import { describe, expect, it } from 'vitest';
import { composeFile, nameOf } from './compose-file';
import { addressesOf, isItself, nearby } from './nextcloud-address';

describe('what somebody types as the address of a Nextcloud', () => {
  it('can come from the browser, with a page of Nextcloud at the end and without https://', () => {
    expect(addressesOf(' https://cloud.example.com/index.php/apps/files/files?dir=/Photos ')).toEqual(['https://cloud.example.com']);
    expect(addressesOf('https://example.com/nextcloud/apps/dashboard/')).toEqual(['https://example.com/nextcloud']);
    expect(addressesOf('http://nas.local:8080/login')).toEqual(['http://nas.local:8080']);
    expect(addressesOf('nas.local:8080/')).toEqual(['https://nas.local:8080', 'http://nas.local:8080']);
    expect(addressesOf('apps.example.com')).toEqual(['https://apps.example.com', 'http://apps.example.com']);
  });

  it('can be the container of the gallery by mistake', () => {
    for (const address of ['localhost:8080', 'http://localhost', 'https://127.0.0.1/nextcloud', 'http://[::1]:8080', 'cloud.localhost']) expect(isItself(address), address).toBe(true);
    for (const address of ['https://localhost.example.com', '192.168.1.20', 'nas.local']) expect(isItself(address), address).toBe(false);
  });

  it('is looked for only on the computer with the gallery', () => {
    expect(nearby('localhost')).toEqual([]);
    expect(new Set(nearby('photos.example.com').map((address) => new URL(address).hostname))).toEqual(new Set(['photos.example.com']));
  });
});

describe('the file for Compose', () => {
  it('gives the gallery a folder that it can only read', () => {
    expect(composeFile('/home/me/Pictures')).toBe(`services:
  gallery:
    volumes:
      - type: bind
        source: '/home/me/Pictures'
        target: '/photos/Pictures'
        read_only: true
`);
  });

  it('takes a path as it is, whatever is in it', () => {
    expect(composeFile("/srv/Anna's $photos")).toContain("source: '/srv/Anna''s $$photos'\n        target: '/photos/Anna''s $$photos'");
    expect(composeFile('C:\\Users\\me\\Pictures')).toContain("source: 'C:\\Users\\me\\Pictures'\n        target: '/photos/Pictures'");
  });

  it('gives each folder a name of its own that the gallery shows', () => {
    expect(nameOf('/mnt/archive/', ['Pictures'])).toBe('archive');
    expect(nameOf('/mnt/Pictures', ['Pictures', 'Pictures 2'])).toBe('Pictures 3');
    expect(nameOf('/mnt/Cafe\u0301', ['Caf\u00e9'])).toBe('Cafe\u0301 2'); // The same name, written in two ways
    expect(nameOf('/home/me/.photos', [])).toBe('photos');
    expect([nameOf('/', []), nameOf('D:\\', []), nameOf('/mnt/..', [])]).toEqual(['Photos', 'Photos', 'mnt']);
  });
});
