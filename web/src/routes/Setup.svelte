<!-- The setup form: the setup code that `homestead init` or `homestead
     reset-password` printed, and the new admin password (spec §15, "Setup
     and login"). It does not log in; completing it leads to Login. -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import type { SetupService } from "../gen/homestead/v1/public_pb";
  import { Call, staleOn } from "../lib/call.svelte";
  import { SETUP_COMPLETE } from "../lib/outcomes";
  import { newPasswordProblem, setupCodeProblem } from "../lib/rules";

  let {
    setup,
    oncomplete,
    onstale,
  }: { setup: Client<typeof SetupService>; oncomplete: () => void; onstale: () => void } = $props();

  const uid = $props.id();
  const call = new Call(SETUP_COMPLETE);
  let code = $state("");
  let password = $state("");
  let again = $state("");

  // The server takes the code in either case; the form shows it as printed.
  function upperCase(event: Event & { currentTarget: HTMLInputElement }): void {
    const input = event.currentTarget;
    const { selectionStart, selectionEnd } = input;
    input.value = input.value.toUpperCase();
    input.setSelectionRange(selectionStart, selectionEnd);
    code = input.value;
  }

  function submit(event: SubmitEvent): void {
    event.preventDefault();
    const problem = setupCodeProblem(code) ?? newPasswordProblem(password, again);
    if (problem !== null) {
      call.error = problem;
      return;
    }
    // FailedPrecondition: no setup code is waiting, as when setup finished in
    // another tab or on another device.
    void call.run(
      () => staleOn(Code.FailedPrecondition, () => setup.complete({ code, password })),
      (answer) => (answer === "stale" ? onstale() : oncomplete()),
    );
  }
</script>

<main class="card">
  <h1>Set up Homestead</h1>
  <p>
    Enter the setup code that <code>homestead init</code> or <code>homestead reset-password</code> printed, and choose
    the admin password.
  </p>
  <form onsubmit={submit} novalidate>
    <label for="{uid}-code">Setup code</label>
    <input
      id="{uid}-code"
      class="setup-code"
      value={code}
      oninput={upperCase}
      autocomplete="one-time-code"
      autocapitalize="characters"
      spellcheck="false"
    />

    <label for="{uid}-password">New password</label>
    <input id="{uid}-password" type="password" bind:value={password} autocomplete="new-password" />
    <p class="hint">At least 8 characters.</p>

    <label for="{uid}-again">New password, again</label>
    <input id="{uid}-again" type="password" bind:value={again} autocomplete="new-password" />

    {#if call.error}<p class="error" role="alert"><bdi>{call.error}</bdi></p>{/if}
    <div class="actions">
      <button type="submit" class="primary" disabled={call.running}>
        {call.running ? "Setting the password…" : "Set the password"}
      </button>
    </div>
  </form>
</main>

<style>
  .setup-code {
    font-family: var(--mono);
    letter-spacing: 0.15em;
  }
</style>
