import {
  APIError,
  requestJSON,
  type DerivativeOutputFormat,
  type DerivativePolicySelection,
  type Fetcher
} from './auth';

export type BackgroundPregenerationMode = 'off' | 'policy_refinement' | 'policy' | 'selected' | 'all';
export type BackgroundPregenerationRecipe = 'micro' | 'dense' | 'tile' | 'catalogue' | 'lightbox';

export type BackgroundPregenerationStatus = {
  generation: number;
  mode: BackgroundPregenerationMode;
  recipes: BackgroundPregenerationRecipe[];
  formats: DerivativeOutputFormat[];
  recent_days: number;
  recent_limit: number;
  lightbox_recent_limit: number;
  max_outstanding: number;
  max_schedule_per_pass: number;
};

export type BackgroundPregenerationProfile = Omit<BackgroundPregenerationStatus, 'generation'>;

export type BackgroundPregenerationInput = {
  expected_generation: number;
  profile: BackgroundPregenerationProfile;
};

export type BackgroundPregenerationRequestOptions = {
  fetcher?: Fetcher;
  signal?: AbortSignal;
};

const backgroundPregenerationRecipes: readonly BackgroundPregenerationRecipe[] = [
  'micro', 'dense', 'tile', 'catalogue', 'lightbox'
];
const outputFormats: readonly DerivativeOutputFormat[] = ['jxl', 'avif', 'jpeg'];

export async function getLibraryBackgroundPregeneration(
  libraryID: string,
  fetcher: Fetcher = fetch,
  signal?: AbortSignal
): Promise<BackgroundPregenerationStatus> {
  assertLibraryID(libraryID);
  const payload = await requestJSON<unknown>(
    fetcher,
    backgroundPregenerationPath(libraryID),
    { cache: 'no-store', signal }
  );
  if (!isBackgroundPregenerationStatus(payload)) {
    throw new APIError('The background image-preparation status is invalid.', 200, 'invalid_background_pregeneration_status');
  }
  return payload;
}

export async function updateLibraryBackgroundPregeneration(
  libraryID: string,
  input: BackgroundPregenerationInput,
  csrfToken: string,
  options: BackgroundPregenerationRequestOptions = {}
): Promise<BackgroundPregenerationStatus> {
  assertLibraryID(libraryID);
  if (!isBackgroundPregenerationInput(input)) {
    throw new APIError('The background image-preparation request is invalid.', 400, 'invalid_background_pregeneration_input');
  }
  const payload = await requestJSON<unknown>(
    options.fetcher ?? fetch,
    backgroundPregenerationPath(libraryID),
    {
      method: 'PUT',
      cache: 'no-store',
      signal: options.signal,
      headers: {
        'Content-Type': 'application/json',
        'X-CSRF-Token': csrfToken
      },
      body: JSON.stringify(input)
    }
  );
  if (!isBackgroundPregenerationStatus(payload)) {
    throw new APIError('The background image-preparation response is invalid.', 200, 'invalid_background_pregeneration_status');
  }
  return payload;
}

export function isBackgroundPregenerationStatus(value: unknown): value is BackgroundPregenerationStatus {
  if (!isRecord(value) || !hasExactKeys(value, [
    'generation', 'mode', 'recipes', 'formats',
    'recent_days', 'recent_limit', 'lightbox_recent_limit', 'max_outstanding', 'max_schedule_per_pass'
  ])) return false;
  return isPositiveSafeInteger(value.generation) &&
    isBackgroundPregenerationMode(value.mode) && isRecipes(value.recipes) &&
    isFormats(value.formats) && validModeSelection(value.mode, value.recipes, value.formats) &&
    isBoundedInteger(value.recent_days, 1, 365) &&
    isBoundedInteger(value.recent_limit, 1, 5000) &&
    isBoundedInteger(value.lightbox_recent_limit, 0, value.recent_limit) &&
    isBoundedInteger(value.max_outstanding, 1, 512) &&
    isBoundedInteger(value.max_schedule_per_pass, 1, 16);
}

export function isBackgroundPregenerationInput(value: unknown): value is BackgroundPregenerationInput {
  if (!isRecord(value) || !hasExactKeys(value, [
    'expected_generation', 'profile'
  ])) return false;
  return isPositiveSafeInteger(value.expected_generation) &&
    isBackgroundPregenerationProfile(value.profile);
}

function isBackgroundPregenerationProfile(value: unknown): value is BackgroundPregenerationProfile {
  if (!isRecord(value) || !hasExactKeys(value, [
    'mode', 'recipes', 'formats', 'recent_days', 'recent_limit',
    'lightbox_recent_limit', 'max_outstanding', 'max_schedule_per_pass'
  ])) return false;
  return isBackgroundPregenerationMode(value.mode) && isRecipes(value.recipes) &&
    isFormats(value.formats) && validModeSelection(value.mode, value.recipes, value.formats) &&
    isBoundedInteger(value.recent_days, 1, 365) &&
    isBoundedInteger(value.recent_limit, 1, 5000) &&
    isBoundedInteger(value.lightbox_recent_limit, 0, value.recent_limit) &&
    isBoundedInteger(value.max_outstanding, 1, 512) &&
    isBoundedInteger(value.max_schedule_per_pass, 1, 16);
}

