<!-- Settings (spec §16): the cluster's CA fingerprint and the web CA
     certificate to download, API tokens, and the admin password. -->
<script lang="ts">
  import { Code } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import { TokenScope, type ClusterServiceInfoResponse, type Token } from "../gen/homestead/v1/public_pb";
  import { errorText, required, type Clients, type Meanings } from "../lib/api";
  import { dateTime, scopeName } from "../lib/format";
  import { newPasswordProblem } from "../lib/rules";

  let { clients, onsessionend }: { clients: Clients; onsessionend: (note: string) => void } = $props();

  // public.proto: the codes of TokenService.Create, TokenService.Revoke and
  // AuthService.ChangePassword.
  const CREATE_MEANINGS: Meanings = {
    [Code.InvalidArgument]: "The cluster refused the token's name or scope.",
  };
  const REVOKE_MEANINGS: Meanings = {
    [Code.NotFound]: "No token has this id any more.",
  };
  const PASSWORD_MEANINGS: Meanings = {
    [Code.PermissionDenied]: "The current password is wrong.",
    [Code.InvalidArgument]: "The cluster refused the new password.",
  };

  // The scopes a new token can have. Shell allows no call in the cluster
  // core (public.proto, TokenScope), so it is not offered.
  const SCOPE_CHOICES = [TokenScope.READ, TokenScope.WRITE] as const;

  const uid = $props.id();

  let info = $state.raw<ClusterServiceInfoResponse | null>(null);
  let infoError = $state<string | null>(null);

  // A token as the list shows it, checked when it arrives.
  interface ListedToken {
    id: string;
    name: string;
    scope: string;
    created: string;
  }

  let tokens = $state.raw<ListedToken[] | null>(null);
  let tokensError = $state<string | null>(null);

  let tokenName = $state("");
  let tokenScope = $state<TokenScope>(TokenScope.READ);
  let creating = $state(false);
  let createError = $state<string | null>(null);
  // The new token, shown once. Cleared when its dialog closes, however it
  // closes, so the plaintext leaves the page's state and the DOM.
  let created = $state.raw<{ name: string; plaintext: string } | null>(null);
  let createdDialog: HTMLDialogElement | undefined = $state();
  let copyNote = $state<string | null>(null);

  let currentPassword = $state("");
  let newPassword = $state("");
  let newPasswordAgain = $state("");
  let changing = $state(false);
  let passwordError = $state<string | null>(null);

  async function loadInfo(): Promise<void> {
    try {
      info = await clients.cluster.info({});
    } catch (err) {
      infoError = errorText(err);
    }
  }

  function listed(token: Token): ListedToken {
    return {
      id: token.id,
      name: token.name,
      scope: scopeName(token.scope),
      created: dateTime(required(token.created, `the created time of token ${token.id}`)),
    };
  }

  async function loadTokens(): Promise<void> {
    tokensError = null;
    try {
      tokens = (await clients.tokens.list({})).tokens.map(listed);
    } catch (err) {
      tokensError = errorText(err);
    }
  }

  onMount(() => {
    void loadInfo();
    void loadTokens();
  });

  function certificateHref(pem: string): string {
    return `data:application/x-x509-ca-cert;charset=utf-8,${encodeURIComponent(pem)}`;
  }

  async function createToken(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    creating = true;
    createError = null;
    try {
      const response = await clients.tokens.create({ name: tokenName, scope: tokenScope });
      created = { name: required(response.token, "TokenServiceCreateResponse.token").name, plaintext: response.plaintext };
      tokenName = "";
      await loadTokens();
    } catch (err) {
      createError = errorText(err, CREATE_MEANINGS);
    } finally {
      creating = false;
    }
  }

  async function copyCreated(plaintext: string): Promise<void> {
    try {
      await navigator.clipboard.writeText(plaintext);
      copyNote = "Copied.";
    } catch (err) {
      copyNote = `Could not copy: ${errorText(err)}`;
    }
  }

  function closeCreated(): void {
    created = null;
    copyNote = null;
  }

  async function revoke(token: ListedToken): Promise<void> {
    tokensError = null;
    try {
      await clients.tokens.revoke({ id: token.id });
      await loadTokens();
    } catch (err) {
      tokensError = errorText(err, REVOKE_MEANINGS);
    }
  }

  async function changePassword(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    passwordError = newPasswordProblem(newPassword, newPasswordAgain);
    if (passwordError !== null) return;
    changing = true;
    try {
      await clients.auth.changePassword({ oldPassword: currentPassword, newPassword });
      onsessionend("The password was changed, which ended every session. Log in with the new password.");
    } catch (err) {
      passwordError = errorText(err, PASSWORD_MEANINGS);
    } finally {
      changing = false;
    }
  }
</script>

<h1>Settings</h1>

