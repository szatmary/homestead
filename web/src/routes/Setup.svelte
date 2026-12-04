<!-- The setup form: the setup code that `homestead init` or `homestead
     reset-password` printed, and the new admin password (spec §15, "Setup
     and login"). It does not log in; completing it leads to Login. -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import type { SetupService } from "../gen/homestead/v1/public_pb";
  import { errorText, type Meanings } from "../lib/api";
  import { newPasswordProblem, setupCodeProblem } from "../lib/rules";

  let { setup, oncomplete }: { setup: Client<typeof SetupService>; oncomplete: () => void } = $props();

  // public.proto: SetupService.Complete's codes.
  const MEANINGS: Meanings = {
    [Code.PermissionDenied]: "Wrong setup code.",
    [Code.FailedPrecondition]:
      "No setup code is waiting to be used. Run homestead reset-password on a leader-eligible node to get one.",
    [Code.InvalidArgument]: "The cluster refused the password.",
  };

  const uid = $props.id();
  let code = $state("");
  let password = $state("");
  let again = $state("");
  let busy = $state(false);
  let error = $state<string | null>(null);

  // The server takes the code in either case; the form shows it as printed.
  function upperCase(event: Event & { currentTarget: HTMLInputElement }): void {
    const input = event.currentTarget;
    const { selectionStart, selectionEnd } = input;
    input.value = input.value.toUpperCase();
    input.setSelectionRange(selectionStart, selectionEnd);
    code = input.value;
  }

  async function submit(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    error = setupCodeProblem(code) ?? newPasswordProblem(password, again);
    if (error !== null) return;
    busy = true;
    try {
      await setup.complete({ code, password });
      oncomplete();
    } catch (err) {
      error = errorText(err, MEANINGS);
    } finally {
      busy = false;
    }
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

    {#if error}<p class="error" role="alert"><bdi>{error}</bdi></p>{/if}
    <div class="actions">
      <button type="submit" class="primary" disabled={busy}>Set the password</button>
    </div>
  </form>
</main>

<style>
  .setup-code {
    font-family: var(--mono);
    letter-spacing: 0.15em;
  }
</style>
