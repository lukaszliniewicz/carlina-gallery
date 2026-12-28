<script lang="ts">
  import { onMount } from 'svelte';
  import {
    APIError,
    disconnectNextcloud,
    listConnectors,
    type AuthenticatedSession,
    type ConnectorAccount
  } from './auth';
  import NextcloudFlowAction from './NextcloudFlowAction.svelte';
  import CaptureTimezoneSettings from './CaptureTimezoneSettings.svelte';
  import CaptureDateCandidateBackfill from './CaptureDateCandidateBackfill.svelte';
  import TaxonomyCard from './TaxonomyCard.svelte';
  import LibrarySearchSettings from './LibrarySearchSettings.svelte';
  import PhotoFolders from './PhotoFolders.svelte';

  let {
    auth,
    nextcloudEnabled = false,
    sourceEnabled = false,
    captureTimezoneEnabled = false,
    captureDateCandidateBackfillEnabled = false,
    semanticSearchEnabled = false,
    onopenproviders,
    taxonomyTagsEnabled = false,
    taxonomyAdminLibraryIDs = []
  }: {
    auth: AuthenticatedSession;
    nextcloudEnabled?: boolean;
    sourceEnabled?: boolean;
    captureTimezoneEnabled?: boolean;
    captureDateCandidateBackfillEnabled?: boolean;
    semanticSearchEnabled?: boolean;
    onopenproviders?: () => void;
    taxonomyTagsEnabled?: boolean;
    taxonomyAdminLibraryIDs?: string[];
  } = $props();

  let connectors = $state<ConnectorAccount[]>([]);
  let loadingConnectors = $state(false);
  let connectorMessage = $state('');
  let disconnectingID = $state('');
  let confirmingID = $state('');
  const ownerMemberships = $derived(auth.memberships.filter((membership) => membership.role === 'owner'));

  const formatDate = (value: string) =>
    new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(
      new Date(value)
    );

  onMount(() => {
    if (nextcloudEnabled) void loadConnectors();
  });

  async function loadConnectors() {
    loadingConnectors = true;
    connectorMessage = '';
    try {
      connectors = (await listConnectors()).connectors;
    } catch {
      connectorMessage = 'Connected accounts could not be loaded.';
    } finally {
      loadingConnectors = false;
    }
  }

  function linked(result: { connector?: ConnectorAccount }) {
    if (!result.connector) {
      connectorMessage = 'Nextcloud authorization completed without an account record.';
      return;
    }
    connectors = [result.connector, ...connectors.filter((item) => item.id !== result.connector!.id)];
    connectorMessage = `${result.connector.display_name || result.connector.login_name} is connected.`;
  }

  async function disconnect(connector: ConnectorAccount) {
    if (disconnectingID) return;
    if (confirmingID !== connector.id) {
      confirmingID = connector.id;
      return;
    }
    disconnectingID = connector.id;
    connectorMessage = '';
    try {
      const result = await disconnectNextcloud(connector.id, auth.csrf_token);
      connectors = connectors.filter((item) => item.id !== connector.id);
      confirmingID = '';
      connectorMessage = result.remote_cleanup_pending
        ? 'Carlina access is closed. Nextcloud token removal will retry automatically.'
        : 'Nextcloud was disconnected and its app password was removed.';
    } catch (error) {
      connectorMessage =
        error instanceof APIError && error.status === 401
          ? 'Your Carlina session expired. Sign in again before disconnecting Nextcloud.'
          : 'Nextcloud could not be disconnected.';
    } finally {
      disconnectingID = '';
    }
  }
</script>

