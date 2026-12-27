<script lang="ts">
  const paths = {
    plus: 'M12 5v14M5 12h14',
    minus: 'M5 12h14',
    previous: 'm15 6-6 6 6 6',
    next: 'm9 6 6 6-6 6',
    fullscreen: 'M8 3H3v5m13-5h5v5M3 16v5h5m13-5v5h-5',
    info: 'M12 17v-5m0-5v1M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0',
    download: 'M12 3v12m-5-5 5 5 5-5M4 16v5h16v-5',
    more: 'M12 4v.1M12 12v.1M12 20v.1',
    close: 'm6 6 12 12M6 18 18 6',
    upload: 'M12 16V3m-5 5 5-5 5 5M4 16v5h16v-5',
    select: 'M9 3H3v6m12-6h6v6M3 15v6h6m12-6v6h-6m-8-9 3 3 6-6',
    filter: 'M4 6h16M7 12h10m-7 6h4',
    grid: 'M3 3h7v7H3zm11 0h7v7h-7zM3 14h7v7H3zm11 0h7v7h-7z',
    folder: 'M3 6h7l2 3h9v11H3z',
    album: 'M5 3h14v18H5zM8 7h8m-8 4h8m-8 4h5',
    map: 'm3 5 6-2 6 2 6-2v16l-6 2-6-2-6 2zm6-2v16m6-14v16',
    heart: 'M20.8 4.6a5.5 5.5 0 0 0-7.8 0L12 5.7l-1.1-1.1a5.5 5.5 0 0 0-7.8 7.8L12 21l8.8-8.6a5.5 5.5 0 0 0 0-7.8',
    trash: 'M3 6h18M9 6V3h6v3M5 6l1 15h12l1-15M10 10v7m4-7v7'
  };
  let { name }: { name: keyof typeof paths } = $props();
</script>

<svg aria-hidden="true" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width={name === 'more' ? 3.5 : 1.7} stroke-linecap="round" stroke-linejoin="round"><path d={paths[name]} /></svg>

<style>
  svg { display: block; width: 19px; height: 19px; flex: none; }
</style>
