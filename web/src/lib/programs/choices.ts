import { scopes, type Scope } from './api';

/** Ready-made choices, from the least to the most. */
export const choices = {
  look: ['view', 'pictures'],
  describe: ['describe'],
  organise: ['view', 'pictures', 'organise', 'correct', 'taglist', 'describe', 'queue'],
  everything: [...scopes]
} satisfies Record<string, Scope[]>;

export type Choice = keyof typeof choices;

/** The settings of the gallery are for administrators, whatever a program may do. */
export const offered = (administrator: boolean) => scopes.filter((scope) => administrator || !scope.startsWith('admin'));

export const choiceOf = (given: Scope[], administrator: boolean) =>
  (Object.keys(choices) as Choice[]).find((choice) => {
    const wanted = offered(administrator).filter((scope) => (choices[choice] as Scope[]).includes(scope));
    return wanted.length === given.length && wanted.every((scope) => given.includes(scope));
  });

/** What somebody has to do in a program, with the address and the key filled in. */
export function instructions(address: string, key: string) {
  const headers = { Authorization: `Bearer ${key}` };
  return {
    claude: { text: `claude mcp add --transport http --scope user gallery ${address} --header "Authorization: Bearer ${key}"` },
    opencode: {
      file: 'opencode.json',
      // Without the last one, a program of its own calls the tools, and the model does not get to see the photos.
      text: JSON.stringify({ mcp: { servers: { gallery: { type: 'remote', url: address, headers, oauth: false, codemode: false } } } }, null, 2)
    },
    codex: {
      file: '~/.codex/config.toml',
      text: `[mcp_servers.gallery]\nurl = "${address}"\nhttp_headers = { Authorization = "Bearer ${key}" }\ntool_timeout_sec = 300`
    }
  };
}
