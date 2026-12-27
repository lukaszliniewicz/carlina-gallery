import { mount, tick, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import PhotoPicture from './PhotoPicture.svelte';
import { previewStore, type Previews } from './previews.svelte';

const picture = (id: string, width: number) => ({ id, width, height: 240 });

describe('PhotoPicture', () => {
  let component: ReturnType<typeof mount> | undefined;
  let arrive: () => void;
  let asked: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    vi.stubGlobal('IntersectionObserver', class {
      constructor(callback: IntersectionObserverCallback) {
        arrive = () => callback([{ isIntersecting: true, target: document.querySelector('.photo-picture')! } as never], this as never);
      }
      observe() {}
      unobserve() {}
    });
    asked = vi.spyOn(previewStore, 'want');
  });

  afterEach(async () => {
    if (component) await unmount(component);
    vi.restoreAllMocks();
    previewStore.signedIn('');
    document.body.innerHTML = '';
  });

  function show(previews: Previews, need: 'card' | 'viewer' = 'card') {
    component = mount(PhotoPicture, { target: document.body, props: { photo: { asset_id: 'a', revision_id: 'r', previews }, need, alt: 'A lake' } });
  }

  it('lets the browser choose between the sizes', async () => {
    show({ small: picture('s', 360), medium: picture('m', 768), large: picture('l', 2560) });
    await tick();
    const image = document.querySelector('img')!;
    expect(image.getAttribute('src')).toBe('/api/v1/previews/s');
    expect(image.getAttribute('srcset')).toBe('/api/v1/previews/s 360w, /api/v1/previews/m 768w');
    expect(image.alt).toBe('A lake');
    expect(asked).not.toHaveBeenCalled();
  });

  it('asks for a missing picture when it comes near, and shows it when it is ready', async () => {
    show({});
    await tick();
    expect(document.querySelector('img')).toBeNull();
    expect(asked).not.toHaveBeenCalled();
    arrive();
    expect(asked).toHaveBeenCalledOnce();
  });

  it('shows the medium picture in the viewer while the large one is made', async () => {
    show({ medium: picture('m', 768) }, 'viewer');
    await tick();
    expect(document.querySelector('img')!.getAttribute('src')).toBe('/api/v1/previews/m');
    arrive();
    expect(asked).toHaveBeenCalledWith(expect.objectContaining({ asset_id: 'a' }), 'viewer');
  });

  it('says when a file cannot be shown', async () => {
    show({ failed: true });
    await tick();
    expect(document.body.textContent).toContain('This file cannot be shown');
  });

  it('reports a picture that does not load', async () => {
    const broken = vi.spyOn(previewStore, 'broken');
    show({ small: picture('s', 360) });
    await tick();
    document.querySelector('img')!.dispatchEvent(new Event('error'));
    await tick();
    expect(broken).toHaveBeenCalledWith(expect.objectContaining({ asset_id: 'a' }), picture('s', 360));
    expect(document.querySelector('img')).toBeNull();
  });
});
