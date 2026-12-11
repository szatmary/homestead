<!-- A node's Store CA checkbox (spec §7.5): checked while the node's priority
     is not never. Clicking it does not change it: it asks first, in a dialog,
     and the box follows the node once the change is made. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { Priority } from "../gen/homestead/v1/records_pb";
  import type { HeldNode } from "../lib/state.svelte";
  import StoreCaDialog from "./StoreCaDialog.svelte";

  // id: the box's id, for a <label for> beside it. describedby: the ids,
  // space-separated, of what describes the box: the element that names the
  // node, for a box that has other nodes' boxes beside it, and the warning
  // of a CA on an unencrypted disk. disabled: the box's screen has a call in
  // flight. The box and its dialog must not sit inside a <label>: a click in
  // the dialog would activate the box.
  let {
    node,
    nodes,
    id,
    describedby,
    disabled = false,
  }: {
    node: HeldNode;
    nodes: Client<typeof NodesService>;
    id?: string;
    describedby?: string;
    disabled?: boolean;
  } = $props();

  // The node as it was when the user clicked. The dialog keeps it until it
  // closes, even once Watch shows the node changed, so that the outcome of
  // its call is always shown.
  let changing = $state.raw<HeldNode | null>(null);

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
  {disabled}
  onclick={ask}
/>
{#if changing}
  <StoreCaDialog node={changing} {nodes} onclose={() => (changing = null)} />
{/if}
