<!-- The devices a node lists, each with the name containers use it by, if
     it has one (its share): Use in containers… for a device that can be
     shared, Stop… for a share. A share whose device is not plugged in has a
     row of its own. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NodeDevice, NodesService } from "../gen/homestead/v1/public_pb";
  import type { Device } from "../gen/homestead/v1/records_pb";
  import { deviceKindName } from "../lib/format";
  import type { HeldNode } from "../lib/state.svelte";
  import ShareDeviceDialog from "./ShareDeviceDialog.svelte";
  import UnshareDeviceDialog from "./UnshareDeviceDialog.svelte";

  let { node, nodes }: { node: HeldNode; nodes: Client<typeof NodesService> } = $props();

  // The device or share the user opened a dialog for, as it was then: the
  // dialog keeps it until it closes, whatever the node reports meanwhile.
  let sharing = $state.raw<Device | null>(null);
  let unsharing = $state.raw<NodeDevice | null>(null);

  // "GPU, 8086:3e9b, serial 0001, i915": what tells one device from another.
  function describe(d: Device): string {
    const ids = d.vendor === "" && d.product === "" ? "" : `${d.vendor}:${d.product}`;
    return [deviceKindName(d.kind), ids, d.serial === "" ? "" : `serial ${d.serial}`, d.driver]
      .filter((part) => part !== "")
      .join(", ");
  }

  // "→ card0, renderD128": the files in /dev a container is given.
  function basenames(d: Device): string {
    return d.nodes.map((n) => n.path.slice(n.path.lastIndexOf("/") + 1)).join(", ");
  }
</script>

<ul class="devices">
  {#each node.devices as row (row.device?.path ?? `share:${row.share}`)}
    {@const d = row.device}
    <li>
      <div class="head">
        <strong><bdi>{d?.name ?? row.share}</bdi></strong>
        {#if d && d.nodes.length > 0}<span class="hint"><bdi>→ {basenames(d)}</bdi></span>{/if}
      </div>
      {#if d}<p class="hint"><bdi>{describe(d)}</bdi></p>{/if}
      <div class="status">
        {#if row.share !== ""}
          <span>in containers as {row.share}</span>
          <button type="button" aria-label="Stop… {row.share}" onclick={() => (unsharing = row)}>Stop…</button>
        {:else if d && d.refused === ""}
          <button type="button" aria-label="Use in containers… {d.name}" onclick={() => (sharing = d)}>
            Use in containers…
          </button>
        {/if}
        {#if row.usedBy.length > 0}<span class="hint">used by {row.usedBy.join(", ")}</span>{/if}
      </div>
      {#if row.note !== ""}<p class="hint"><bdi>{row.note}</bdi></p>{/if}
    </li>
  {/each}
</ul>

{#if sharing}
  <ShareDeviceDialog nodeId={node.id} device={sharing} {nodes} onclose={() => (sharing = null)} />
{/if}
{#if unsharing}
  <UnshareDeviceDialog share={unsharing.share} usedBy={unsharing.usedBy} {nodes} onclose={() => (unsharing = null)} />
{/if}

<style>
  .devices {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    padding: 0.5rem 0;
    border-top: 1px solid var(--border);
  }

  li:first-child {
    padding-top: 0;
    border-top: none;
  }

  li p {
    margin: 0.15rem 0 0;
  }

  .head,
  .status {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 0.25rem 0.75rem;
  }

  .status {
    margin-top: 0.25rem;
  }

  .status:empty {
    display: none;
  }
</style>
