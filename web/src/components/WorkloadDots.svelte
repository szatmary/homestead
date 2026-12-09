<!-- One dot for each node a container runs on, coloured by the container's
     state there. A dot's title names the node and the state. -->
<script lang="ts">
  import type { WorkloadOnNode } from "../gen/homestead/v1/public_pb";
  import { WorkloadState } from "../gen/homestead/v1/records_pb";
  import { workloadStateName } from "../lib/format";

  let { nodes }: { nodes: readonly WorkloadOnNode[] } = $props();
</script>

<span class="dots">
  {#each nodes as on (on.nodeId)}
    {@const label = `${on.nodeName}: ${workloadStateName(on.state)}`}
    <span
      class="dot"
      class:running={on.state === WorkloadState.RUNNING}
      class:starting={on.state === WorkloadState.STARTING || on.state === WorkloadState.BLOCKED}
      class:failed={on.state === WorkloadState.FAILED}
      role="img"
      title={label}
      aria-label={label}
    ></span>
  {/each}
</span>

<style>
  .dots {
    display: inline-flex;
    flex-wrap: wrap;
    gap: 0.25rem;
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