<section aria-labelledby="{uid}-ca">
  <h2 id="{uid}-ca">Certificate</h2>
  {#if infoError}
    <p class="error" role="alert"><bdi>{infoError}</bdi></p>
  {:else if info === null}
    <p class="notice">Loading…</p>
  {:else}
    <p>The cluster's CA fingerprint, which <code>homestead status</code> also shows:</p>
    <p class="fingerprint"><code>{info.caFingerprint}</code></p>
    <p>
      <a href={certificateHref(info.webCaCertPem)} download="homestead-ca.crt">Download the CA certificate</a>
    </p>
    <p class="hint">Install it on your devices, and their browsers trust the cluster's pages without a warning.</p>
  {/if}
</section>

<section aria-labelledby="{uid}-tokens">
  <h2 id="{uid}-tokens">API tokens</h2>
  <p class="hint">Scripts and the command-line tool call the API with a token.</p>
  {#if tokensError}<p class="error" role="alert"><bdi>{tokensError}</bdi></p>{/if}
  {#if tokens === null}
    {#if !tokensError}<p class="notice">Loading…</p>{/if}
  {:else if tokens.length === 0}
    <p>No API tokens.</p>
  {:else}
    <table>
      <thead>
        <tr><th scope="col">Name</th><th scope="col">Scope</th><th scope="col">Created</th><th></th></tr>
      </thead>
      <tbody>
        {#each tokens as token (token.id)}
          <tr>
            <td><bdi>{token.name}</bdi></td>
            <td>{token.scope}</td>
            <td class="created">{token.created}</td>
            <td>
              <button type="button" class="danger" aria-label="Revoke {token.name}" onclick={() => revoke(token)}>
                Revoke
              </button>
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  {/if}

  <form onsubmit={createToken}>
    <h3>New token</h3>
    <label for="{uid}-token-name">Token name</label>
    <input id="{uid}-token-name" bind:value={tokenName} required />
    <label for="{uid}-token-scope">Scope</label>
    <select id="{uid}-token-scope" bind:value={tokenScope}>
      {#each SCOPE_CHOICES as scope (scope)}
        <option value={scope}>{scopeName(scope)}</option>
      {/each}
    </select>
    <p class="hint">Read sees the cluster. Write also changes it.</p>
    {#if createError}<p class="error" role="alert"><bdi>{createError}</bdi></p>{/if}
    <button type="submit" class="primary" disabled={creating}>Create the token</button>
  </form>
</section>

<section aria-labelledby="{uid}-password">
  <h2 id="{uid}-password">Change the password</h2>
  <p class="hint">Changing it ends every session, this one too.</p>
  <form onsubmit={changePassword} novalidate>
    <label for="{uid}-current">Current password</label>
    <input id="{uid}-current" type="password" bind:value={currentPassword} autocomplete="current-password" />
    <label for="{uid}-new">New password</label>
    <input id="{uid}-new" type="password" bind:value={newPassword} autocomplete="new-password" />
    <label for="{uid}-again">New password, again</label>
    <input id="{uid}-again" type="password" bind:value={newPasswordAgain} autocomplete="new-password" />
    {#if passwordError}<p class="error" role="alert"><bdi>{passwordError}</bdi></p>{/if}
    <div class="actions">
      <button type="submit" class="primary" disabled={changing}>Change the password</button>
    </div>
  </form>
</section>

{#if created}
  {@const shown = created}
  <dialog
    bind:this={createdDialog}
    {@attach (d) => d.showModal()}
    onclose={closeCreated}
    aria-labelledby="{uid}-created"
  >
    <h2 id="{uid}-created">Token <bdi>{shown.name}</bdi> created</h2>
    <p>Copy it now. This is the only time it is shown.</p>
    <p class="secret"><code>{shown.plaintext}</code></p>
    {#if copyNote}<p role="status">{copyNote}</p>{/if}
    <div class="actions">
      <button type="button" onclick={() => copyCreated(shown.plaintext)}>Copy</button>
      <button type="button" class="primary" onclick={() => createdDialog?.close()}>Done</button>
    </div>
  </dialog>
{/if}

<style>
  section {
    margin-top: 1.5rem;
  }

  section h2 {
    font-size: 1.125rem;
  }

  h3 {
    margin: 1.25rem 0 0;
    font-size: 1rem;
  }

  .fingerprint,
  .secret {
    padding: 0.5rem 0.75rem;
    background: var(--hover);
    border-radius: var(--radius);
    overflow-wrap: anywhere;
  }

  table {
    width: 100%;
    border-collapse: collapse;
  }

  th,
  td {
    padding: 0.4rem 0.5rem;
    text-align: left;
    border-bottom: 1px solid var(--border);
  }

  th {
    color: var(--muted);
    font-weight: 600;
  }

  .created {
    white-space: nowrap;
  }

  td:last-child {
    text-align: right;
  }
</style>
