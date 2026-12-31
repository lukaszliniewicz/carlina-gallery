<!-- One photo in two qualities on the whole screen: with a line between them that moves, or side by side. -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { APIError, type AuthenticatedSession } from '../auth';
  import { fileSize } from '../photos/facts';
  import { fit, keepInside, zoom, type Box, type Point } from '../photos/zoom';
  import { t } from '../text';
  import Icon from '../ui/Icon.svelte';
  import { formats, makeSamples, ownNumber, qualities, type Format, type Quality, type Samples } from './api';

  type Side = 'left' | 'right';
  type Choice = { format: Format; quality: Quality };

  let { auth, chosen, onchoose, onclose }: {
    auth: AuthenticatedSession;
    /** What somebody has chosen so far. It is beside the original at first. */
    chosen: Choice;
    onchoose: (choice: Choice) => void;
    onclose: () => void;
  } = $props();

  const words = $derived(t.previewSettings.compare);
  const id = $props.id();
  const keyOf = ({ format, quality }: Choice) => `${format} ${quality}`;
  // svelte-ignore state_referenced_locally
  const own = ownNumber(chosen.quality) ? chosen.quality : undefined;
  const offered: Quality[] = own ? [...qualities, own] : [...qualities];
  const all = formats.flatMap((format) => offered.map((quality) => ({ format, quality })));

  let dialog = $state<HTMLDialogElement>();
  let photo = $state.raw<{ id: string; width: number; height: number }>();
  /** The pictures of the photo that are here: "original", and the others by format and quality. */
  let pictures = $state.raw<Record<string, { address: string; bytes: number }>>({});
  // svelte-ignore state_referenced_locally
  const shown = $state<Record<Side, string>>({ left: 'original', right: keyOf(chosen) });
  let beside = $state(false);
  let busy = $state(false);
  let problem = $state('');

  /** Photos that were here already, as many as the server takes. */
  let seen: string[] = [];
  let request = 0;
  /** The gallery makes the pictures of one photo at a time. */
  let last: Promise<unknown> = Promise.resolve();

  let stage = $state<HTMLElement>();
  let width = $state(0);
  let height = $state(0);
  /** Where the line is, as a part of the width. */
  let line = $state(0.5);
  /** Where somebody has put the photo. "Whole" stays whole when the window changes. */
  let put = $state.raw<Box | 'whole'>();
  const room = $derived({ width: beside ? width / 2 : width, height });
  /** In pixels of the page, with one pixel of the preview on one pixel of the screen. */
  const size = $derived.by(() => {
    const density = window.devicePixelRatio || 1;
    return { width: (photo?.width ?? 1) / density, height: (photo?.height ?? 1) / density } as Parameters<typeof fit>[0];
  });
  const box = $derived(put === 'whole' ? fit(size, room) : put ? keepInside(put, room) : sized());
  const percent = $derived(Math.round((box.width / size.width) * 100));

  /** At first the middle of the photo at its real size. */
  function sized(): Box {
    return keepInside({ width: size.width, height: size.height, left: (room.width - size.width) / 2, top: (room.height - size.height) / 2 }, room);
  }

  /** Keeps what is in the middle there. */
  const enlarge = (factor: number, at: Point = { x: room.width / 2, y: room.height / 2 }) => (put = zoom(box, factor, at, size, room));
  function move(x: number, y: number) {
    const to = keepInside({ ...box, left: box.left + x, top: box.top + y }, room);
    if (to.left !== box.left || to.top !== box.top) put = to;
  }

  /** Nothing comes of it if somebody has closed this, or wants another photo, before it had its turn. */
  function make(turn: number, format: Format, photo: { asset_id?: string; not?: string[] }) {
    const made = last.then(() => (turn === request ? makeSamples(auth.csrf_token, format, { ...photo, quality: own }) : undefined));
    last = made.catch(() => undefined);
    return made;
  }

  function take(made: Samples, format: Format, another: boolean) {
    photo = { id: made.asset_id, width: made.width, height: made.height };
    pictures = {
      ...(another ? {} : pictures),
      // Both formats have the same original, so the first one stays.
      original: (!another && pictures.original) || made.original,
      ...Object.fromEntries(made.samples.map(({ quality, ...picture }) => [keyOf({ format, quality }), picture]))
    };
    if (another) put = undefined;
  }

  /** Both formats of a photo, first the one that somebody looks at. */
  async function load(wanted: { asset_id?: string; not?: string[] }) {
    const mine = ++request;
    const first = formats.find((format) => shown.right.startsWith(format)) ?? formats[0];
    busy = true;
    problem = '';
    try {
      const made = await make(mine, first, wanted);
      if (!made || mine !== request) return;
      take(made, first, true);
      seen = [...new Set([...seen, made.asset_id])].slice(-1000);
      busy = false;
      for (const format of formats.filter((one) => one !== first)) {
        const more = await make(mine, format, { asset_id: made.asset_id });
        if (!more || mine !== request) return;
        // Its file has changed meanwhile, so the pictures from before show something else.
        if (more.version !== made.version) return void load({ asset_id: made.asset_id });
        take(more, format, false);
      }
    } catch (error) {
      if (mine !== request) return;
      const code = error instanceof APIError ? error.code : '';
      // After the last photo it starts again with the first one.
      if (code === 'no_photos' && wanted.not?.length) {
        seen = [];
        return void load({});
      }
      problem = code === 'no_photos' ? words.noPhotos : code === 'busy' ? words.busy : words.problem;
    } finally {
      if (mine === request) busy = false;
    }
  }

  onMount(() => {
    dialog?.showModal();
    void load({});
    return () => void (request += 1);
  });

  /** The same picture on both sides would show nothing, so the two change places. */
  function choose(side: Side, key: string) {
    const other = side === 'left' ? 'right' : 'left';
    if (shown[other] === key) shown[other] = shown[side];
    shown[side] = key;
  }

  /** Where a picture lies, and which part of it is to be seen. */
  function place(key: string): string {
    const side = key === shown.left ? 'left' : key === shown.right ? 'right' : undefined;
    const middle = beside ? width / 2 : width * line;
    const from = side === 'right' ? middle : 0;
    const to = side === 'right' ? width : side ? middle : 0;
    const left = box.left + (beside && side === 'right' ? middle : 0);
    const cut = [-box.top, left + box.width - to, box.top + box.height - height, from - left].map((edge) => `${Math.max(0, edge)}px`).join(' ');
    return `left: ${left}px; top: ${box.top}px; width: ${box.width}px; height: ${box.height}px; clip-path: inset(${cut}); visibility: ${side ? 'visible' : 'hidden'}`;
  }

  const nameOf = (key: string) => {
    const choice = all.find((one) => keyOf(one) === key);
    return choice ? words.name(t.previewSettings.qualities[choice.quality]?.name ?? t.previewSettings.own.named(ownNumber(choice.quality) ?? 0), t.previewSettings.formats[choice.format].name) : words.original;
  };

  function use(side: Side) {
    const choice = all.find((one) => keyOf(one) === shown[side]);
    if (choice) onchoose(choice);
    dialog?.close();
  }

  // eslint-disable-next-line svelte/prefer-svelte-reactivity -- Where the fingers are does not concern the page.
  const fingers = new Map<number, Point>();
  let moving = $state(false);

  function pointOf(event: MouseEvent): Point {
    const { left, top } = stage!.getBoundingClientRect();
    return { x: event.clientX - left, y: event.clientY - top };
  }
  /** Side by side, both halves show the same place. */
  const inRoom = ({ x, y }: Point): Point => ({ x: beside && x > room.width ? x - room.width : x, y });

  function down(event: PointerEvent) {
    if (event.button !== 0) return;
    moving = Boolean((event.target as Element).closest('.line'));
    stage!.setPointerCapture(event.pointerId);
    fingers.set(event.pointerId, pointOf(event));
  }

  function drag(event: PointerEvent) {
    const before = fingers.get(event.pointerId);
    if (!before) return;
    const now = pointOf(event);
    fingers.set(event.pointerId, now);
    if (moving) return moveLine(now.x / width);
    const other = [...fingers].find(([finger]) => finger !== event.pointerId)?.[1];
    if (!other) return move(now.x - before.x, now.y - before.y);
    const distance = (point: Point) => Math.max(1, Math.hypot(point.x - other.x, point.y - other.y));
    enlarge(distance(now) / distance(before), inRoom({ x: (now.x + other.x) / 2, y: (now.y + other.y) / 2 }));
    move((now.x - before.x) / 2, (now.y - before.y) / 2);
  }

  function up(event: PointerEvent) {
    fingers.delete(event.pointerId);
    if (!fingers.size) moving = false;
  }

  const moveLine = (to: number) => (line = Math.min(1, Math.max(0, to)));

  function wheel(event: WheelEvent) {
    event.preventDefault();
    const speed = event.ctrlKey ? 0.01 : 0.002;
    enlarge(Math.exp(Math.min(0.7, Math.max(-0.7, -event.deltaY * (event.deltaMode === 1 ? 16 : 1) * speed))), inRoom(pointOf(event)));
  }
  // Svelte would listen without the right to keep the page still.
  $effect(() => {
    stage?.addEventListener('wheel', wheel, { passive: false });
    return () => stage?.removeEventListener('wheel', wheel);
  });

  const arrows: Record<string, [number, number]> = { ArrowLeft: [1, 0], ArrowRight: [-1, 0], ArrowUp: [0, 1], ArrowDown: [0, -1] };

  function key(event: KeyboardEvent) {
    const arrow = arrows[event.key];
    if (event.ctrlKey || event.metaKey || event.altKey) return;
    if (arrow && event.target !== stage) moveLine(line - arrow[0] * 0.02);
    else if (arrow) move(arrow[0] * 60, arrow[1] * 60);
    else if (event.key === '+') enlarge(1.25);
    else if (event.key === '-') enlarge(0.8);
    else return;
    event.preventDefault();
  }
