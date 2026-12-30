<!-- The photo and its neighbours beside it. Wheel, two fingers or two taps enlarge, one finger moves or goes on. -->
<script lang="ts">
  import type { Photo } from '../photos/api';
  import { areaUnder, fit, frameOf, keepInside, keepUnder, zoom, zoomUnder, type Box, type Point } from '../photos/zoom';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import Slide from './Slide.svelte';

  let { photo, previous, next, altOf, enlarged = $bindable(false), marking = false, onstep, onclose }: {
    photo: Photo;
    previous?: Photo;
    next?: Photo;
    altOf: (photo: Photo) => string;
    enlarged?: boolean;
    /** Somebody moves the photo under a frame in the middle, to mark a face. */
    marking?: boolean;
    onstep: (photo: Photo) => void;
    onclose: () => void;
  } = $props();

  const apart = 24;
  const pageTime = 220;

  let stage = $state<HTMLElement>();
  let width = $state(0);
  let height = $state(0);
  const room = $derived({ width, height });

  // Both belong to one photo, so another one starts without them.
  let magnified = $state.raw<{ id: string; box: Box }>();
  let swipe = $state.raw<{ id: string; x: number; y: number; ends?: boolean }>();
  const own = $derived(magnified?.id === photo.id ? magnified.box : undefined);
  const box = $derived.by(() => {
    if (!marking) return own && keepInside(own, room);
    return own ? keepUnder(own, room) : zoomUnder(fit(photo, room), 1, { x: width / 2, y: height / 2 }, room);
  });
  const moved = $derived(swipe?.id === photo.id ? swipe : { x: 0, y: 0, ends: false });

  $effect(() => {
    enlarged = Boolean(own) && !marking;
  });
  // What was reduced for the frame may be smaller than the whole photo.
  $effect(() => (marking ? () => (magnified = undefined) : undefined));

  const slides = $derived([
    ...(previous && !box ? [{ photo: previous, side: -1 }] : []),
    { photo, side: 0 },
    ...(next && !box ? [{ photo: next, side: 1 }] : [])
  ]);

  function enlargeTo(now: Box) {
    magnified = marking || now.width > fit(photo, room).width * 1.01 ? { id: photo.id, box: now } : undefined;
  }

  const present = () => box ?? fit(photo, room);

  /** Enlarges or reduces, around the middle if there is no other point. */
  export function enlarge(factor: number, at: Point = { x: width / 2, y: height / 2 }) {
    enlargeTo(marking ? zoomUnder(present(), factor, at, room) : zoom(present(), factor, at, photo, room));
  }

  /** Between the whole photo and its real pixels. */
  export function toggle(at?: Point) {
    const whole = fit(photo, room).width;
    if (box) magnified = undefined;
    else enlarge(Math.max(2, photo.width / window.devicePixelRatio / whole), at);
  }

  export function move(x: number, y: number) {
    const now = present();
    enlargeTo((marking ? keepUnder : keepInside)({ ...now, left: now.left + x, top: now.top + y }, room));
  }

  /** What is in the frame. */
  export const framed = () => areaUnder(present(), room);

  /** Brings a face into the frame. In the whole photo, most of them are small. */
  function bring(point: Point) {
    if (!own) enlarge(2, point);
    move(width / 2 - point.x, height / 2 - point.y);
  }

  function pointOf(event: MouseEvent): Point {
    const { left, top } = stage!.getBoundingClientRect();
    return { x: event.clientX - left, y: event.clientY - top };
  }

  function wheel(event: WheelEvent) {
    event.preventDefault();
    const unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? height : 1;
    // Two fingers on a touchpad arrive as a wheel with Ctrl, in much smaller steps.
    const speed = event.ctrlKey ? 0.01 : 0.002;
    enlarge(Math.exp(Math.min(0.7, Math.max(-0.7, -event.deltaY * unit * speed))), pointOf(event));
  }

  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Where the fingers are does not concern the page.
  const fingers = new Map<number, Point>();
  let from: { point: Point; time: number; way?: 'x' | 'y'; several?: boolean } | undefined;
  let lastTap: { point: Point; time: number } | undefined;
  const distance = (a: Point, b: Point) => Math.hypot(a.x - b.x, a.y - b.y);

  function down(event: PointerEvent) {
    if (event.button !== 0 || (event.target as Element).closest('button')) return;
    stage!.setPointerCapture(event.pointerId);
    const point = pointOf(event);
    fingers.set(event.pointerId, point);
    if (fingers.size === 1) from = { point, time: event.timeStamp };
    else {
      from!.several = true;
      swipe = undefined;
    }
  }

  function drag(event: PointerEvent) {
    const before = fingers.get(event.pointerId);
    if (!before || !from || moved.ends) return;
    const now = pointOf(event);
    fingers.set(event.pointerId, now);
    const other = [...fingers].find(([id]) => id !== event.pointerId)?.[1];
    if (other) {
      const middle = { x: (before.x + other.x) / 2, y: (before.y + other.y) / 2 };
      enlarge(distance(now, other) / Math.max(1, distance(before, other)), middle);
      if (box) move((now.x - before.x) / 2, (now.y - before.y) / 2);
      return;
    }
    if (box) return move(now.x - before.x, now.y - before.y);
    if (event.pointerType === 'mouse' || from.several) return;
    const [x, y] = [now.x - from.point.x, now.y - from.point.y];
    if (!from.way && Math.max(Math.abs(x), Math.abs(y)) > 8) from.way = Math.abs(x) > Math.abs(y) ? 'x' : 'y';
    // Where nothing follows, the photo gives way only a little.
    if (from.way === 'x') swipe = { id: photo.id, x: (x < 0 ? next : previous) ? x : x / 4, y: 0 };
    if (from.way === 'y') swipe = { id: photo.id, x: 0, y: Math.max(0, y) };
  }

  function up(event: PointerEvent) {
    if (!fingers.delete(event.pointerId) || fingers.size || !from) return;
    const point = pointOf(event);
    const time = Math.max(1, event.timeStamp - from.time);
    const cancelled = event.type === 'pointercancel'; // The browser does something else with the finger.
    if (!cancelled && !from.several && !from.way && distance(point, from.point) < 8) tap(point, event.timeStamp);
    if (from.way === 'y' && !cancelled && moved.y > Math.min(140, height / 5)) onclose();
    else if (from.way) {
      const goal = moved.x < 0 ? next : previous;
      const far = Math.abs(moved.x) > width / 4 || Math.abs(moved.x) / time > 0.4;
      finish(!cancelled && from.way === 'x' && far ? goal : undefined);
    }
    from = undefined;
  }

  function tap(point: Point, time: number) {
    if (marking) return bring(point);
    const twice = lastTap && time - lastTap.time < 350 && distance(point, lastTap.point) < 30;
    lastTap = twice ? undefined : { point, time };
    if (twice) toggle(point);
  }

  let end: ReturnType<typeof setTimeout> | undefined;
  $effect(() => () => clearTimeout(end));

  /** Lets go: on to a neighbour, or back to where the photo was. */
  function finish(goal?: Photo) {
    const { id } = photo;
    const still = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    swipe = { id, x: goal ? Math.sign(moved.x) * (width + apart) : 0, y: 0, ends: true };
    clearTimeout(end);
    end = setTimeout(() => {
      if (swipe?.id === id) swipe = undefined; // Somebody may come back to it.
      if (goal && photo.id === id) onstep(goal);
    }, still ? 0 : pageTime);
  }
