<script lang="ts">
  import { onMount } from 'svelte';
  import { locale, t } from '../text';
  import { deviceName, devices, signOut, type Device } from './accounts';

  let known = $state.raw<Device[]>();
  let busy = $state(false);
  let problem = $state('');

  const time = new Intl.DateTimeFormat(locale, { dateStyle: 'long', timeStyle: 'short' });

  onMount(load);

  // Only the answer to the newest question counts.
  let latest = 0;

  export async function load() {
    const turn = ++latest;
    try {
      const found = await devices();
      if (turn === latest) known = found;
    } catch {
      if (turn === latest) problem = t.common.loadProblem;
    }
  }

  async function end(device?: Device) {
    busy = true;
    problem = '';
    try {
      await signOut(device?.id);
      await load();
    } catch {
      problem = t.devices.problem;
    } finally {
      busy = false;
    }
  }
</script>

<section class="settings-card" aria-labelledby="devices">
  <h2 id="devices">{t.devices.title}</h2>
  <p>{t.devices.help}</p>
  {#if known}
    <ul>
      {#each known as device (device.id)}
        {@const name = deviceName(device.browser)}
        <li>
          <p><strong>{name}</strong><span>{device.current ? t.devices.current : t.devices.lastSeen(time.format(new Date(device.last_seen)))}</span></p>
          {#if !device.current}
            <button class="secondary-action" type="button" disabled={busy} aria-label={t.devices.signOutOf(name)} onclick={() => end(device)}>{t.account.signOut}</button>
          {/if}
        </li>
      {/each}
    </ul>
    {#if known.length > 2}
      <div class="actions"><button class="secondary-action" type="button" disabled={busy} onclick={() => end()}>{t.devices.signOutOthers}</button></div>
    {/if}
  {/if}
  {#if problem}<p class="form-message error" role="alert">{problem}</p>{/if}
</section>

<style>
  ul {
    display: grid;
    margin: 0;
    padding: 0;
    gap: 14px;
    list-style: none;
  }

  li {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  span {
    display: block;
    color: var(--quiet);
  }

  li button {
    flex: none;
  }
</style>