export function activePolicyFormats(
  selection: { mode: 'recommended' } | { mode: 'advanced'; preferred_format: DerivativeOutputFormat; fallback_formats: DerivativeOutputFormat[] }
): DerivativeOutputFormat[] {
  if (selection.mode === 'recommended') return ['avif', 'jpeg'];
  return outputFormats.filter((format) => format === selection.preferred_format || selection.fallback_formats.includes(format));
}

export function customPreparationSelectionError(
  policy: DerivativePolicySelection,
  recipes: readonly BackgroundPregenerationRecipe[],
  formats: readonly DerivativeOutputFormat[]
): string {
  if (recipes.length === 0 || formats.length === 0) return 'Choose at least one preview size and one format.';
  const allowedFormats = (recipe: BackgroundPregenerationRecipe): DerivativeOutputFormat[] =>
    policy.mode === 'recommended' && recipe !== 'lightbox' ? ['jpeg'] : activePolicyFormats(policy);
  if (recipes.some((recipe) => !formats.some((format) => allowedFormats(recipe).includes(format)))) {
    return 'Choose a permitted format for every selected size. This policy uses JPEG for small sizes in a custom list. Use Follow and refine to add AVIF small previews automatically after the JPEGs are ready.';
  }
  if (formats.some((format) => !recipes.some((recipe) => allowedFormats(recipe).includes(format)))) {
    return 'A selected format has no matching size. Select the 1,440-pixel preview for AVIF in this custom list, or use Follow and refine for automatic AVIF small previews.';
  }
  return '';
}

export function reconcileBackgroundPregenerationFormats(
  currentFormats: readonly DerivativeOutputFormat[],
  activeFormats: readonly DerivativeOutputFormat[]
): { selected: DerivativeOutputFormat[]; unavailable: DerivativeOutputFormat[] } {
  return {
    // Preserve the server's current selection exactly until the user explicitly
    // reloads or changes mode. Filtering here would turn policy skew into an
    // accidental empty mutation on the next save.
    selected: [...currentFormats],
    unavailable: currentFormats.filter((format) => !activeFormats.includes(format))
  };
}

export function backgroundPregenerationErrorMessage(error: unknown, action: 'load' | 'save' = 'load'): string {
  if (error instanceof APIError) {
    if (error.status === 401) return 'Your session expired. Sign in again, then retry.';
    if (error.status === 403) return 'Only an active owner or manager of this library can change background image preparation.';
    if (error.status === 404) return 'This library is no longer available. Reload the account page.';
    if (error.status === 409) return 'Background image preparation changed elsewhere. Reloading the current settings is required.';
    if (error.status === 400) return 'The background image-preparation settings are no longer current. Reload before trying again.';
  }
  return action === 'load'
    ? 'Background image-preparation settings could not be loaded. Try again shortly.'
    : 'Background image-preparation settings could not be saved. Try again shortly.';
}

function backgroundPregenerationPath(libraryID: string): string {
  return `/api/v1/libraries/${encodeURIComponent(libraryID)}/background-pregeneration`;
}

function isBackgroundPregenerationMode(value: unknown): value is BackgroundPregenerationMode {
  return value === 'off' || value === 'policy_refinement' || value === 'policy' || value === 'selected' || value === 'all';
}

function isRecipes(value: unknown): value is BackgroundPregenerationRecipe[] {
  return Array.isArray(value) && value.length <= backgroundPregenerationRecipes.length &&
    new Set(value).size === value.length && value.every((recipe) => backgroundPregenerationRecipes.includes(recipe));
}

function isFormats(value: unknown): value is DerivativeOutputFormat[] {
  return Array.isArray(value) && value.length <= outputFormats.length && new Set(value).size === value.length &&
    value.every((format) => outputFormats.includes(format));
}

function validModeSelection(
  mode: BackgroundPregenerationMode,
  recipesValue: readonly BackgroundPregenerationRecipe[],
  formatsValue: readonly DerivativeOutputFormat[]
): boolean {
  return mode === 'selected'
    ? recipesValue.length > 0 && formatsValue.length > 0
    : recipesValue.length === 0 && formatsValue.length === 0;
}

function isBoundedInteger(value: unknown, minimum: number, maximum: number): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= minimum && value <= maximum;
}

function isPositiveSafeInteger(value: unknown): value is number {
  return isBoundedInteger(value, 1, Number.MAX_SAFE_INTEGER);
}

function assertLibraryID(value: string): void {
  if (!isUUID(value) || value !== value.toLowerCase()) {
    throw new APIError('The library identifier is invalid.', 400, 'invalid_library_id');
  }
}

function isUUID(value: unknown): value is string {
  return typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value);
}

function hasExactKeys(value: unknown, required: readonly string[], optional: readonly string[] = []): value is Record<string, unknown> {
  if (!isRecord(value)) return false;
  const keys = Object.keys(value);
  return required.every((key) => Object.hasOwn(value, key)) && keys.every((key) => required.includes(key) || optional.includes(key));
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}
