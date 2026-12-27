import { tick } from 'svelte';

type Point = { x: number; y: number };
type Options = {
  enabled: () => boolean;
  identity: () => string;
  mode: () => 'fit' | 'full';
  setMode: (mode: 'fit' | 'full') => void;
  originalWidth: () => number;
  takeGesture: () => void;
  upgrade: (center: Point, imageZoom: number) => void;
};

// Owns only the prepared photograph's viewport. Originals remain demand-only;
// the existing private tile viewer takes over once its pixels are available.
export class PreviewInteractions {
  private pointers = new Map<number, Point>();
  private pan?: { point: Point; left: number; top: number; moved: boolean };
  private pinch?: { distance: number; width: number; anchor: Point };
  private suppressClick = false;
  private generation = 0;
  private closed = false;

  constructor(private stage: HTMLElement, private options: Options) {
    stage.addEventListener('wheel', this.wheel, { passive: false });
    stage.addEventListener('pointerdown', this.down, true);
    stage.addEventListener('pointermove', this.move, true);
    stage.addEventListener('pointerup', this.up, true);
    stage.addEventListener('pointercancel', this.up, true);
    stage.addEventListener('click', this.click, true);
  }

  view() {
    const image = this.stage.querySelector<HTMLImageElement>('.ordinary-preview-content img');
    if (!image?.naturalWidth) return;
    const box = image.getBoundingClientRect();
    const viewport = this.stage.getBoundingClientRect();
    const scale = Math.min(box.width / image.naturalWidth, box.height / image.naturalHeight);
    const width = image.naturalWidth * scale;
    const height = image.naturalHeight * scale;
    const left = box.left + (box.width - width) / 2;
    const top = box.top + (box.height - height) / 2;
    const pointAt = (point: Point) => ({
      x: Math.max(0, Math.min(1, (point.x - left) / width)),
      y: Math.max(0, Math.min(1, (point.y - top) / height))
    });
    const center = { x: viewport.left + viewport.width / 2, y: viewport.top + viewport.height / 2 };
    return { image, viewport, width, height, pointAt, center, normalizedCenter: pointAt(center) };
  }

  async zoom(factor: number, pointer?: Point, normalizedAnchor?: Point) {
    const view = this.view();
    if (!view || !this.options.enabled() || !Number.isFinite(factor) || factor <= 0) return;
    const identity = this.options.identity();
    const generation = ++this.generation;
    const anchor = pointer ?? view.center;
    const point = normalizedAnchor ?? view.pointAt(anchor);
    const fit = Math.min(this.stage.clientWidth, this.stage.clientHeight * view.image.naturalWidth / view.image.naturalHeight);
    const width = Math.max(fit, Math.min(view.width * factor, Math.max(fit, this.options.originalWidth() * 4)));
    if (width <= fit + .5) {
      this.fitImage();
      this.options.setMode('fit');
      return;
    }
    this.options.setMode('full');
    view.image.style.width = `${width}px`;
    view.image.style.height = `${width * view.image.naturalHeight / view.image.naturalWidth}px`;
    await tick();
    if (this.closed || generation !== this.generation || identity !== this.options.identity()) return;
    this.stage.scrollTo({
      left: view.image.offsetLeft + point.x * view.image.clientWidth - (anchor.x - view.viewport.left),
      top: view.image.offsetTop + point.y * view.image.clientHeight - (anchor.y - view.viewport.top),
      behavior: 'instant'
    });
    const current = this.view();
    if (current && width > view.image.naturalWidth * 1.05 && this.options.originalWidth() > view.image.naturalWidth) {
      this.options.upgrade(current.normalizedCenter, width / this.options.originalWidth());
    }
  }

  zoomToPreview(pointer?: Point) {
    const view = this.view();
    if (view) {
      const native = view.image.naturalWidth / view.width;
      void this.zoom(native > 1.01 ? native : 1.5, pointer);
    }
  }

  reset() {
    this.generation += 1;
    this.pointers.clear();
    this.pan = undefined;
    this.pinch = undefined;
    this.stage.classList.remove('panning');
    this.fitImage();
  }

