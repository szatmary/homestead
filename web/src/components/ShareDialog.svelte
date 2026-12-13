<!-- Adds a share, or edits one (public.proto, SharesService.Save): a name,
     a node, a folder on that node, which the node checks before the
     cluster saves the share, and whether it is read only. A new share
     starts with no node chosen, and an edit of a share whose node is no
     longer a member shows that node, greyed: either way Save waits for a
     member node. Browse picks the folder on the node chosen, once it is
     online (FolderPicker). A folder picked that Homestead can only read
     ticks Read only, greyed, while it is the folder. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { untrack } from "svelte";
  import type { Share, SharesService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { SHARE_SAVE } from "../lib/outcomes";
  import { shareNode } from "../lib/shares";
  import type { HeldNode } from "../lib/state.svelte";
  import CallDialog from "./CallDialog.svelte";
  import FolderPicker from "./FolderPicker.svelte";

  let {
    share,
    approved,
    shares,
    onclose,
  }: {
    share: Share | null;
    // The nodes a share's folder may be on, by name.
    approved: readonly HeldNode[];
    shares: Client<typeof SharesService>;
    onclose: () => void;
  } = $props();

  const uid = $props.id();
  const call = new Call(SHARE_SAVE);
  let frame: ReturnType<typeof CallDialog>;
  // The dialog opens on the share it edits, and the user changes the copy.
  let fields = $state(
    untrack(() => ({
      name: share?.name ?? "",
      nodeId: share?.nodeId ?? "",
      path: share?.path ?? "",
      readOnly: share?.readOnly ?? false,
    })),
  );
  // The share the dialog edits, if its node is not a member.
  const gone = $derived(share !== null && !approved.some((n) => n.id === share.nodeId) ? share : null);
  // The member node chosen, if one is.
  const member = $derived(approved.find((n) => n.id === fields.nodeId));
  // The node the folder picker is open for, which stays its node until it
  // closes.
  let browsing = $state<HeldNode | null>(null);
  // The folder last picked, on its node, if Homestead can only read it.
  let picked = $state<{ nodeId: string; path: string } | null>(null);
  // Whether the folder is one picked that Homestead can only read: the
  // share can only be read only.
  const cantWrite = $derived(picked !== null && picked.nodeId === fields.nodeId && picked.path === fields.path);

  // Takes path, the folder picked on node nodeId, which Homestead can only
  // read if readOnly: the share is read only then.
  function pick(nodeId: string, path: string, readOnly: boolean): void {
    fields.path = path;
    picked = readOnly ? { nodeId, path } : null;
    if (readOnly) fields.readOnly = true;
  }

  function submit(event: SubmitEvent): void {
    event.preventDefault();
    void call.run(
      () => shares.save({ id: share?.id ?? "", ...fields }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}
    {#if share}Edit <bdi>{share.name}</bdi>{:else}Add a share{/if}
  {/snippet}

  <form id="{uid}-form" onsubmit={submit} novalidate>
    <label for="{uid}-name">Name</label>
    <input id="{uid}-name" bind:value={fields.name} placeholder="Media" disabled={call.running} />
    <label for="{uid}-node">Node</label>
    <select id="{uid}-node" bind:value={fields.nodeId} disabled={call.running}>
      {#if share === null}<option value="" disabled>Choose a node</option>{/if}
      {#each approved as n (n.id)}<option value={n.id}>{n.name}</option>{/each}
      {#if gone}<option value={gone.nodeId} disabled>{shareNode(gone)}</option>{/if}
    </select>
    <label for="{uid}-path">Folder on that node</label>
    <div class="folder">
      <input
        id="{uid}-path"
        bind:value={fields.path}
        placeholder="/srv/media"
        autocomplete="off"
        spellcheck="false"
        disabled={call.running}
      />
      <button type="button" disabled={call.running || !member?.connected} onclick={() => (browsing = member ?? null)}>
        Browse
      </button>
    </div>
    {#if member && !member.connected}<p class="hint"><bdi>{member.name}</bdi> is offline</p>{/if}
    <label>
      <input
        type="checkbox"
        bind:checked={fields.readOnly}
        disabled={call.running || cantWrite}
        aria-describedby={cantWrite ? `${uid}-cant-write` : undefined}
      />
      Read only
    </label>
    {#if cantWrite}<p class="hint" id="{uid}-cant-write">Homestead can't write there</p>{/if}
  </form>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="submit" form="{uid}-form" class="primary" disabled={call.running || !member}>
      {call.running ? "Checking…" : "Save"}
    </button>
  {/snippet}
</CallDialog>

{#if browsing}
  {@const node = browsing}
  <FolderPicker
    nodeId={node.id}
    nodeName={node.name}
    start={fields.path}
    {shares}
    onchoose={(path, readOnly) => pick(node.id, path, readOnly)}
    onclose={() => (browsing = null)}
  />
{/if}

<style>
  .folder {
    display: flex;
    gap: 0.5rem;
    max-width: 24rem;
  }

  .folder input {
    flex: 1;
    min-width: 0;
  }
</style>
