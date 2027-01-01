import { ask } from '../request';
import { APIError } from '../auth';
import { settingsProblem } from '../settings-api';
import { t } from '../text';

/** `own` is the model that the gallery runs itself. */
export type Kind = 'own' | 'vertex' | 'llama_cpp' | 'openai_multimodal' | 'openai_compatible' | 'second_look';

/** `problem` is empty, or a key of the texts about problems. */
export type Provider = {
  key: string;
  kind: Kind;
  name: string;
  endpoint: string;
  has_credential: boolean;
  timeout_seconds: number;
  can_describe: boolean;
  /** For search by meaning */
  models: { space_id: string; name: string; state: 'ready' | 'checking' | 'unavailable'; problem: string }[];
  /** The model of a provider that only describes photos */
  describes?: { model: string; at_once: number; answer_tokens: number; extra?: Extra; problem: string };
  /** The model of a provider that only looks more closely at the results of a search */
  judges?: { model: string; at_once: number; problem: string };
  /** From a test with generated pictures. `all_seconds` is for all photos, if the model is one for search. */
  speed?: { per_second: number; loading_seconds: number; measured_at: string; all_seconds?: number };
};

/** Fields that go into every request to a model */
export type Extra = Record<string, unknown>;

/** Only for a model that describes photos, and the first one also for a second look. What is missing stays as it is. */
type Options = { at_once?: number; answer_tokens?: number; extra?: Extra };

/** The next model takes over from the first one when it knows all photos. The numbers are those of the next one. */
export type SearchModels = { space_id: string; next_space_id: string; ready: number; waiting: number; failed: number; libraries_to_allow: number };

const at = '/api/v1/admin/settings/ai';
const one = (key: string) => `${at}/providers/${encodeURIComponent(key)}`;

export const providers = async () => (await ask<{ providers: Provider[] }>(at)).providers;

export const connect = (provider: { kind: Kind; endpoint?: string; credential?: string; model?: { id: string }; timeout_seconds?: number } & Options) =>
  ask<Provider>(`${at}/providers`, { method: 'POST', body: provider });

export const change = (key: string, provider: { name: string; endpoint: string; timeout_seconds: number; credential?: string } & Options) =>
  ask<Provider>(one(key), { method: 'PUT', body: provider });

export const check = (key: string) => ask<Provider>(`${one(key)}/check`, { method: 'POST' });

export const testSpeed = (key: string) => ask<Provider>(`${one(key)}/speed`, { method: 'POST' });

export const remove = (key: string) => ask<void>(one(key), { method: 'DELETE' });

export const searchModels = () => ask<SearchModels>(`${at}/search`);

export const searchWith = (id: string) => ask<SearchModels>(`${at}/search`, { method: 'PUT', body: { space_id: id } });

/** Without the slash that people often copy with an address */
export const addressOf = (typed: string) => typed.trim().replace(/\/+$/, '');

/** What somebody has typed as extra fields, or nothing if it is not a JSON object. */
export function extraOf(typed: string): Extra | undefined {
  if (!typed.trim()) return {};
  try {
    const extra: unknown = JSON.parse(typed);
    if (extra && typeof extra === 'object' && !Array.isArray(extra)) return extra as Extra;
  } catch {
    // It is not JSON.
  }
}

/** The models that a provider has instead of the one that somebody has named */
export function otherModels(error: unknown): string[] {
  const models = error instanceof APIError && error.code === 'provider_model_not_found' ? error.details.models : undefined;
  return Array.isArray(models) ? models.filter((model): model is string => typeof model === 'string') : [];
}

export const problemOf = (error: unknown, otherwise: string) => settingsProblem(error, t.ai.problems, otherwise);
