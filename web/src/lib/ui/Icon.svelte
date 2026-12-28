<script lang="ts" module>
  const paths = {
    album: 'M7 4h13v13H7zM4 8v12h12',
    back: 'M19 12H5m0 0 6-6m-6 6 6 6',
    folder: 'M3.5 6h6l2 2.5h9V19h-17z',
    heart: 'M12 20S4 15.2 4 9.5A4.4 4.4 0 0 1 12 7a4.4 4.4 0 0 1 8 2.5C20 15.2 12 20 12 20Z',
    photos: 'M4 5h16v14H4zM4 16l4.5-5 4 4.2 2.5-2.7L20 17M15.5 9h.01',
    place: 'M12 21s6.5-6.2 6.5-11.2a6.5 6.5 0 0 0-13 0C5.5 14.8 12 21 12 21Zm0-9a2.3 2.3 0 1 0 0-4.6 2.3 2.3 0 0 0 0 4.6Z',
    right: 'M9 5l7 7-7 7',
    trash: 'M5 7h14M10 7V4.5h4V7M7 7l.8 12.5h8.4L17 7M10.5 10.5v5.5M13.5 10.5v5.5'
  };

  export type IconName = keyof typeof paths;
</script>

<script lang="ts">
  let { name }: { name: IconName } = $props();
</script>

<svg viewBox="0 0 24 24" aria-hidden="true"><path d={paths[name]} /></svg>

<style>
  svg {
    display: block;
    width: 22px;
    height: 22px;
    flex: none;
    fill: none;
    stroke: currentColor;
    stroke-width: 1.8;
    stroke-linecap: round;
    stroke-linejoin: round;
  }
</style>