  private fitImage() {
    const image = this.stage.querySelector<HTMLImageElement>('.ordinary-preview-content img');
    image?.style.removeProperty('width');
    image?.style.removeProperty('height');
    this.stage.scrollTo({ left: 0, top: 0, behavior: 'instant' });
  }

  destroy() {
    this.closed = true;
    this.reset();
    this.stage.removeEventListener('wheel', this.wheel);
    this.stage.removeEventListener('pointerdown', this.down, true);
    this.stage.removeEventListener('pointermove', this.move, true);
    this.stage.removeEventListener('pointerup', this.up, true);
    this.stage.removeEventListener('pointercancel', this.up, true);
    this.stage.removeEventListener('click', this.click, true);
  }

  private wheel = (event: WheelEvent) => {
    if (!this.options.enabled()) return;
    event.preventDefault();
    const unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? this.stage.clientHeight : 1;
    void this.zoom(Math.exp(Math.max(-.7, Math.min(.7, -event.deltaY * unit * .002))), { x: event.clientX, y: event.clientY });
  };

  private down = (event: PointerEvent) => {
    if (!this.options.enabled() || event.button !== 0 || !(event.target instanceof Element) ||
      !event.target.closest('.ordinary-preview-content')) return;
    this.suppressClick = false;
    this.pointers.set(event.pointerId, { x: event.clientX, y: event.clientY });
    if (this.pointers.size === 2) {
      const [a, b] = [...this.pointers.values()];
      const view = this.view();
      this.pinch = { distance: Math.max(1, Math.hypot(a.x - b.x, a.y - b.y)), width: view?.width ?? 1,
        anchor: view?.pointAt({ x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 }) ?? { x: .5, y: .5 } };
      this.pan = undefined;
      this.options.takeGesture();
      this.stage.setPointerCapture(event.pointerId);
      event.preventDefault();
      event.stopImmediatePropagation();
    } else if (this.options.mode() === 'full') {
      this.pan = { point: { x: event.clientX, y: event.clientY }, left: this.stage.scrollLeft, top: this.stage.scrollTop, moved: false };
      if (event.pointerType !== 'mouse') this.stage.setPointerCapture(event.pointerId);
      this.options.takeGesture();
      event.stopImmediatePropagation();
    }
  };

  private move = (event: PointerEvent) => {
    if (!this.options.enabled() || !this.pointers.has(event.pointerId)) return;
    this.pointers.set(event.pointerId, { x: event.clientX, y: event.clientY });
    if (this.pinch && this.pointers.size === 2) {
      const [a, b] = [...this.pointers.values()];
      const width = this.pinch.width * Math.hypot(a.x - b.x, a.y - b.y) / this.pinch.distance;
      const current = this.view();
      if (current) void this.zoom(width / current.width, { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 }, this.pinch.anchor);
      this.suppressClick = true;
    } else if (this.pan) {
      const dx = event.clientX - this.pan.point.x, dy = event.clientY - this.pan.point.y;
      if (!this.pan.moved && Math.hypot(dx, dy) < 6) return;
      if (!this.pan.moved) this.stage.setPointerCapture(event.pointerId);
      this.pan.moved = true;
      this.stage.classList.add('panning');
      this.stage.scrollLeft = this.pan.left - dx;
      this.stage.scrollTop = this.pan.top - dy;
      this.suppressClick = true;
    } else return;
    event.preventDefault();
    event.stopImmediatePropagation();
  };

  private up = (event: PointerEvent) => {
    if (!this.pointers.has(event.pointerId)) return;
    this.pointers.delete(event.pointerId);
    const owned = this.pan !== undefined || this.pinch !== undefined;
    if (this.pointers.size < 2) this.pinch = undefined;
    this.pan = undefined;
    this.stage.classList.remove('panning');
    if (owned) {
      if (this.stage.hasPointerCapture(event.pointerId)) this.stage.releasePointerCapture(event.pointerId);
      event.stopImmediatePropagation();
    }
  };

  private click = (event: MouseEvent) => {
    if (!this.suppressClick || event.detail === 0) return;
    this.suppressClick = false;
    event.preventDefault();
    event.stopImmediatePropagation();
  };
}
