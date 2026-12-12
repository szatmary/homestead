<!-- Adds a share, or edits one (public.proto, SharesService.Save), which the
     cluster tests before it saves it. The password is never shown: an edit
     leaves it empty, which keeps the share's own, unless it changes the
     computer or the user, which the cluster refuses without the password. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { untrack } from "svelte";
  import type { Share, SharesService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { SHARE_SAVE } from "../lib/outcomes";
  import CallDialog from "./CallDialog.svelte";

  let {
    share,
    shares,
    onclose,
  }: { share: Share | null; shares: Client<typeof SharesService>; onclose: () => void } = $props();

  const uid = $props.id();
  const call = new Call(SHARE_SAVE);
  let frame: ReturnType<typeof CallDialog>;
  // The dialog opens on the share it edits, and the user changes the copy.
  let fields = $state(
    untrack(() => ({
      name: share?.name ?? "",
      machine: share?.machine ?? "",
      share: share?.share ?? "",
      user: share?.user ?? "",
      password: "",
    })),
  );

  // An edit for another computer or user needs the password again.
  const needsPassword = $derived(share !== null && (fields.machine !== share.machine || fields.user !== share.user));

  function submit(event: SubmitEvent): void {
    event.preventDefault();
    void call.run(
      () => shares.save({ id: share?.id ?? "", ...fields }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}
    {#if share}Edit <bdi>{share.name}</bdi>{:else}Add an SMB share{/if}
  {/snippet}

  <form id="{uid}-form" onsubmit={submit} novalidate>
    <label for="{uid}-name">Name</label>
    <input id="{uid}-name" bind:value={fields.name} placeholder="Media" disabled={call.running} />
    <label for="{uid}-machine">Computer name or address</label>
    <input id="{uid}-machine" bind:value={fields.machine} placeholder="nas.local" disabled={call.running} />
    <label for="{uid}-share">Shared folder name</label>
    <input id="{uid}-share" bind:value={fields.share} placeholder="media" disabled={call.running} />
    <label for="{uid}-user">User</label>
    <input id="{uid}-user" bind:value={fields.user} autocomplete="off" disabled={call.running} />
    <label for="{uid}-password">Password</label>
    <input
      id="{uid}-password"
      type="password"
      bind:value={fields.password}
      autocomplete="new-password"
      aria-describedby={share ? `${uid}-password-hint` : undefined}
      disabled={call.running}
    />
    {#if share}<p class="hint" id="{uid}-password-hint">{needsPassword ? "Password needed" : "Empty keeps it"}</p>{/if}
  </form>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="submit" form="{uid}-form" class="primary" disabled={call.running}>
      {call.running ? "Testing…" : "Save"}
    </button>
  {/snippet}
</CallDialog>
