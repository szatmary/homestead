<!-- Asks before a container gets the newest image its file's tag names, or
     the one it ran before (public.proto, WorkloadsService.UpdateImage and
     GoBack), naming the containers that restart: it, and those on its network.
     It follows the view while it is open: once the change can't work, it says
     why, and greys out its button. The call returns as the download begins;
     the view shows the rest. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { IMAGE_TIMEOUT_MS } from "../lib/api";
  import { Call } from "../lib/call.svelte";
  import { startedWith } from "../lib/definition";
  import { downloading, updateAvailable, versionsText } from "../lib/imageupdates";
  import { CHANGE_IMAGE } from "../lib/outcomes";
  import type { HeldView } from "../lib/workloads.svelte";
  import CallDialog from "./CallDialog.svelte";
  import ImageName from "./ImageName.svelte";

  let {
    to,
    name,
    view,
    workloads,
    onclose,
  }: {
    to: "newest" | "previous"; // the image to run
    name: string; // the container's
    view: HeldView;
    workloads: Client<typeof WorkloadsService>;
    onclose: () => void;
  } = $props();

  const call = new Call(CHANGE_IMAGE);
  let frame: ReturnType<typeof CallDialog>;

  const workload = $derived(view.workloads.find((w) => w.name === name));
  // Why the change can't work now; empty if it can.
  const cannot = $derived.by((): string => {
    if (workload === undefined) return "Removed";
    if (downloading(workload)) return "Downloading";
    if (to === "newest") return updateAvailable(workload) ? "" : "No update now";
    return workload.canGoBack ? "" : "Nothing to go back to";
  });
  const restarting = $derived(
    workload === undefined ? "" : startedWith(view.workloads, [workload]).map((w) => w.name).join(", "),
  );
  const versions = $derived(versionsText(workload?.imageCheck));

  function confirm(): void {
    void call.run<unknown>(
      () => workloads[to === "newest" ? "updateImage" : "goBack"]({ name }, { timeoutMs: IMAGE_TIMEOUT_MS }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}
    {#if to === "newest"}Update <bdi>{name}</bdi>?{:else}Go back to <bdi>{name}</bdi>'s previous image?{/if}
  {/snippet}

  {#if to === "newest" && workload !== undefined}
    <p><ImageName image={workload.fields.image} /></p>
    {#if versions !== ""}<p><bdi>{versions}</bdi></p>{/if}
  {/if}
  <div aria-live="polite">
    {#if cannot !== ""}
      <p>{cannot}</p>
    {:else if workload?.stopped}
      <p>Stays stopped</p>
    {:else}
      <p>Restarts <bdi>{restarting}</bdi> once downloaded</p>
    {/if}
  </div>
  {#if to === "previous" && workload !== undefined}<p>The app's data is not changed back</p>{/if}

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    {#if workload !== undefined}
      <button type="button" class="primary" disabled={call.running || cannot !== ""} onclick={confirm}>
        {#if to === "newest"}{call.running ? "Updating…" : "Update"}{:else}{call.running ? "Going back…" : "Go back"}{/if}
      </button>
    {/if}
  {/snippet}
</CallDialog>
