<!-- Adds a share, or edits one (public.proto, SharesService.Save): a name,
     a node, and a folder on that node, which the node checks before the
     cluster saves the share. A new share starts with no node chosen, and an
     edit of a share whose node is no longer a member shows that node,
     greyed: either way Save waits for a member node. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { untrack } from "svelte";
  import type { Share, SharesService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { SHARE_SAVE } from "../lib/outcomes";
  import { shareNode } from "../lib/shares";
  import type { HeldNode } from "../lib/state.svelte";
  import CallDialog from "./CallDialog.svelte";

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
    })),
  );
  // The share the dialog edits, if its node is not a member.
  const gone = $derived(share !== null && !approved.some((n) => n.id === share.nodeId) ? share : null);
  const onMember = $derived(approved.some((n) => n.id === fields.nodeId));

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
    <input
      id="{uid}-path"
      bind:value={fields.path}
      placeholder="/srv/media"
      autocomplete="off"
      spellcheck="false"
      disabled={call.running}
    />
  </form>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="submit" form="{uid}-form" class="primary" disabled={call.running || !onMember}>
      {call.running ? "Checking…" : "Save"}
    </button>
  {/snippet}
</CallDialog>
