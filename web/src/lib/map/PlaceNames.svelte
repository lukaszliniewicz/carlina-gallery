<!-- All countries, regions and towns with photos. Each name leads to its photos. -->
<script lang="ts">
  import { countryName } from '../photos/places-by-hand';
  import { addressOf } from '../search/labels';
  import { locale, t } from '../text';
  import type { Town } from './api';

  let { towns, whole = $bindable([]) }: {
    towns: Town[];
    /** The regions of which somebody wants to see all towns */
    whole?: number[];
  } = $props();

  /** A region has often a few towns with most of the photos, and many with one or two. */
  const first = 12;

  const sum = (some: Town[]) => some.reduce((photos, town) => photos + town.photos, 0);
  // Whoever may only know rough places has the photos in the region itself.
  const regionOf = (town: Town) => town.region ?? town;
  const larger = (one: { photos: number }, other: { photos: number }) => other.photos - one.photos;

  const countries = $derived(Object.values(Object.groupBy(towns, ({ country }) => country)).map((inside) => ({
    code: inside![0].country,
    photos: sum(inside!),
    regions: Object.values(Object.groupBy(inside!, (town) => regionOf(town).id)).map((some) => ({
      ...regionOf(some![0]), photos: sum(some!), towns: some!.filter(({ region }) => region)
    })).sort(larger)
  })).sort(larger));

  const number = (photos: number) => photos.toLocaleString(locale);
</script>

{#each countries as { code, photos, regions } (code)}
  <section>
    <h2><a href={addressOf('/', [['country', code]])}>{countryName(code)}</a> <small>{number(photos)}</small></h2>
    <ul>
      {#each regions as region (region.id)}
        {@const all = whole.includes(region.id) || region.towns.length <= first + 1}
        <li>
          <h3><a href={addressOf('/', [['place', String(region.id)]])}>{region.name}</a> <small>{number(region.photos)}</small></h3>
          {#if region.towns.length}
            <p>
              {#each all ? region.towns : region.towns.slice(0, first) as town (town.id)}
                <span><a href={addressOf('/', [['place', String(town.id)]])}>{town.name}</a> <small>{number(town.photos)}</small></span>
              {/each}
              {#if !all}<button class="text-action" type="button" onclick={() => (whole = [...whole, region.id])}>{t.places.more(region.towns.length - first)}</button>{/if}
            </p>
          {/if}
        </li>
      {/each}
    </ul>
  </section>
{/each}

<style>
  section + section {
    margin-top: 34px;
  }

  h2 {
    margin-bottom: 6px;
  }

  h3 {
    font: 600 17px/1.4 var(--text);
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    padding: 10px 0;
    break-inside: avoid;
  }

  p {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0 18px;
  }

  p span {
    white-space: nowrap;
  }

  a {
    display: inline-block;
    padding: 7px 0;
    text-decoration: none;
  }

  a:hover {
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  small {
    color: var(--quiet);
    font: 400 14px var(--text);
  }

  .text-action {
    min-height: 44px;
  }
</style>
