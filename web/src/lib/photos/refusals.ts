import { t } from '../text';
import type { Refusal } from './changes';

/** Why some photos have stayed as they were. If there are several reasons, the most frequent one says it. */
export function refusalWords(reasons: Refusal[], photos: number): string {
  const count = (reason: Refusal) => reasons.filter((other) => other === reason).length;
  const reason = reasons.toSorted((a, b) => count(b) - count(a))[0] ?? 'not_allowed';
  return t.done.refused[reason](t.photos.count(photos));
}
