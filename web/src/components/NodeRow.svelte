<!-- One APPROVED node in the node list: its state, name and role, then its
     live usage with a CPU sparkline, or when it was last heard from. -->
<script lang="ts">
  import { bytes, fullestDisk, gpu, offline, percent, role, version } from "../lib/format";
  import { nodeHref } from "../lib/route";
  import type { HeldNode, Usage } from "../lib/state.svelte";
  import Sparkline from "./Sparkline.svelte";

  // The row's sparkline shows the last ten minutes of samples.
  const ROW_SAMPLES = 120;

  let { node, history }: { node: HeldNode; history: readonly Usage[] } = $props();

  const cpu = $derived(history.slice(-ROW_SAMPLES).map((s) => s.cpuPercent));
  const built = $derived(version(node.version));
  const troubled = $derived(node.missingDataKey || node.skewed);
</script>

<a class="row" href={nodeHref(node.id)}>
  <span
    class="dot"
    class:online={node.connected && !troubled}
    class:troubled={node.connected && troubled}
    role="img"
    aria-label={node.connected ? "online" : "offline"}
  ></span>
  <span class="name"><bdi>{node.name}</bdi></span>
  <span class="role">{role(node)}</span>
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
  {#if node.missingDataKey}<span class="flag">missing the data key</span>{/if}
  {#if node.skewed}<span class="flag">clock skewed</span>{/if}
</a>

<style>
  .row {
    display: grid;
    grid-template-columns: 1rem minmax(6rem, 10rem) 5rem 8rem 1fr 7rem;
    align-items: center;
    gap: 0.25rem 0.75rem;
    padding: 0.6rem 0.75rem;
    color: inherit;
    text-decoration: none;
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
  }

  .role,
  .version,
  .offline {
    color: var(--muted);
  }

  .offline {
    grid-column: 5 / -1;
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

    .version,
    .usage,
    .trend,
    .offline {
      grid-column: 2 / -1;
    }
  }
</style>
