import { describe, expect, it } from 'vitest';

import { summarizeDerivativePolicy, summarizePolicyPreparationTargets, summarizePolicyRefinementTargets } from './onboarding-preview';

describe('summarizeDerivativePolicy', () => {
  it('describes every Recommended choice without requiring Advanced', () => {
    expect(summarizeDerivativePolicy({ mode: 'recommended' })).toBe(
      'Preferred browsing format: AVIF; initial previews: JPEG · JPEG compatibility: catalogue JPEG · Ladder: micro 96 cover · dense 320 cover · tile 768 cover · catalogue 768 full-frame · lightbox 1,440 full-frame · screen 2,560 full-frame · Background scope: configured in library preparation settings · Fallback: alternate formats on demand · Quality: balanced'
    );
  });

  it('summarizes an advanced combination without dropping fallback or quality state', () => {
    expect(summarizeDerivativePolicy({
      mode: 'advanced',
      preferred_format: 'jxl',
      jpeg_compatibility: 'on_demand',
      fallback_formats: ['avif', 'jpeg'],
      quality: 'maximum'
    })).toBe(
      'Preferred format: JPEG XL · JPEG compatibility: on demand · Ladder: micro 96 cover · dense 320 cover · tile 768 cover · catalogue 768 full-frame · lightbox 1,440 full-frame · screen 2,560 full-frame · Background scope: configured in library preparation settings · Fallback: AVIF, JPEG on demand · Quality: maximum'
    );
  });

  it('states when advanced policy has no fallback formats', () => {
    expect(summarizeDerivativePolicy({
      mode: 'advanced',
      preferred_format: 'jpeg',
      jpeg_compatibility: 'catalogue',
      fallback_formats: [],
      quality: 'balanced'
    })).toContain('Fallback: none');
  });
});

describe('automatic refinement targets', () => {
  it('explains JPEG-first refinement without promising deletion or larger work outside its scope', () => {
    const text = summarizePolicyRefinementTargets({ mode: 'recommended' }, false);
    expect(text).toContain('Three JPEG previews first');
    expect(text).toContain('Once they are ready, AVIF versions follow at lower priority');
    expect(text).toContain('JPEGs remain available');
    expect(text).toContain('Larger previews stay on demand');
    expect(text).not.toContain('1,440');
  });

  it('keeps direct JXL free of speculative JPEG work unless compatibility is selected', () => {
    const policy = {
      mode: 'advanced' as const, preferred_format: 'jxl' as const,
      jpeg_compatibility: 'on_demand' as const, fallback_formats: ['jpeg' as const], quality: 'balanced' as const
    };
    expect(summarizePolicyRefinementTargets(policy)).toContain('JPEG XL previews');
    expect(summarizePolicyRefinementTargets(policy)).toContain('not encoded a second time');
    expect(summarizePolicyRefinementTargets(policy)).not.toContain('adds small JPEG');
    expect(summarizePolicyRefinementTargets({ ...policy, jpeg_compatibility: 'catalogue' })).toContain('adds small JPEG');
  });

  it('does not describe a JPEG final choice as a second encode', () => {
    expect(summarizePolicyRefinementTargets({
      mode: 'advanced', preferred_format: 'jpeg', jpeg_compatibility: 'catalogue', fallback_formats: [], quality: 'balanced'
    })).toContain('already satisfy the chosen format');
  });
});

describe('policy-following preparation targets', () => {
  it('keeps ordinary compatibility fallbacks out of automatic AVIF/JXL work', () => {
    const text = summarizePolicyPreparationTargets({
      mode: 'advanced', preferred_format: 'jxl', jpeg_compatibility: 'on_demand',
      fallback_formats: ['avif', 'jpeg'], quality: 'balanced'
    });
    expect(text).toContain('JPEG XL small previews');
    expect(text).toContain('JPEG XL larger previews');
    expect(text).toContain('Other fallback formats stay on demand');
    expect(text).not.toContain('Additional small JPEGs');
  });

  it('keeps larger previews on demand when their recent-photo limit is zero', () => {
    const text = summarizePolicyPreparationTargets({ mode: 'recommended' }, false);
    expect(text).toContain('JPEG small previews');
    expect(text).toContain('Larger previews stay on demand');
    expect(text).not.toContain('AVIF larger previews');
  });

  it('shows small JPEGs only for explicit catalogue compatibility', () => {
    const text = summarizePolicyPreparationTargets({
      mode: 'advanced', preferred_format: 'avif', jpeg_compatibility: 'catalogue',
      fallback_formats: ['jpeg'], quality: 'maximum'
    });
    expect(text).toContain('AVIF small previews');
    expect(text).toContain('AVIF larger previews');
    expect(text).toContain('Additional small JPEGs');
    expect(summarizePolicyPreparationTargets({ mode: 'recommended' })).toContain('JPEG small previews');
  });
});
