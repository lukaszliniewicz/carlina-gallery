import type {
  AdvancedDerivativePolicySelection,
  DerivativeOutputFormat,
  DerivativePolicySelection
} from './auth';

const formatLabels: Record<DerivativeOutputFormat, string> = {
  jxl: 'JPEG XL',
  avif: 'AVIF',
  jpeg: 'JPEG'
};

function fallbackSummary(policy: AdvancedDerivativePolicySelection): string {
  if (policy.fallback_formats.length === 0) return 'none';
  return `${policy.fallback_formats.map((format) => formatLabels[format]).join(', ')} on demand`;
}

const v3LadderSummary = 'Ladder: micro 96 cover · dense 320 cover · tile 768 cover · catalogue 768 full-frame · lightbox 1,440 full-frame · screen 2,560 full-frame';

export function summarizeDerivativePolicy(policy: DerivativePolicySelection): string {
  if (policy.mode === 'recommended') {
    return [
      'Preferred browsing format: AVIF; initial previews: JPEG',
      'JPEG compatibility: catalogue JPEG',
      v3LadderSummary,
      'Background scope: configured in library preparation settings',
      'Fallback: alternate formats on demand',
      'Quality: balanced'
    ].join(' · ');
  }
  return [
    `Preferred format: ${formatLabels[policy.preferred_format]}`,
    `JPEG compatibility: ${policy.jpeg_compatibility === 'catalogue' ? 'catalogue' : 'on demand'}`,
    v3LadderSummary,
    'Background scope: configured in library preparation settings',
    `Fallback: ${fallbackSummary(policy)}`,
    `Quality: ${policy.quality === 'maximum' ? 'maximum' : 'balanced'}`
  ].join(' · ');
}

// Describes only Follow image policy mode. A custom background profile may
// deliberately select a different permitted output set.
export function summarizePolicyPreparationTargets(policy: DerivativePolicySelection, includeLarger = true): string {
  const small = policy.mode === 'recommended' ? 'JPEG' : formatLabels[policy.preferred_format];
  const larger = policy.mode === 'recommended' ? 'AVIF' : small;
  const compatibility = policy.mode === 'advanced' && policy.preferred_format !== 'jpeg' &&
    policy.jpeg_compatibility === 'catalogue'
    ? ' Additional small JPEGs are prepared for the compatibility option you selected.'
    : '';
  const largerWork = includeLarger
    ? `${larger} larger previews up to 1,440 pixels for the selected recent photos.`
    : 'Larger previews stay on demand.';
  return `${small} small previews at 96, 320 and up to 768 pixels; ${largerWork}${compatibility} Other fallback formats stay on demand.`;
}

export function summarizePolicyRefinementTargets(policy: DerivativePolicySelection, includeLarger = true): string {
  const preferred = policy.mode === 'recommended' ? 'AVIF' : formatLabels[policy.preferred_format];
  const initial = policy.mode === 'recommended'
    ? 'Three JPEG previews first, at 96, 320 and up to 768 pixels. Once they are ready, AVIF versions follow at lower priority; the JPEGs remain available.'
    : `${preferred} previews at 96, 320 and up to 768 pixels from the start. These already satisfy the chosen format and are not encoded a second time.`;
  const compatibility = policy.mode === 'advanced' && policy.preferred_format !== 'jpeg' &&
    policy.jpeg_compatibility === 'catalogue'
    ? ' Your JPEG compatibility choice also adds small JPEG previews as background work.'
    : '';
  const larger = includeLarger
    ? ` ${preferred} larger previews up to 1,440 pixels follow for the selected newest photos.`
    : ' Larger previews stay on demand.';
  return `${initial}${compatibility}${larger} Other fallback formats stay on demand.`;
}
