<!-- One APPROVED node in the nodes overview: its state, name, role, disk and
     Store CA box, then its live usage with a CPU sparkline, or when it was
     last heard from. Only the name is a link: the box beside it must not
     follow it. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import { bytes, caOnPlainDisk, diskWords, fullestDisk, gpu, offline, percent, role, version } from "../lib/format";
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
  <span class="role">{role(node)}</span>
  <span class="disk" title={node.diskEncryptionReason === "" ? undefined : node.diskEncryptionReason}>
    {diskWords(node.diskEncryption)}
  </span>
  <span class="store-ca">
    {#if node.state === NodeState.APPROVED}
      <StoreCaBox {node} {nodes} describedby="{uid}-name" />
    {/if}
  </span>
  <span class="version" title={built.title}>{built.text}</span>
  {#if !node.connected}
    {@const since = offline(node.lastHeard)}
    <span class="offline" title={since.title}>{since.text}</span>
  {:else if node.usage}
    <span class="usage">
      <span>CPU {percent(node.usage.cpuPercent)}</span>
      <span>MEM {bytes(node.usage.memUsedBytes)}/{bytes(node.facts.memTotalBytes)}</span>
      <span>DISK {fullestDisk(node.usage.disks)}</span>
      <span>GPU {gpu(node.usage.gpu)}</span>
    </span>
    <span class="trend"><Sparkline values={cpu} label="CPU over the last 10 minutes" /></span>
  {:else}
    <span class="usage">no usage reported yet</span>
  {/if}
  {#if caOnPlainDisk(node)}<span class="flag">CA on an unencrypted disk</span>{/if}
  {#if node.missingDataKey}<span class="flag">missing the data key</span>{/if}
  {#if node.skewed}<span class="flag">clock skewed</span>{/if}
</div>

<style>
  .row {
    display: grid;
    grid-template-columns: var(--node-columns);
    align-items: center;
    gap: 0.25rem 0.75rem;
    padding: 0.6rem 0.75rem;
    border-radius: var(--radius);
  }

  .row:hover {
    background: var(--hover);
  }

  .dot {
    width: 0.65rem;
    height: 0.65rem;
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

  .role,
  .disk,
  .version,
  .offline {
    color: var(--muted);
  }

  .offline {
    grid-column: 7 / -1;
  }

  .usage {
    display: flex;
    flex-wrap: wrap;
    gap: 0.25rem 1rem;
    font-variant-numeric: tabular-nums;
  }

  .version {
    font-size: 0.875rem;
  }

  .flag {
    grid-column: 2 / -1;
    font-size: 0.875rem;
    color: var(--warn-text);
  }

  @media (max-width: 700px) {
    .row {
      grid-template-columns: 1rem 1fr auto;
    }

    .disk {
      grid-column: 2;
    }

    .version,
    .usage,
    .trend,
    .offline {
      grid-column: 2 / -1;
    }
  }
</style>
