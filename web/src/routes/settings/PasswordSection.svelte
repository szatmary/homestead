<!-- Changes the admin password (public.proto, AuthService.ChangePassword).
     Success ends every session, this one too, so the page goes to Login and
     says why. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { AuthService } from "../../gen/homestead/v1/public_pb";
  import { Call, type Session } from "../../lib/call.svelte";
  import { CHANGE_PASSWORD } from "../../lib/outcomes";
  import { newPasswordProblem } from "../../lib/rules";

  let { auth, session }: { auth: Client<typeof AuthService>; session: Session } = $props();

  const uid = $props.id();
  const call = new Call(CHANGE_PASSWORD);
  let current = $state("");
  let next = $state("");
  let again = $state("");

  function submit(event: SubmitEvent): void {
    event.preventDefault();
    const problem = newPasswordProblem(next, again);
    if (problem !== null) {
      call.error = problem;
      return;
    }
    // App shows Login once the session ends (Session.end).
    void call.run(
      () =>
        session.end("The password was changed, which ended every session. Log in with the new password.", () =>
          auth.changePassword({ oldPassword: current, newPassword: next }),
        ),
      () => {},
    );
  }
</script>

<section class="page-section" aria-labelledby="{uid}-title">
  <h2 id="{uid}-title">Change the password</h2>
  <p class="hint">Changing it ends every session, this one too.</p>
  <form onsubmit={submit} novalidate>
    <label for="{uid}-current">Current password</label>
    <input id="{uid}-current" type="password" bind:value={current} autocomplete="current-password" />
    <label for="{uid}-new">New password</label>
    <input id="{uid}-new" type="password" bind:value={next} autocomplete="new-password" />
    <label for="{uid}-again">New password, again</label>
    <input id="{uid}-again" type="password" bind:value={again} autocomplete="new-password" />
    {#if call.error}<p class="error" role="alert"><bdi>{call.error}</bdi></p>{/if}
    <button type="submit" class="primary" disabled={call.running || session.ending}>
      {call.running ? "Changing the password…" : "Change the password"}
    </button>
  </form>
</section>
