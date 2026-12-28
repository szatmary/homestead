<!-- Stop, Start and Restart for one container: those that can't work as it
     stands, stopped or not, are greyed out, and why the last one failed is
     below them. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { RUN_WORKLOAD } from "../lib/outcomes";

  let {
    name,
    stopped,
    workloads,
  }: {
    name: string;
    stopped: boolean;
    workloads: Client<typeof WorkloadsService>;
  } = $props();

  const call = new Call(RUN_WORKLOAD);

  // Watch shows what the call did.
  function send(action: "stop" | "start" | "restart"): void {
    void call.run(
      async () => {
        await workloads[action]({ name });
      },
      () => {},
    );
  }
</script>

<button type="button" disabled={call.running || stopped} onclick={() => send("stop")}>Stop</button>
<button type="button" disabled={call.running || !stopped} onclick={() => send("start")}>Start</button>
<button type="button" disabled={call.running || stopped} onclick={() => send("restart")}>Restart</button>
{#if call.error}<p class="error" role="alert"><bdi>{call.error}</bdi></p>{/if}

<style>
  /* On a line of its own, under the row of buttons this is among. */
  p {
    order: 1;
    flex-basis: 100%;
    margin: 0;
    text-align: right;
  }
</style>
