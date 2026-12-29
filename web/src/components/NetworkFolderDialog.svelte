<!-- Adds a network folder, or edits one (public.proto, NetworkFoldersService.Save): a name,
     a node, a folder on that node, which the node checks before the
     cluster saves the network folder, and whether it is read only. A new network folder
     starts with no node chosen, and an edit of a network folder whose node is no
     longer a member shows that node, greyed: either way Save waits for a
     member node. Browse picks the folder on the node chosen, once it is
     online (FolderPicker). A folder picked that Homestead can't write in
     says, under the folder, what a writable network folder of it needs, while it
     is the folder and the network folder isn't read only. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { untrack } from "svelte";
  import type { NetworkFolder, NetworkFoldersService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { NETWORK_FOLDER_SAVE } from "../lib/outcomes";
  import { networkFolderNode } from "../lib/networkfolders";
  import type { HeldNode } from "../lib/state.svelte";
  import CallDialog from "./CallDialog.svelte";
  import FolderPicker from "./FolderPicker.svelte";

  let {
    networkFolder,
    approved,
    networkFolders,
    onclose,
  }: {
    networkFolder: NetworkFolder | null;
    // The nodes a network folder may be on, by name.
    approved: readonly HeldNode[];
    networkFolders: Client<typeof NetworkFoldersService>;
    onclose: () => void;
  } = $props();

  const uid = $props.id();
  const call = new Call(NETWORK_FOLDER_SAVE);
  let frame: ReturnType<typeof CallDialog>;
  // The dialog opens on the network folder it edits, and the user changes the copy.
  let fields = $state(
    untrack(() => ({
      name: networkFolder?.name ?? "",
      nodeId: networkFolder?.nodeId ?? "",
      path: networkFolder?.path ?? "",
      readOnly: networkFolder?.readOnly ?? false,
    })),
  );
  // The network folder the dialog edits, if its node is not a member.
  const gone = $derived(networkFolder !== null && !approved.some((n) => n.id === networkFolder.nodeId) ? networkFolder : null);
  // The member node chosen, if one is.
  const member = $derived(approved.find((n) => n.id === fields.nodeId));
  // The node the folder picker is open for, which stays its node until it
  // closes.
  let browsing = $state<HeldNode | null>(null);
  // The folder last picked, on its node, if Homestead can't write in it,
  // with what a writable network folder of it needs, in a few words.
  let picked = $state<{ nodeId: string; path: string; needs: string } | null>(null);
  // What the network folder needs, while it is writable, of a folder picked that
  // Homestead can't write in, if it is the folder; "" otherwise.
  const needs = $derived(
    picked !== null && picked.nodeId === fields.nodeId && picked.path === fields.path && !fields.readOnly
      ? picked.needs
      : "",
  );

  // Takes path, the folder picked on node nodeId, with writeProblem, what a
  // writable network folder of it needs, empty if Homestead can write in it.
  function pick(nodeId: string, path: string, writeProblem: string): void {
    fields.path = path;
    picked = writeProblem === "" ? null : { nodeId, path, needs: writeProblem };
  }

  function submit(event: SubmitEvent): void {
    event.preventDefault();
    void call.run(
      () => networkFolders.save({ id: networkFolder?.id ?? "", ...fields }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}
    {#if networkFolder}Edit <bdi>{networkFolder.name}</bdi>{:else}Add a network folder{/if}
  {/snippet}

  <form id="{uid}-form" onsubmit={submit} novalidate>
    <label for="{uid}-name">Name</label>
    <input id="{uid}-name" bind:value={fields.name} placeholder="Media" disabled={call.running} />
    <label for="{uid}-node">Node</label>
    <select id="{uid}-node" bind:value={fields.nodeId} disabled={call.running}>
      {#if networkFolder === null}<option value="" disabled>Choose a node</option>{/if}
      {#each approved as n (n.id)}<option value={n.id}>{n.name}</option>{/each}
      {#if gone}<option value={gone.nodeId} disabled>{networkFolderNode(gone)}</option>{/if}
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
    {#if needs !== ""}<p class="hint"><bdi>{needs}</bdi></p>{/if}
    <label>
      <input type="checkbox" bind:checked={fields.readOnly} disabled={call.running} />
      Read only
    </label>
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
    {networkFolders}
    onchoose={(path, writeProblem) => pick(node.id, path, writeProblem)}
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
