<!-- Picks a network folder on a node (public.proto, NetworkFoldersService.Browse):
     it lists the folders in one folder there, goes into one or up, and
     Choose hands the folder it shows to onchoose, with what a writable
     network folder of it needs, if Homestead can't write in it. It starts at start,
     the network folder so far, if the node lists it, and at / otherwise. A
     folder that can't be a network folder's is greyed, saying why, and can still be
     gone into if the node lets it; one Homestead can't write in says so,
     and can be chosen. A listing changes
     nothing, so the picker can be left while one runs: leaving ends it. -->
<script lang="ts">
  import { Code, ConnectError, type Client } from "@connectrpc/connect";
  import { onDestroy, onMount } from "svelte";
  import type { NetworkFoldersService, NetworkFoldersServiceBrowseResponse } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import CallDialog from "./CallDialog.svelte";

  let {
    nodeId,
    nodeName,
    start,
    networkFolders,
    onchoose,
    onclose,
  }: {
    nodeId: string;
    nodeName: string;
    // The network folder's folder so far: empty, or a path the node may not list.
    start: string;
    networkFolders: Client<typeof NetworkFoldersService>;
    // Takes the folder chosen, and what a writable network folder of it needs, in a
    // few words: empty if Homestead can write in it.
    onchoose: (path: string, writeProblem: string) => void;
    onclose: () => void;
  } = $props();

  const call = new Call();
  let frame: ReturnType<typeof CallDialog>;
  // Ends the listing in flight, if any, as the picker goes.
  const leaving = new AbortController();
  onDestroy(() => leaving.abort());
  // The folder shown, and the node's answer for it.
  let shown = $state<{ path: string; answer: NetworkFoldersServiceBrowseResponse } | null>(null);

  function browse(path: string): Promise<NetworkFoldersServiceBrowseResponse> {
    return networkFolders.browse({ nodeId, path }, { signal: leaving.signal });
  }

  // The listing of start, if the node lists it, and of / otherwise: start
  // may be a path that breaks Save's rule, which the API refuses as
  // InvalidArgument, or one the node can't list.
  async function first(): Promise<{ path: string; answer: NetworkFoldersServiceBrowseResponse }> {
    const path = start;
    if (path !== "" && path !== "/") {
      try {
        const answer = await browse(path);
        if (answer.unlisted === "") return { path, answer };
      } catch (err) {
        if (ConnectError.from(err).code !== Code.InvalidArgument) throw err;
      }
    }
    return { path: "/", answer: await browse("/") };
  }

  // Shows listing, unless the node can't list its folder: then the folder
  // shown stays, and the error says why.
  function show(listing: { path: string; answer: NetworkFoldersServiceBrowseResponse }): void {
    if (listing.answer.unlisted !== "") {
      call.error = listing.answer.unlisted;
      return;
    }
    shown = listing;
  }

  // Says how many folders the list holds, which may be more than it shows
  // at once: the list scrolls.
  function counted(answer: NetworkFoldersServiceBrowseResponse): string {
    const n = answer.folders.length;
    if (answer.more) return "First 1000 folders";
    if (n === 0) return "No folders";
    return n === 1 ? "1 folder" : `${n} folders`;
  }

  function go(path: string): void {
    void call.run(async () => ({ path, answer: await browse(path) }), show);
  }

  function into(name: string): void {
    if (shown) go(shown.path === "/" ? `/${name}` : `${shown.path}/${name}`);
  }

  function up(): void {
    if (shown) go(shown.path.slice(0, shown.path.lastIndexOf("/")) || "/");
  }

  function choose(): void {
    if (shown) onchoose(shown.path, shown.answer.writeProblem);
    frame.close();
  }

  onMount(() => {
    void call.run(first, show);
  });
</script>

<CallDialog bind:this={frame} {call} {onclose} leavable>
  {#snippet title()}Folders on <bdi>{nodeName}</bdi>{/snippet}

  {#if shown}
    <p class="path"><bdi>{shown.path}</bdi></p>
    <p class="hint">{counted(shown.answer)}</p>
    <ul class="folders" aria-label="Folders">
      {#if shown.path !== "/"}
        <li><button type="button" disabled={call.running} onclick={up}>Up</button></li>
      {/if}
      {#each shown.answer.folders as f (f.name)}
        <li>
          <button
            type="button"
            class:greyed={f.problem !== ""}
            disabled={call.running || !f.canOpen}
            onclick={() => into(f.name)}
          >
            <bdi>{f.name}</bdi>
            {#if f.problem !== ""}
              <span class="hint">{f.problem}</span>
            {:else if f.cantWrite}
              <span class="hint">Homestead can't write there</span>
            {/if}
          </button>
        </li>
      {/each}
    </ul>
    {#if shown.answer.problem !== ""}
      <p class="hint">Can't choose: {shown.answer.problem}</p>
    {:else if shown.answer.writeProblem !== ""}
      <p class="hint">Homestead can't write there</p>
    {/if}
  {:else if call.running}
    <p class="hint">Loading…</p>
  {/if}

  {#snippet actions()}
    <button type="button" onclick={() => frame.close()}>Cancel</button>
    <button
      type="button"
      class="primary"
      disabled={call.running || !shown || shown.answer.problem !== ""}
      onclick={choose}
    >
      Choose
    </button>
  {/snippet}
</CallDialog>

<style>
  .path {
    font-family: var(--mono);
    overflow-wrap: anywhere;
  }

  .folders {
    max-height: 60vh;
    overflow-y: auto;
    margin: 0;
    padding: 0;
    list-style: none;
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  /* A scrollbar that always shows, where the browser would hide it until a
     scroll, as a Mac's does: a list longer than its box shows it scrolls. */
  .folders::-webkit-scrollbar {
    width: 0.6rem;
  }

  .folders::-webkit-scrollbar-thumb {
    background: var(--muted);
    border-radius: var(--radius);
  }

  .folders button {
    display: flex;
    justify-content: space-between;
    gap: 1rem;
    width: 100%;
    border: 0;
    border-radius: 0;
    text-align: start;
  }

  .folders button.greyed,
  .folders button:disabled {
    color: var(--muted);
  }

  .folders .hint {
    margin: 0;
  }
</style>
