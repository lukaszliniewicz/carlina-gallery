import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { VisiblePreviewController, type VisiblePreview } from './visible-previews';
import type { requestDerivatives, DerivativeRequestResult, TimelineItem } from './gallery';

const item = { asset_id: 'asset', revision_id: 'revision', library_id: 'library', derivatives: [],
  derivative_negotiation: { policy_version: 3, catalogue_formats: ['jpeg'], browsing_formats: ['avif', 'jpeg'] }
} as unknown as TimelineItem;
const value = (id = 'asset'): VisiblePreview => ({ item: { ...item, asset_id: id }, recipe: 'catalogue', ready: false });
const result = (id = 'asset', ready = false): DerivativeRequestResult => ({
  asset_id: id, revision_id: 'revision', recipe: 'catalogue', created: false,
  items: [{ format: 'jpeg', media_type: 'image/jpeg', state: ready ? 'ready' : 'queued',
    ...(ready ? { derivative: { id: 'preview', recipe: 'catalogue', format: 'jpeg', media_type: 'image/jpeg', width: 768, height: 512, bytes: 100 } } : {}) }]
});
let observe: IntersectionObserverCallback;
let documentStub: EventTarget & { visibilityState: string };
const controllers: VisiblePreviewController[] = [];
function owner(request: typeof requestDerivatives, onready = vi.fn()) {
  const controller = new VisiblePreviewController(() => 'test-csrf', onready, request);
  controllers.push(controller);
  return controller;
}
function visible(node: HTMLElement, show = true) {
  observe([{ target: node, isIntersecting: show } as unknown as IntersectionObserverEntry], {} as IntersectionObserver);
}
const node = () => ({}) as HTMLElement;

beforeEach(() => {
  vi.useFakeTimers();
  documentStub = Object.assign(new EventTarget(), { visibilityState: 'visible' });
  vi.stubGlobal('document', documentStub);
  vi.stubGlobal('IntersectionObserver', class {
    constructor(callback: IntersectionObserverCallback) { observe = callback; }
    observe() {} unobserve() {} disconnect() {}
  });
});
afterEach(() => {
  controllers.splice(0).forEach((controller) => controller.close());
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('visible preview requests', () => {
  it('requests only visible missing cards and caps concurrent requests at two', async () => {
    const releases: (() => void)[] = [];
    const request = vi.fn((id) => new Promise<DerivativeRequestResult>((resolve) => releases.push(() => resolve(result(id, true)))));
    const ready = vi.fn();
    const controller = owner(request, ready);
    const nodes = [node(), node(), node()];
    nodes.forEach((element, index) => controller.register(element, value(String(index))));
    expect(request).not.toHaveBeenCalled();
    nodes.forEach((element) => visible(element));
    expect(request).toHaveBeenCalledTimes(2);
    releases.shift()!();
    await vi.advanceTimersByTimeAsync(0);
    expect(request).toHaveBeenCalledTimes(3);
    expect(ready).toHaveBeenCalledTimes(1);
    releases.splice(0).forEach((release) => release());
    await vi.advanceTimersByTimeAsync(0);
    expect(ready).toHaveBeenCalledTimes(3);
  });

  it('refreshes a queued preview and publishes the exact ready revision once', async () => {
    const request = vi.fn().mockResolvedValueOnce(result()).mockResolvedValue(result('asset', true));
    const ready = vi.fn();
    const controller = owner(request, ready);
    const element = node();
    controller.register(element, value());
    visible(element);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(request).toHaveBeenCalledTimes(2);
    expect(request.mock.calls[0].slice(0, 4)).toEqual(['asset', 'catalogue', ['jpeg'], 'test-csrf']);
    expect(ready).toHaveBeenCalledWith(value().item, result('asset', true).items.map((entry) => entry.derivative));
    await vi.advanceTimersByTimeAsync(120_000);
    expect(request).toHaveBeenCalledTimes(2);
  });

  it('aborts unmounted cards and ignores their late responses', async () => {
    let release!: (result: DerivativeRequestResult) => void;
    const request = vi.fn(() => new Promise<DerivativeRequestResult>((resolve) => { release = resolve; }));
    const ready = vi.fn();
    const controller = owner(request, ready);
    const element = node();
    const registration = controller.register(element, value());
    visible(element);
    registration.destroy();
    expect((request.mock.calls[0] as unknown[])[5]).toMatchObject({ signal: expect.any(AbortSignal) });
    expect(((request.mock.calls[0] as unknown[])[5] as { signal: AbortSignal }).signal.aborted).toBe(true);
    release(result('asset', true));
    await vi.advanceTimersByTimeAsync(0);
    expect(ready).not.toHaveBeenCalled();
  });

  it('does not attach a replacement revision to an old catalogue card', async () => {
    const request = vi.fn().mockResolvedValue({ ...result('asset', true), revision_id: 'replacement' });
    const ready = vi.fn();
    const controller = owner(request, ready);
    const element = node();
    controller.register(element, value());
    visible(element);
    await vi.advanceTimersByTimeAsync(120_000);
    expect(ready).not.toHaveBeenCalled();
    expect(request).toHaveBeenCalledTimes(1);
  });

  it('pauses behind Review and in hidden tabs, then resumes with a finite retry budget', async () => {
    const request = vi.fn().mockResolvedValue(result());
    const controller = owner(request);
    controller.setPaused(true);
    const element = node();
    controller.register(element, value());
    visible(element);
    await vi.advanceTimersByTimeAsync(10_000);
    expect(request).not.toHaveBeenCalled();
    documentStub.visibilityState = 'hidden';
    controller.setPaused(false);
    expect(request).not.toHaveBeenCalled();
    documentStub.visibilityState = 'visible';
    documentStub.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(180_000);
    expect(request).toHaveBeenCalledTimes(24);
  });
});
