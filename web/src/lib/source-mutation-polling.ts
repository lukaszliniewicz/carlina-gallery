import {
  getSourceMutationStatus,
  type SourceMutationStatus
} from './source-mutation';
import type { Fetcher } from './auth';

export const defaultSourceMutationPollDelays = [200, 400, 700, 1_000, 1_500, 2_000, 2_000] as const;
export const defaultSourceMutationPollDeadlineMS = 8_000;

export type SourceMutationPollResult =
  | { kind: 'terminal'; status: SourceMutationStatus }
  | { kind: 'timeout' }
  | { kind: 'aborted' };

export type SourceMutationPollOptions = {
  fetcher?: Fetcher;
  delays?: readonly number[];
  deadlineMS?: number;
  fetchStatus?: (assetID: string, signal: AbortSignal, timeoutMS: number) => Promise<SourceMutationStatus>;
  wait?: (delayMS: number, signal: AbortSignal) => Promise<void>;
  onStatus?: (status: SourceMutationStatus) => void;
};

/**
 * Polls only the bounded lifecycle projection. The caller owns selection
 * generation fencing; this helper owns the deadline and abortable backoff.
 */
export async function pollSourceMutationStatuses(
  assetID: string,
  signal: AbortSignal,
  options: SourceMutationPollOptions = {}
): Promise<SourceMutationPollResult> {
  const deadline = Date.now() + (options.deadlineMS ?? defaultSourceMutationPollDeadlineMS);
  const delays = options.delays ?? defaultSourceMutationPollDelays;
  const fetchStatus = options.fetchStatus ?? ((id, requestSignal, timeoutMS) =>
    getSourceMutationStatus(id, options.fetcher ?? fetch, requestSignal, timeoutMS));
  const wait = options.wait ?? waitForPoll;

  for (const delay of delays) {
    const remaining = deadline - Date.now();
    if (remaining <= 0) return { kind: 'timeout' };
    await wait(Math.min(delay, remaining), signal);
    if (signal.aborted) return { kind: 'aborted' };
    const requestRemaining = deadline - Date.now();
    if (requestRemaining <= 0) return { kind: 'timeout' };
    const status = await fetchStatus(assetID, signal, Math.min(2_500, requestRemaining));
    if (signal.aborted) return { kind: 'aborted' };
    options.onStatus?.(status);
    if (status.lifecycle_state !== 'trash_pending' && status.lifecycle_state !== 'restore_pending') {
      return { kind: 'terminal', status };
    }
  }
  return { kind: 'timeout' };
}

function waitForPoll(delayMS: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal.aborted) {
      resolve();
      return;
    }
    const timer = globalThis.setTimeout(finish, delayMS);
    const abort = () => finish();
    signal.addEventListener('abort', abort, { once: true });
    function finish() {
      globalThis.clearTimeout(timer);
      signal.removeEventListener('abort', abort);
      resolve();
    }
  });
}
