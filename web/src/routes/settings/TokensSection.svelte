<!-- API tokens (public.proto, TokenService): the list, a form that creates
     one and shows it once, and revoking one after asking. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import { TokenScope, type Token, type TokenService } from "../../gen/homestead/v1/public_pb";
  import { required } from "../../lib/api";
  import { Call } from "../../lib/call.svelte";
  import { calendarDate, clockTime, scopeName } from "../../lib/format";
  import { errorText, TOKEN_CREATE } from "../../lib/outcomes";
  import CreatedTokenDialog from "./CreatedTokenDialog.svelte";
  import RevokeDialog from "./RevokeDialog.svelte";

  let { tokens }: { tokens: Client<typeof TokenService> } = $props();

  // The scopes a new token can have. Shell allows no call in the cluster
  // core (public.proto, TokenScope), so it is not offered.
  const SCOPE_CHOICES = [TokenScope.READ, TokenScope.WRITE] as const;

  // A token as the list shows it, checked when it arrives. Its creation
  // date and time each stay on one line, but a narrow screen may put them on
  // two.
  interface ListedToken {
    id: string;
    name: string;
    scope: string;
    created: { date: string; time: string };
  }

  const uid = $props.id();
  let listed = $state.raw<ListedToken[] | null>(null);
  let listError = $state<string | null>(null);

  const create = new Call(TOKEN_CREATE);
  let name = $state("");
  let scope = $state<TokenScope>(TokenScope.READ);
  // The new token, shown once. Dropped when its dialog closes, however it
  // closes, so the plaintext leaves the page's state and the DOM.
  let created = $state.raw<{ name: string; plaintext: string } | null>(null);

  let revoking = $state.raw<ListedToken | null>(null);

  function shown(token: Token): ListedToken {
    const created = required(token.created, `the created time of token ${token.id}`);
    return {
      id: token.id,
      name: token.name,
      scope: scopeName(token.scope),
      created: { date: calendarDate(created), time: clockTime(created) },
    };
  }

  async function load(): Promise<void> {
    listError = null;
    try {
      listed = (await tokens.list({})).tokens.map(shown);
    } catch (err) {
      listError = errorText(err);
    }
  }

  onMount(() => {
    void load();
  });

  function submit(event: SubmitEvent): void {
    event.preventDefault();
    void create.run(
      async () => {
        const response = await tokens.create({ name, scope });
        return { name: required(response.token, "TokenServiceCreateResponse.token").name, plaintext: response.plaintext };
      },
      (token) => {
        created = token;
        name = "";
        void load();
      },
    );
  }
</script>

<section class="page-section" aria-labelledby="{uid}-title">
  <h2 id="{uid}-title">API tokens</h2>
  <p class="hint">Scripts and the command-line tool call the API with a token.</p>
  {#if listError}<p class="error" role="alert"><bdi>{listError}</bdi></p>{/if}
  {#if listed === null}
    {#if !listError}<p class="notice">Loading…</p>{/if}
  {:else if listed.length === 0}
    <p>No API tokens.</p>
  {:else}
    <table>
      <thead>
        <tr><th scope="col">Name</th><th scope="col">Scope</th><th scope="col">Created</th><th></th></tr>
      </thead>
      <tbody>
        {#each listed as token (token.id)}
          <tr>
            <td><bdi>{token.name}</bdi></td>
            <td>{token.scope}</td>
            <td><span class="unbroken">{token.created.date}</span> <span class="unbroken">{token.created.time}</span></td>
            <td>
              <button type="button" class="danger" aria-label="Revoke {token.name}" onclick={() => (revoking = token)}>
                Revoke
              </button>
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  {/if}

  <form onsubmit={submit}>
    <h3>New token</h3>
    <label for="{uid}-name">Token name</label>
    <input id="{uid}-name" bind:value={name} required disabled={create.running} />
    <label for="{uid}-scope">Scope</label>
    <select id="{uid}-scope" bind:value={scope} disabled={create.running}>
      {#each SCOPE_CHOICES as choice (choice)}
        <option value={choice}>{scopeName(choice)}</option>
      {/each}
    </select>
    <p class="hint">Read sees the cluster. Write also changes it.</p>
    {#if create.error}<p class="error" role="alert"><bdi>{create.error}</bdi></p>{/if}
    <button type="submit" class="primary" disabled={create.running}>
      {create.running ? "Creating the token…" : "Create the token"}
    </button>
  </form>
</section>

{#if created}
  <CreatedTokenDialog token={created} onclose={() => (created = null)} />
{/if}
{#if revoking}
  <RevokeDialog
    token={revoking}
    {tokens}
    onclose={() => (revoking = null)}
    onrevoked={() => {
      void load();
    }}
  />
{/if}

<style>
  h3 {
    margin: 1.25rem 0 0;
    font-size: 1rem;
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

  .unbroken {
    white-space: nowrap;
  }

  td:last-child {
    text-align: right;
  }
</style>
