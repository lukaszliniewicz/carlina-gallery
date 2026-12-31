import { APIError } from '../auth';
import { settingsRequest } from '../settings-api';

export type Server = { url: string; own_network: boolean };

/** Whether an address leads to the computer that asks. For the gallery, that is its own container. */
export const isItself = (address: string) =>
  /^(?:[a-z]+:\/\/)?(?:localhost|[^/:]+\.localhost|127(?:\.\d+){3}|\[::1\])(?:[:/]|$)/i.test(address.trim());

/** What somebody has typed or copied from the browser, as the addresses that it can mean. */
export function addressesOf(typed: string): string[] {
  const address = typed.trim().replace(/\/(?:index\.php|apps|login)(?:[/?#].*)?$/i, '').replace(/\/+$/, '');
  return /^[a-z]+:\/\//i.test(address) ? [address] : [`https://${address}`, `http://${address}`];
}

/** Where a Nextcloud on the computer with the gallery usually is. Another name could belong to somebody else. */
export const nearby = (host: string): string[] =>
  isItself(host) ? [] : [`https://${host}`, `https://${host}/nextcloud`, `https://${host}:8443`, `http://${host}`, `http://${host}/nextcloud`, `http://${host}:8080`, `http://${host}:8081`, `http://${host}:11000`];

/** The gallery only goes to a person's own network if it is told to, so it learns here whether the server is there. */
async function test(url: string, csrfToken: string): Promise<Server> {
  const ask = async (own_network: boolean) => {
    await settingsRequest('nextcloud/test', { method: 'POST', csrfToken, body: { url, own_network } });
    return { url, own_network };
  };
  try {
    return await ask(false);
  } catch (error) {
    if (error instanceof APIError && ['nextcloud_private_address', 'nextcloud_not_encrypted'].includes(error.code)) return ask(true);
    throw error;
  }
}

/** The first of these addresses at which a Nextcloud answers. If there is none, the first one says why. */
export async function findServer(addresses: string[], csrfToken: string): Promise<Server> {
  const answers = await Promise.allSettled(addresses.map((url) => test(url, csrfToken)));
  const found = answers.find((answer) => answer.status === 'fulfilled');
  if (found) return found.value;
  throw (answers[0] as PromiseRejectedResult).reason;
}