</script>

<!-- svelte-ignore a11y_no_static_element_interactions (The keys and the buttons of the viewer do the same.) -->
<div
  class={['stage', { enlarged, marking }]} bind:this={stage} bind:clientWidth={width} bind:clientHeight={height}
  onwheel={wheel} onpointerdown={down} onpointermove={drag} onpointerup={up} onpointercancel={up}
>
  <div class={['row', { ends: moved.ends }]} style:translate="{moved.x}px {moved.y}px" style:--time="{pageTime}ms">
    {#each slides as { photo: slide, side } (slide.id)}
      <div class="slide" style:translate="{side * (width + apart)}px" aria-hidden={side ? true : undefined}>
        <Slide photo={slide} alt={altOf(slide)} box={side ? undefined : box} {room} near={side !== 0} />
      </div>
    {/each}
  </div>
  {#if marking}
    {@const frame = frameOf(room)}
    <div class="frame" style:left="{frame.left}px" style:top="{frame.top}px" style:width="{frame.width}px" style:height="{frame.height}px"></div>
  {/if}
  {#if previous && !marking}<button class="previous" type="button" aria-label={t.photo.previous} onclick={() => onstep(previous)}><Icon name="left" /></button>{/if}
  {#if next && !marking}<button class="next" type="button" aria-label={t.photo.next} onclick={() => onstep(next)}><Icon name="right" /></button>{/if}
</div>

<style>
  .stage {
    position: relative;
    overflow: hidden;
    touch-action: none;
    user-select: none;
  }

  .enlarged {
    cursor: grab;
  }

  .enlarged:active {
    cursor: grabbing;
  }

  .marking {
    cursor: pointer;
  }

  .frame {
    position: absolute;
    border: 2px solid #fff;
    border-radius: 8px;
    box-shadow: 0 0 0 200vmax #0009;
    pointer-events: none;
  }

  .row,
  .slide {
    position: absolute;
    inset: 0;
  }

  .ends {
    transition: translate var(--time) ease-out;
  }

  button {
    position: absolute;
    top: 50%;
    display: grid;
    width: 52px;
    height: 80px;
    border-radius: 8px;
    background: #0d0d0e99;
    opacity: 0;
    place-items: center;
    translate: 0 -50%;
  }

  .stage:hover button,
  button:focus-visible {
    opacity: 1;
  }

  .previous {
    left: 10px;
  }

  .next {
    right: 10px;
  }

  @media (hover: none) {
    button:not(:focus-visible) {
      display: none;
    }
  }
</style>
