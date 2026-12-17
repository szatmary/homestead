<!-- A node's Store CA checkbox (spec §7.5), and its label: checked while the
     node's priority is not never. Clicking it does not change it: it asks
     first, in a dialog, and the box follows the node once the change is made.
     A node that doesn't store the CA, and whose Podman doesn't work, can't be
     turned on: its box is greyed out, saying so. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { Priority } from "../gen/homestead/v1/records_pb";
  import { NEEDS_PODMAN, podmanWorks } from "../lib/doctor";
  import type { HeldNode } from "../lib/state.svelte";
  import StoreCaDialog from "./StoreCaDialog.svelte";

  // id: the box's id, for its <label for> beside it. describedby: the id of
  // the warning of a CA on an unencrypted disk, while there is one.
  // disabled: the box's screen has a call in flight. The box and its dialog
  // must not sit inside a <label>: a click in the dialog would activate the
  // box.
  let {
    node,
    nodes,
    id,
    describedby,
    disabled = false,
  }: {
    node: HeldNode;
    nodes: Client<typeof NodesService>;
    id: string;
    describedby?: string;
    disabled?: boolean;
  } = $props();

  // The node as it was when the user clicked. The dialog keeps it until it
  // closes, even once Watch shows the node changed, so that the outcome of
  // its call is always shown.
  let changing = $state.raw<HeldNode | null>(null);
  const needsPodman = $derived(node.priority === Priority.NEVER && !podmanWorks(node));

  function ask(event: MouseEvent): void {
    event.preventDefault();
    changing = node;
  }
</script>

<input
  type="checkbox"
  {id}
  aria-label="Store CA"
  aria-describedby={describedby}
  checked={node.priority !== Priority.NEVER}
  disabled={disabled || needsPodman}
  onclick={ask}
/>
<label for={id}>Store CA</label>
{#if needsPodman}<span class="hint">{NEEDS_PODMAN}</span>{/if}
{#if changing}
  <StoreCaDialog node={changing} {nodes} onclose={() => (changing = null)} />
{/if}

<style>
  label {
    display: inline;
  }
</style>
