<!-- The nodes a container is on: for each, a dot coloured by the container's
     state there, whose title names the node and the state, the node's name,
     and links to the web pages the container serves there. -->
<script lang="ts">
  import type { WorkloadOnNode } from "../gen/homestead/v1/public_pb";
  import { WorkloadState } from "../gen/homestead/v1/records_pb";
  import { workloadStateName } from "../lib/format";
  import { nodeHref } from "../lib/route";
  import WebLinks from "./WebLinks.svelte";

  let { nodes }: { nodes: readonly WorkloadOnNode[] } = $props();
</script>

<span class="machines">
  {#each nodes as on (on.nodeId)}
    {@const label = `${on.nodeName}: ${workloadStateName(on.state)}`}
    <span class="machine">
      <span
        class="dot"
        class:running={on.state === WorkloadState.RUNNING}
        class:starting={on.state === WorkloadState.STARTING || on.state === WorkloadState.BLOCKED}
        class:failed={on.state === WorkloadState.FAILED}
        role="img"
        title={label}
        aria-label={label}
      ></span>
      <a href={nodeHref(on.nodeId)}><bdi>{on.nodeName}</bdi></a>
      <WebLinks links={on.links} />
    </span>
  {/each}
</span>

<style>
  .machines {
    display: flex;
    flex-wrap: wrap;
    gap: 0.25rem 1rem;
    min-width: 0;
  }

  .machine {
    display: inline-flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.35rem;
    overflow-wrap: anywhere;
  }

  /* Above the row's link: the links, and the dot, for its title. */
  .machine :global(a),
  .dot {
    position: relative;
    z-index: 1;
  }

  .dot {
    width: 0.65rem;
    height: 0.65rem;
    border-radius: 50%;
    border: 2px solid var(--muted);
  }

  .dot.running {
    background: var(--ok);
    border-color: var(--ok);
  }

  .dot.starting {
    background: var(--warn);
    border-color: var(--warn);
  }

  .dot.failed {
    background: var(--bad);
    border-color: var(--bad);
  }
</style>
