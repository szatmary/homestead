<!-- One APPROVED node on the Nodes page, on one line, in the columns of
     Nodes' header: its state, name, role and version; its disk encryption
     and Store CA box side by side; then its live usage, one figure a column,
     or when it was last heard from. Under the line, one sentence for each
     thing that needs the owner, starting under the disk encryption, so that
     the warning about the CA sits under the cells it is about. Only the name
     is a link: the box beside it must not follow it.

     Each cell carries its own label ("CPU:"), hidden while the header row
     names the columns, and shown when the list is too narrow for them
     (under 60rem), where the row wraps onto several lines. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import {
    bytes,
    CA_ON_PLAIN_DISK_DETAIL,
    CA_ON_PLAIN_DISK_WARNING,
    caOnPlainDisk,
    diskWords,
    fullestDisk,
    gpu,
    MISSING_DATA_KEY_WARNING,
    offline,
    percent,
    role,
    SKEWED_WARNING,
    version,
  } from "../lib/format";
  import { nodeHref } from "../lib/route";
  import type { HeldNode, Usage } from "../lib/state.svelte";
  import Sparkline from "./Sparkline.svelte";
  import StoreCaBox from "./StoreCaBox.svelte";

  // The row's sparkline shows the last ten minutes of samples.
  const ROW_SAMPLES = 120;

  let {
    node,
    nodes,
    history,
  }: { node: HeldNode; nodes: Client<typeof NodesService>; history: readonly Usage[] } = $props();

  const uid = $props.id();

  const cpu = $derived(history.slice(-ROW_SAMPLES).map((s) => s.cpuPercent));
  const built = $derived(version(node.version));
  const troubled = $derived(node.missingDataKey || node.skewed);
  const plainCa = $derived(caOnPlainDisk(node));
</script>

<div class="row">
  <span
    class="dot"
    class:online={node.connected && !troubled}
    class:troubled={node.connected && troubled}
    role="img"
    aria-label={node.connected ? "online" : "offline"}
  ></span>
  <a class="name" id="{uid}-name" href={nodeHref(node.id)}><bdi>{node.name}</bdi></a>
  <span class="facts">
    <span class="role">{role(node)}</span>
    <span class="version"><span class="cell-label">Homestead</span> <span title={built.title}>{built.text}</span></span>
    <span class="encryption" class:warn={plainCa}>
      <span class="cell-label">Disk encryption:</span>
      <span
        class="value"
        title={node.diskEncryptionReason === "" ? undefined : node.diskEncryptionReason}
        >{diskWords(node.diskEncryption)}</span
      >
    </span>
  </span>
  <span class="store-ca">
    {#if node.state === NodeState.APPROVED}
      <StoreCaBox
        id="{uid}-store-ca"
        {node}
        {nodes}
        describedby={plainCa ? `${uid}-name ${uid}-ca-warning` : `${uid}-name`}
      />
      <!-- Beside the box, not around it (StoreCaBox). -->
      <label class="cell-label" for="{uid}-store-ca">Store CA</label>
    {/if}
  </span>
  {#if !node.connected}
    {@const since = offline(node.lastHeard)}
    <span class="instead" title={since.title}>{since.text}</span>
  {:else if node.usage}
    <span class="usage">
      <span><span class="cell-label">CPU:</span> {percent(node.usage.cpuPercent)}</span>
      <span class="trend"><Sparkline values={cpu} label="CPU over the last 10 minutes" /></span>
      <span>
        <span class="cell-label">Memory:</span> {bytes(node.usage.memUsedBytes)} of {bytes(node.facts.memTotalBytes)}
      </span>
      <span title="the fullest of its disks"><span class="cell-label">Disk use:</span> {fullestDisk(node.usage.disks)}</span>
      <span><span class="cell-label">GPU:</span> {gpu(node.usage.gpu)}</span>
    </span>
  {:else}
    <span class="instead">no usage reported yet</span>
  {/if}
  {#if plainCa}
    <p class="warning detail" id="{uid}-ca-warning" title={CA_ON_PLAIN_DISK_DETAIL}>
      <span aria-hidden="true">⚠</span>
      {CA_ON_PLAIN_DISK_WARNING}
    </p>
  {/if}
  {#if node.missingDataKey}<p class="warning"><span aria-hidden="true">⚠</span> {MISSING_DATA_KEY_WARNING}</p>{/if}
  {#if node.skewed}<p class="warning"><span aria-hidden="true">⚠</span> {SKEWED_WARNING}</p>{/if}
</div>

<style>
  .row {
    display: grid;
    grid-template-columns: var(--node-columns);
    align-items: center;
    gap: 0.25rem var(--node-gap);
    padding: 0.6rem 0.75rem;
    border-radius: var(--radius);
    font-variant-numeric: tabular-nums;
  }

  .row:hover {
    background: var(--hover);
  }

  .dot {
    width: 0.65rem;
    height: 0.65rem;
    box-sizing: border-box;
    border-radius: 50%;
    border: 2px solid var(--muted);
  }

  .dot.online {
    background: var(--ok);
    border-color: var(--ok);
  }

  .dot.troubled {
    background: var(--warn);
    border-color: var(--warn);
  }

  .name {
    font-weight: 600;
    overflow-wrap: anywhere;
    color: inherit;
    text-decoration: none;
  }

  .name:hover {
    text-decoration: underline;
  }

  /* On a wide list, the cells inside these sit in the row's own columns. */
  .facts,
  .usage {
    display: contents;
  }

  .role,
  .version,
  .encryption,
  .instead {
    color: var(--muted);
  }

  .version {
    font-size: 0.875rem;
  }

  .encryption.warn {
    color: var(--warn-text);
  }

  /* Read out with the value, unlike the warnings' ⚠: here it is the one
     sign besides the colour. */
  .encryption.warn .value::before {
    content: "⚠ ";
  }

  /* When it was last heard from, or that it has no usage yet: in place of
     the usage columns. */
  .instead {
    grid-column: 7 / -1;
  }

  /* A warning with more in its tooltip. */
  .detail {
    cursor: help;
  }

  .warning {
    grid-column: 5 / -1;
    margin: 0;
    font-size: 0.875rem;
    color: var(--warn-text);
  }

  /* Hidden, but read by a screen reader, while the header names the column:
     App's .visually-hidden, which the narrow list below undoes. */
  .cell-label {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip-path: inset(50%);
    white-space: nowrap;
  }

  /* The box's aria-label names it already: shown only on a narrow list. */
  label.cell-label {
    display: none;
    margin: 0;
    font-weight: normal;
  }

  @container nodes (max-width: 60rem) {
    .row {
      grid-template-columns: 0.75rem 1fr auto;
    }

    .store-ca {
      grid-row: 1;
      grid-column: 3;
      display: flex;
      align-items: center;
      gap: 0.35rem;
    }

    .facts,
    .usage {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.15rem 1rem;
    }

    .facts,
    .usage,
    .instead,
    .warning {
      grid-column: 2 / -1;
    }

    .trend {
      width: 4rem;
    }

    /* The warnings stay under the line with the box and the encryption. */
    .usage,
    .instead {
      order: 1;
    }

    label.cell-label {
      display: inline;
    }

    .cell-label {
      position: static;
      width: auto;
      height: auto;
      overflow: visible;
      clip-path: none;
      white-space: normal;
      color: var(--muted);
    }
  }
</style>
