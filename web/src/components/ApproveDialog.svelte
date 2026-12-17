<!-- Asks the user to compare a PENDING node's join code with the one its
     machine shows, to choose whether it stores the CA and its priority, and to
     approve or reject it (spec §11, §7.2). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { untrack } from "svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { Priority } from "../gen/homestead/v1/records_pb";
  import { Call } from "../lib/call.svelte";
  import { NEEDS_PODMAN, podmanWorks } from "../lib/doctor";
  import { encryption, machine, priorityChoices, priorityMeaning, priorityName } from "../lib/format";
  import { APPROVE_OR_REJECT } from "../lib/outcomes";
  import type { HeldNode } from "../lib/state.svelte";
  import CallDialog from "./CallDialog.svelte";
  import StoreCaOnNotice from "./StoreCaOnNotice.svelte";

  let {
    node,
    nodes,
    onclose,
  }: { node: HeldNode; nodes: Client<typeof NodesService>; onclose: () => void } = $props();

  const uid = $props.id();
  const call = new Call(APPROVE_OR_REJECT);
  const disk = $derived(encryption(node));
  let frame: ReturnType<typeof CallDialog>;
  // Only a node whose Podman works may store the CA: it runs the services
  // container. Its box is greyed out otherwise.
  const canStore = $derived(podmanWorks(node));
  // The dialog offers the server's default first (spec §7.2): Store CA is off
  // when it is never, or the node can't store it, and a node turned on from
  // there starts at normal.
  let stores = $state(untrack(() => node.defaultPriority !== Priority.NEVER && canStore));
  let priority = $state(untrack(() => (node.defaultPriority === Priority.NEVER ? Priority.NORMAL : node.defaultPriority)));
  // The decision on its way, for its button's label.
  let deciding = $state<"approve" | "reject" | null>(null);

  function decide(decision: "approve" | "reject"): void {
    deciding = decision;
    const send = async (): Promise<void> => {
      if (decision === "approve") await nodes.approve({ id: node.id, priority: stores ? priority : Priority.NEVER });
      else await nodes.reject({ id: node.id });
    };
    void call.run(send, () => frame.close());
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Approve <bdi>{node.name}</bdi>?{/snippet}

  <p>Approve it only if the joining machine shows the same code:</p>
  <p class="join-code">{node.joinCode}</p>
  <p class="machine">
    <bdi>{node.hostname}</bdi>: <bdi>{machine(node.facts)}</bdi>
  </p>

  <p title={disk.title}>Disk encryption: {disk.text}</p>
  <label>
    <input type="checkbox" aria-label="Store CA" bind:checked={stores} disabled={call.running || !canStore} />
    Store CA
    {#if !canStore}<span class="hint">{NEEDS_PODMAN}</span>{/if}
  </label>
  {#if stores}
    <StoreCaOnNotice {node} />
    <label for="{uid}-priority">Priority</label>
    <select id="{uid}-priority" bind:value={priority} disabled={call.running}>
      {#each priorityChoices as choice (choice)}
        <option value={choice}>{priorityName(choice)}</option>
      {/each}
    </select>
    <p class="hint">{priorityMeaning(priority)}</p>
  {/if}
  {#if node.facts.battery && node.defaultPriority === Priority.NEVER}
    <p class="hint">
      This machine has a battery, so Store CA is off: a node that stores the CA holds the whole store and can decrypt
      it, and a laptop leaves the house.
    </p>
  {/if}

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={() => decide("reject")}>
      {call.running && deciding === "reject" ? "Rejecting…" : "Reject"}
    </button>
    <button type="button" class="primary" disabled={call.running} onclick={() => decide("approve")}>
      {call.running && deciding === "approve" ? "Approving…" : "Approve"}
    </button>
  {/snippet}
</CallDialog>

<style>
  .join-code {
    margin: 0.5rem 0 1rem;
    font-family: var(--mono);
    font-size: 2rem;
    letter-spacing: 0.2em;
  }

  .machine {
    color: var(--muted);
  }
</style>
