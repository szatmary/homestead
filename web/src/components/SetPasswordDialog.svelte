<!-- Sets the first admin password of a cluster that has none (public.proto,
     SetupService.Complete with no code), then logs in with it, so the page
     carries on where it was. -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import type { AuthService, SetupService } from "../gen/homestead/v1/public_pb";
  import { Call, staleOn } from "../lib/call.svelte";
  import { SET_FIRST_PASSWORD } from "../lib/outcomes";
  import { newPasswordProblem } from "../lib/rules";
  import CallDialog from "./CallDialog.svelte";

  let {
    setup,
    auth,
    onclose,
    onset,
    onstale,
  }: {
    setup: Client<typeof SetupService>;
    auth: Client<typeof AuthService>;
    onclose: () => void;
    onset: () => void;
    onstale: () => void;
  } = $props();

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
    // FailedPrecondition: a password was set first, in another tab or on
    // another device.
    void call.run(
      () =>
        staleOn(Code.FailedPrecondition, async () => {
          await setup.complete({ code: "", password });
          await auth.login({ password });
        }),
      (answer) => {
        frame.close();
        if (answer === "stale") onstale();
        else onset();
      },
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
