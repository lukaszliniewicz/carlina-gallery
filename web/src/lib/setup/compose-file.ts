/** In YAML, a quote inside such quotes is written twice, and Compose would look for a variable after a single dollar sign. */
const quoted = (text: string) => `'${text.replaceAll("'", "''").replaceAll('$', '$$$$')}'`;

/** The last part of a path, as the name of a folder in the gallery. Linux and Windows write paths in different ways. */
export function nameOf(path: string, taken: string[]): string {
  const name = path.split(/[/\\]/).findLast((part) => part && !/^[a-z]:$/i.test(part) && !/^\.+$/.test(part))?.replace(/^\.+/, '') ?? 'Photos';
  let free = name;
  // The gallery shows an accent as one character with its letter, and a folder can have it as two.
  for (let n = 2; taken.includes(free.normalize('NFC')); n += 1) free = `${name} ${n}`;
  return free;
}

/** What gives the gallery a folder of the server. Unlike the short form, this one fails if there is no such folder. */
export function composeFile(path: string, taken: string[] = []): string {
  return `services:
  gallery:
    volumes:
      - type: bind
        source: ${quoted(path)}
        target: ${quoted(`/photos/${nameOf(path, taken)}`)}
        read_only: true
`;
}
