import { expect, it, onTestFinished } from 'vitest';
import { setAppearance } from './appearance';

it('colours the bar of the browser like the page', () => {
  const schemes = ['light', 'dark'].map((scheme) => `(prefers-color-scheme: ${scheme})`);
  const bars = schemes.map((media) => Object.assign(document.createElement('meta'), { name: 'theme-color', media }));
  document.head.append(...bars);
  onTestFinished(() => {
    setAppearance('system');
    bars.forEach((bar) => bar.remove());
  });
  const media = () => bars.map((bar) => bar.media);

  setAppearance('light');
  expect(media()).toEqual(['all', 'not all']);
  setAppearance('dark');
  expect(media()).toEqual(['not all', 'all']);
  setAppearance('system');
  expect(media()).toEqual(schemes);
});
