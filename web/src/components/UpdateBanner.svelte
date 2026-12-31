<!-- What there is to say of updates of Homestead itself, in the server's words
     (public.proto, UpdatesService): a release there is, with a button that
     asks before it starts the update; one under way, with each node's part and
     a button that stops it; or why one stopped. Nothing when there is nothing
     to say. The server says which of the buttons the caller may use. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import { UpdateState } from "../gen/homestead/v1/records_pb";
  import type { UpdatesService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { UpdatesStore } from "../lib/updates.svelte";
  import StartUpdateDialog from "./StartUpdateDialog.svelte";

  let { updates }: { updates: Client<typeof UpdatesService> } = $props();

  // svelte-ignore state_referenced_locally (the page has one client)
  const store = new UpdatesStore(updates);
  onMount(() => store.start());

  const status = $derived(store.status);
  const stopped = $derived(status?.update?.state === UpdateState.STOPPED);
  const nodes = $derived(stopped || status?.update?.state === UpdateState.RUNNING ? (status?.update?.nodes ?? []) : []);

  // The release that the open dialog asks about.
  let asking = $state<string | null>(null);

  const stopCall = new Call();
  function stop(): void {
    void stopCall.run(
      () => updates.stop({}),
      (answer) => store.take(answer.status),
    );
  }
</script>

{#if store.error}<p class="error" role="alert"><bdi>{store.error}</bdi></p>{/if}

{#if status !== undefined && status.summary !== ""}
  <section class="banner" class:calm={!stopped} aria-label="Homestead update">
    <div class="says" role="status">
      <p class="summary"><bdi>{status.summary}</bdi></p>
      {#if status.blocked !== ""}<p class="blocked"><bdi>{status.blocked}</bdi></p>{/if}
    </div>
    {#if status.offer !== "" || status.blocked !== ""}
      <button type="button" class="primary" disabled={status.offer === ""} onclick={() => (asking = status.offer)}>Update</button>
    {/if}
    {#if status.canStop}
      <button type="button" disabled={stopCall.running} onclick={stop}>{stopCall.running ? "Stopping…" : "Stop"}</button>
    {/if}
    {#if nodes.length > 0}
      <ul>
        {#each nodes as node (node.nodeId)}
          <li><bdi class="name">{node.name}</bdi> <bdi>{node.summary}</bdi></li>
        {/each}
      </ul>
    {/if}
  </section>
{/if}
{#if stopCall.error}<p class="error" role="alert"><bdi>{stopCall.error}</bdi></p>{/if}

{#if asking !== null}
  <StartUpdateDialog {updates} version={asking} onstarted={(started) => store.take(started)} onclose={() => (asking = null)} />
{/if}

<style>
  /* Nothing is wrong: only an update that stopped is a warning. */
  .calm {
    background: var(--surface);
    border-color: var(--border);
  }

  .says {
    flex: 1;
    overflow-wrap: anywhere;
  }

  .summary {
    font-weight: 600;
  }

  .blocked {
    color: var(--muted);
  }

  ul {
    flex-basis: 100%;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    display: grid;
    grid-template-columns: minmax(6rem, 12rem) minmax(0, 1fr);
    gap: 0.5rem;
    padding: 0.125rem 0;
    overflow-wrap: anywhere;
  }
</style>
