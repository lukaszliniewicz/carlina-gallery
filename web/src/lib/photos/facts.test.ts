import { expect, it } from 'vitest';
import { cameraName, cameraSettings, fileSize, measures } from './facts';

it('writes facts as photographers do', () => {
  expect(cameraName({ make: 'NIKON CORPORATION', model: 'NIKON Z 6' })).toBe('NIKON Z 6');
  expect(cameraName({ make: 'FUJIFILM', model: 'X-T5' })).toBe('FUJIFILM X-T5');
  expect(cameraName({ model: 'Pixel 9' })).toBe('Pixel 9');
  expect(cameraSettings({ focal_length: 23, aperture: 5.6, exposure: 0.004, iso: 200 })).toBe('23 mm, f/5.6, 1/250 s, ISO 200');
  expect(cameraSettings({ exposure: 2.5 })).toBe('2.5 s');
  expect(cameraSettings({})).toBe('');
  expect([fileSize(512), fileSize(350_400), fileSize(8_123_456), fileSize(2_500_000_000)]).toEqual(['1 kB', '350 kB', '8.1 MB', '2.5 GB']);
  expect(measures({ width: 4032, height: 3024 }, 8_123_456)).toBe('12 MP, 4032 × 3024, 8.1 MB');
  expect(measures({ width: 640, height: 480 })).toBe('640 × 480');
});
