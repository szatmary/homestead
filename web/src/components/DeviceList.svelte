<!-- The devices a node lists. First those that containers use, each by the
     name they use it by (its share), and those that can be shared; a share
     whose device is not plugged in has a row of its own. Those that can't be
     used are folded below, each with why. -->
<script lang="ts">
  import type { NodeDevice } from "../gen/homestead/v1/public_pb";
  import type { Device } from "../gen/homestead/v1/records_pb";
  import { deviceKindName } from "../lib/format";
  import type { HeldNode } from "../lib/state.svelte";

  let { node }: { node: HeldNode } = $props();

  // A device with no share that is refused.
  function unusable(row: NodeDevice): row is NodeDevice & { device: Device } {
    return row.share === "" && row.device !== undefined && row.device.refused !== "";
  }

  const usable = $derived(node.devices.filter((row) => !unusable(row)));
  const refused = $derived(node.devices.filter(unusable));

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

{#if usable.length > 0}
  <ul class="devices">
    {#each usable as row (row.device?.path ?? `share:${row.share}`)}
      {@const d = row.device}
      <li>
        <div class="head">
          <strong><bdi>{d?.name ?? row.share}</bdi></strong>
          {#if d && d.nodes.length > 0}<span class="hint"><bdi>→ {basenames(d)}</bdi></span>{/if}
        </div>
        {#if d}<p class="hint"><bdi>{describe(d)}</bdi></p>{/if}
        {#if row.share !== "" || row.usedBy.length > 0}
          <div class="status">
            {#if row.share !== ""}<span>in containers as <bdi>{row.share}</bdi></span>{/if}
            {#if row.usedBy.length > 0}<span class="hint">used by <bdi>{row.usedBy.join(", ")}</bdi></span>{/if}
          </div>
        {/if}
        {#if row.note !== ""}<p class="hint"><bdi>{row.note}</bdi></p>{/if}
      </li>
    {/each}
  </ul>
{/if}
{#if refused.length > 0}
  <details>
    <summary>{refused.length} can't be used in containers</summary>
    <ul class="devices">
      {#each refused as { device: d } (d.path)}
        <li>
          <strong><bdi>{d.name}</bdi></strong>
          <p class="hint"><bdi>{d.refused}</bdi></p>
        </li>
      {/each}
    </ul>
  </details>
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

  details {
    margin-top: 0.75rem;
  }

  details:first-child {
    margin-top: 0;
  }

  summary {
    cursor: pointer;
  }

  details ul {
    margin-top: 0.5rem;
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
</style>
