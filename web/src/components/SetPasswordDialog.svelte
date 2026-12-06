<!-- Sets the first admin password of a cluster that has none (public.proto,
     SetupService.Complete with no code). It does not log in: once a password
     is set, the page's calls need a session, so the page goes to Login
     (FirstPassword), saying whether this password is the one set. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { SetupService } from "../gen/homestead/v1/public_pb";
  import { Call, type FirstPassword } from "../lib/call.svelte";
  import { SET_FIRST_PASSWORD } from "../lib/outcomes";
  import { newPasswordProblem } from "../lib/rules";
  import CallDialog from "./CallDialog.svelte";

  let {
    setup,
    firstPassword,
    onclose,
  }: { setup: Client<typeof SetupService>; firstPassword: FirstPassword; onclose: () => void } = $props();

  const uid = $props.id();
  const call = new Call(SET_FIRST_PASSWORD);
  let frame: ReturnType<typeof CallDialog>;
  let password = $state("");
  let again = $state("");

  function submit(event: SubmitEvent): void {
    event.preventDefault();
    const problem = newPasswordProblem(password, again);
    if (problem !== null) {
      call.error = problem;
      return;
    }
    // Once the call answers, the page goes to Login, which takes this dialog
    // away; a failure that leaves the cluster open stays here, to show.
    void call.run(
      () => firstPassword.set(() => setup.complete({ code: "", password })),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Set password{/snippet}

  <p>Until a password is set, anyone who can reach this page can manage the cluster.</p>
  <form id="{uid}-form" onsubmit={submit} novalidate>
    <label for="{uid}-password">New password</label>
    <input id="{uid}-password" type="password" bind:value={password} autocomplete="new-password" />
    <p class="hint">At least 8 characters.</p>
    <label for="{uid}-again">New password, again</label>
    <input id="{uid}-again" type="password" bind:value={again} autocomplete="new-password" />
  </form>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="submit" form="{uid}-form" class="primary" disabled={call.running}>
      {call.running ? "Setting the password…" : "Set password"}
    </button>
  {/snippet}
</CallDialog>