</script>

<dialog class="whole-screen" bind:this={dialog} aria-labelledby={id} aria-busy={busy} {onclose}>
  <header>
    <h2 {id}>{words.title}</h2>
    <div class="ways" role="group" aria-label={words.arrangement}>
      <button type="button" aria-pressed={!beside} onclick={() => { beside = false; put = undefined; }}>{words.line}</button>
      <button type="button" aria-pressed={beside} onclick={() => { beside = true; put = undefined; }}>{words.beside}</button>
    </div>
    <div class="ways" role="group" aria-label={words.size}>
      <button type="button" aria-pressed={Math.abs(box.width - fit(size, room).width) < 1} onclick={() => (put = 'whole')}>{words.whole}</button>
      {#each [1, 2] as share (share)}
        <button type="button" aria-pressed={percent === share * 100} onclick={() => enlarge((share * size.width) / box.width)}>{share * 100}%</button>
      {/each}
    </div>
    <button class="another" type="button" disabled={busy} onclick={() => load({ not: seen })}>{busy ? words.making : photo ? words.another : t.common.tryAgain}</button>
    <button class="close" type="button" aria-label={t.common.close} title={t.common.close} onclick={() => dialog?.close()}><Icon name="close" /></button>
  </header>

  <!-- A picture that is larger than the window has to be reachable with the keyboard. -->
  <!-- svelte-ignore a11y_no_noninteractive_tabindex, a11y_no_noninteractive_element_interactions -->
  <div
    class={['stage', { busy }]} bind:this={stage} bind:clientWidth={width} bind:clientHeight={height} role="group" aria-label={words.part} tabindex="0" autofocus
    onpointerdown={down} onpointermove={drag} onpointerup={up} onpointercancel={up} onkeydown={key}
  >
    {#if photo}
      {#each Object.entries(pictures) as [name, { address }] (address)}
        <img src={address} alt={nameOf(name)} aria-hidden={name !== shown.left && name !== shown.right} draggable="false" style={place(name)} class:pixels={percent > 100} />
      {/each}
      {#if beside}
        <span class="edge"></span>
      {:else}
        <div class="line" style:left="{line * 100}%">
          <span role="slider" tabindex="0" aria-label={words.divider} aria-orientation="horizontal" aria-valuemin="0" aria-valuemax="100" aria-valuenow={Math.round(line * 100)}>
            <Icon name="left" /><Icon name="right" />
          </span>
        </div>
      {/if}
    {:else if busy}
      <p role="status">{words.making}</p>
    {/if}
    {#if problem}<p class="problem" role="alert">{problem}</p>{/if}
  </div>

  <footer>
    {#each ['left', 'right'] as const as side (side)}
      <div class={side}>
        <select aria-label={words[side]} value={shown[side]} onchange={(event) => choose(side, event.currentTarget.value)}>
          <option value="original">{words.original}</option>
          {#each formats as format (format)}
            <optgroup label={t.previewSettings.formats[format].name}>
              {#each offered as quality (quality)}
                {@const key = keyOf({ format, quality })}
                {@const picture = pictures[key]}
                <option value={key} disabled={!picture && shown[side] !== key}>{picture ? words.option(nameOf(key), fileSize(picture.bytes)) : nameOf(key)}</option>
              {/each}
            </optgroup>
          {/each}
        </select>
        {#if shown[side] !== 'original'}<button class="use" type="button" onclick={() => use(side)}>{words.use}</button>{/if}
      </div>
    {/each}
  </footer>
</dialog>

<style>
  /* A single photo is always on black. */
  dialog {
    color-scheme: dark;
    width: 100%;
    max-width: none;
    height: 100dvh;
    max-height: none;
    margin: 0;
    padding: 0;
    border: 0;
    color: var(--ink);
    background: #000;
  }

  dialog[open] {
    display: grid;
    grid-template-rows: auto minmax(0, 1fr) auto;
  }

  /* The page behind it stays where it is, and has no scrollbar beside the photo. */
  :global(:root:has(.whole-screen[open])) {
    overflow: hidden;
  }

  header {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    padding: 8px 12px 8px 20px;
    gap: 8px 16px;
  }

  h2 {
    margin-right: auto;
    font-size: 20px;
  }

  button,
  select {
    min-height: 44px;
    padding: 0 14px;
    border: 0;
    border-radius: 8px;
    background-color: var(--panel);
  }

  button:hover {
    background-color: var(--press);
  }

  button:disabled {
    opacity: 0.6;
  }

  .ways {
    display: flex;
    border-radius: 8px;
    background: var(--panel);
  }

  .ways [aria-pressed='true'] {
    color: var(--thistle);
    background-color: var(--thistle-soft);
    font-weight: 600;
  }

  .close {
    display: grid;
    width: 44px;
    padding: 0;
    place-items: center;
  }

  .stage {
    position: relative;
    overflow: hidden;
    cursor: grab;
    touch-action: none;
    user-select: none;
  }

  .stage:active {
    cursor: grabbing;
  }

  .stage:focus-visible {
    outline-offset: -3px;
  }

  img {
    position: absolute;
    max-width: none;
  }

  .busy img {
    opacity: 0.4;
  }

  /* Beyond their real size, somebody wants to see the pixels themselves. */
  .pixels {
    image-rendering: pixelated;
  }

  .stage p {
    position: absolute;
    inset: 0;
    display: grid;
    place-items: center;
  }

  .stage .problem {
    inset: auto auto 16px 50%;
    padding: 12px 16px;
    border-radius: 8px;
    color: var(--bad);
    background: var(--bad-soft);
    translate: -50%;
  }

  .line,
  .edge {
    position: absolute;
    top: 0;
    bottom: 0;
    left: 50%;
    width: 2px;
    margin-left: -1px;
    background: #fff;
    box-shadow: 0 0 0 1px #0006;
  }

  .line {
    cursor: ew-resize;
  }

  /* Wide enough to be caught anywhere. */
  .line::after {
    position: absolute;
    inset: 0 -12px;
    content: '';
  }

  .line span {
    position: absolute;
    top: 50%;
    left: 50%;
    z-index: 1;
    display: flex;
    width: 52px;
    height: 44px;
    align-items: center;
    justify-content: center;
    border-radius: 22px;
    color: #111;
    background: #fff;
    translate: -50% -50%;
  }

  .line span :global(svg) {
    width: 18px;
  }

  footer {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    padding: 10px 12px calc(10px + env(safe-area-inset-bottom));
    gap: 12px;
  }

  footer div {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }

  .right {
    justify-content: end;
  }

  footer select {
    max-width: 100%;
    padding-right: 34px;
    appearance: none;
    background-image: linear-gradient(45deg, #0000 50%, var(--ink) 50%), linear-gradient(-45deg, #0000 50%, var(--ink) 50%);
    background-position: right 19px top 50%, right 13px top 50%;
    background-repeat: no-repeat;
    background-size: 6px 6px;
  }

  @media (max-width: 700px) {
    header {
      padding-left: 12px;
    }

    h2 {
      width: calc(100% - 60px);
    }

    .close {
      order: -1;
    }

    h2 {
      order: -2;
    }

    footer select,
    footer button {
      width: 100%;
    }
  }
</style>