<section class="settings-view" aria-labelledby="account-title">
  <header class="settings-heading">
    <div><span class="eyebrow">Identity and access</span><h1 id="account-title">Your account</h1></div>
  </header>
  <div class="settings-grid">
    <article class="settings-card">
      <span class="eyebrow">Profile</span>
      <h2>{auth.user.display_name}</h2>
      <dl>
        <div><dt>Username</dt><dd>{auth.user.username ?? 'External identity'}</dd></div>
        {#if auth.user.email}<div><dt>Email</dt><dd>{auth.user.email}</dd></div>{/if}
        <div><dt>System role</dt><dd class="capitalize">{auth.user.system_role}</dd></div>
      </dl>
    </article>
    <article class="settings-card">
      <span class="eyebrow">Browser session</span>
      <h2>Current device</h2>
      <dl>
        <div><dt>Signed in</dt><dd>{formatDate(auth.session.created_at)}</dd></div>
        <div><dt>Absolute expiry</dt><dd>{formatDate(auth.session.absolute_expires_at)}</dd></div>
      </dl>
      <p class="settings-note">Activity extends the idle timeout, never the absolute expiry.</p>
    </article>
  </div>
  <article class="settings-card membership-card">
    <header class="membership-heading">
      <span class="eyebrow">Libraries</span>
      <h2>Your access</h2>
    </header>
    {#if auth.memberships.length === 0}
      <p class="settings-note">No library has been assigned to this account yet.</p>
    {:else}
      <ul class="membership-list">
        {#each auth.memberships as membership (membership.library_id)}
          <li>
            <div><strong>{membership.library_name}</strong><span>{membership.library_key}</span></div>
            <div><span class="role-chip">{membership.role}</span><span>{membership.location_precision} locations</span></div>
          </li>
        {/each}
      </ul>
    {/if}
  </article>
  {#if semanticSearchEnabled}
    {#each auth.memberships.filter((membership) => auth.user.system_role === 'admin' || ['owner', 'manager'].includes(membership.role)) as membership (membership.library_id)}
      <LibrarySearchSettings {auth} {membership} {onopenproviders} />
    {/each}
  {/if}
  {#if captureTimezoneEnabled}
    {#each ownerMemberships as membership (membership.library_id)}
      <CaptureTimezoneSettings {membership} csrfToken={auth.csrf_token} />
    {/each}
  {/if}
  {#if captureDateCandidateBackfillEnabled}
    {#each ownerMemberships as membership (membership.library_id)}
      <CaptureDateCandidateBackfill {membership} csrfToken={auth.csrf_token} />
    {/each}
  {/if}
  {#if taxonomyTagsEnabled}
    {#each auth.memberships.filter((membership) => taxonomyAdminLibraryIDs.includes(membership.library_id)) as membership (membership.library_id)}
      <TaxonomyCard
        libraryID={membership.library_id}
        libraryName={membership.library_name}
        csrfToken={auth.csrf_token}
      />
    {/each}
  {/if}
  {#if nextcloudEnabled}
    <article class="settings-card connector-card">
      <div class="connector-heading">
        <div><span class="eyebrow">External identity</span><h2>Nextcloud accounts</h2></div>
        <NextcloudFlowAction
          intent="link"
          csrfToken={auth.csrf_token}
          label="Connect Nextcloud"
          oncompleted={linked}
          disabled={disconnectingID !== ''}
        />
      </div>
      {#if connectorMessage}<p class="form-message" class:error={connectorMessage.includes('could not') || connectorMessage.includes('expired')} aria-live="polite">{connectorMessage}</p>{/if}
      {#if loadingConnectors}
        <p class="settings-note" aria-live="polite">Loading connected accounts…</p>
      {:else if connectors.length === 0}
        <p class="settings-note">Connect a Nextcloud account once, then use it as a separate Carlina sign-in method.</p>
      {:else}
        <ul class="connector-list">
          {#each connectors as connector (connector.id)}
            <li>
              <div class="connector-mark" aria-hidden="true">NC</div>
              <div>
                <strong>{connector.display_name || connector.login_name}</strong>
                <span>{connector.login_name} · {new URL(connector.server_url).host}</span>
                <small>Verified {formatDate(connector.verified_at)}</small>
              </div>
              <div class="connector-actions">
                {#if confirmingID === connector.id}
                  <span>Remove Carlina access and the Nextcloud app password?</span>
                  <button class="danger-action" type="button" onclick={() => disconnect(connector)} disabled={disconnectingID === connector.id}>
                    {disconnectingID === connector.id ? 'Disconnecting…' : 'Confirm disconnect'}
                  </button>
                  <button class="quiet-action" type="button" onclick={() => (confirmingID = '')} disabled={disconnectingID === connector.id}>Cancel</button>
                {:else}
                  <button class="quiet-action" type="button" onclick={() => disconnect(connector)}>Disconnect</button>
                {/if}
              </div>
            </li>
          {/each}
        </ul>
      {/if}
    </article>
  {/if}
  {#if sourceEnabled}
    <PhotoFolders {auth} {connectors} {nextcloudEnabled} />
  {/if}
</section>
