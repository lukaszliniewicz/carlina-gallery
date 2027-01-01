<script lang="ts" module>
  const paths = {
    album: 'M7 4h13v13H7zM4 8v12h12',
    back: 'M19 12H5m0 0 6-6m-6 6 6 6',
    camera: 'M4 8h3.5L9 5.5h6L16.5 8H20v11H4zM12 16.5a3.2 3.2 0 1 0 0-6.4 3.2 3.2 0 0 0 0 6.4Z',
    words: 'M4.5 6h15M4.5 11h15M4.5 16h9',
    choices: 'M4 7h16M7.5 12h9M10.5 17h3',
    close: 'M6 6l12 12M18 6 6 18',
    cloud: 'M7.5 18.5a4.2 4.2 0 0 1-.6-8.4 5.4 5.4 0 0 1 10.4 1.1 3.7 3.7 0 0 1-.3 7.3z',
    date: 'M4.5 6h15v13.5h-15zM4.5 10h15M8.5 3.5V8M15.5 3.5V8',
    download: 'M12 4v11m0 0 4.5-4.5M12 15l-4.5-4.5M5 19.5h14',
    enlarge: 'M10.5 17a6.5 6.5 0 1 0 0-13 6.5 6.5 0 0 0 0 13ZM15.3 15.3 20 20M10.5 8v5M8 10.5h5',
    file: 'M6 3.5h8l4 4v13H6zM14 3.5v4h4',
    folder: 'M3.5 6h6l2 2.5h9V19h-17z',
    heart: 'M12 20S4 15.2 4 9.5A4.4 4.4 0 0 1 12 7a4.4 4.4 0 0 1 8 2.5C20 15.2 12 20 12 20Z',
    info: 'M12 20.5a8.5 8.5 0 1 0 0-17 8.5 8.5 0 0 0 0 17ZM12 11v5.5M12 7.6v.1',
    left: 'M15 5l-7 7 7 7',
    lock: 'M6 11h12v9H6zM8.5 11V8a3.5 3.5 0 0 1 7 0v3',
    upload: 'M12 16V4m-5 5l5-5 5 5M4 20h16',
    more: 'M4.4 12a.6.6 0 1 0 1.2 0 .6.6 0 1 0-1.2 0M11.4 12a.6.6 0 1 0 1.2 0 .6.6 0 1 0-1.2 0M18.4 12a.6.6 0 1 0 1.2 0 .6.6 0 1 0-1.2 0',
    move: 'M4 12h12m0 0-4.5-4.5M16 12l-4.5 4.5M20 5v14',
    pencil: 'M4.5 19.5l1-4.5L16 4.5l3.5 3.5L9 18.5z',
    person: 'M12 11.5a3.8 3.8 0 1 0 0-7.6 3.8 3.8 0 0 0 0 7.6ZM4.5 20c.6-3.8 3.6-5.8 7.5-5.8s6.9 2 7.5 5.8',
    people: 'M9 11.2a3.4 3.4 0 1 0 0-6.8 3.4 3.4 0 0 0 0 6.8ZM2.5 19.5c.5-3.5 3-5.3 6.5-5.3s6 1.8 6.5 5.3M15.5 4.8a3.4 3.4 0 0 1 0 6M17.8 14.6c2.1.7 3.4 2.3 3.7 4.9',
    photos: 'M4 5h16v14H4zM4 16l4.5-5 4 4.2 2.5-2.7L20 17M15.5 9h.01',
    place: 'M12 21s6.5-6.2 6.5-11.2a6.5 6.5 0 0 0-13 0C5.5 14.8 12 21 12 21Zm0-9a2.3 2.3 0 1 0 0-4.6 2.3 2.3 0 0 0 0 4.6Z',
    reduce: 'M10.5 17a6.5 6.5 0 1 0 0-13 6.5 6.5 0 0 0 0 13ZM15.3 15.3 20 20M8 10.5h5',
    plus: 'M12 5v14M5 12h14',
    remove: 'M7 4h13v13H7zM4 8v12h12M10.5 10.5h6',
    restore: 'M9.5 5.5 5 10l4.5 4.5M5 10h9a5 5 0 0 1 0 10h-3',
    right: 'M9 5l7 7-7 7',
    settings: 'M4 7.5h7M17 7.5h3M4 16.5h3M13 16.5h7M14 10.4a2.9 2.9 0 1 0 0-5.8 2.9 2.9 0 0 0 0 5.8ZM10 19.4a2.9 2.9 0 1 0 0-5.8 2.9 2.9 0 0 0 0 5.8Z',
    side: 'M4 5h16v14H4zM10 5v14M7 8.5v.1M7 12v.1',
    search: 'M10.5 17a6.5 6.5 0 1 0 0-13 6.5 6.5 0 0 0 0 13ZM15.3 15.3 20 20',
    star: 'M12 4l2.4 5.2 5.6.6-4.2 3.8 1.2 5.6-5-2.9-5 2.9 1.2-5.6L4 9.8l5.6-.6z',
    tag: 'M4 4h7.5l8.5 8.5-7.5 7.5L4 11.5zM8 8h.01',
    tick: 'M5 12.5l4.5 4.5L19 7.5',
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
