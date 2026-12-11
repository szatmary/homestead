<!-- The page. It decides which screen shows, in one place: Setup while
     SetupService.Status says setup is needed; Login once any call is
     Unauthenticated; otherwise the Frame, under a red banner while no admin
     password is set. A screen that finds the server's state has moved on
     asks for Status again (check). -->
<script lang="ts">
  import { Code } from "@connectrpc/connect";
  import { onDestroy, onMount } from "svelte";
  import Frame from "./components/Frame.svelte";
  import type { Clients } from "./lib/api";
  import { staleOn, type FirstPassword, type Session } from "./lib/call.svelte";
  import { errorText } from "./lib/outcomes";
  import { ClusterStore } from "./lib/state.svelte";
  import { WorkloadsStore } from "./lib/workloads.svelte";
  import Login from "./routes/Login.svelte";
  import Setup from "./routes/Setup.svelte";

  let { clients }: { clients: Clients } = $props();

  type Screen =
    | { name: "checking" }
    | { name: "unreachable"; error: string }
    | { name: "setup" }
    | { name: "login"; note: string | null }
    // open: no admin password is set, so no call needs a session.
    | { name: "frame"; store: ClusterStore; workloads: WorkloadsStore; open: boolean };
  type FrameScreen = Extract<Screen, { name: "frame" }>;

  // Login's note once a password is set, from any screen of this page that
  // set it.
  const PASSWORD_SET = "The password is set. Log in with it.";
  // Login's note once the first password is set, but not by this page.
  const SET_ELSEWHERE =
    "A password was set elsewhere first. If it wasn't yours, run homestead reset-password on a node: it prints a setup code to set a new one.";

  let screen = $state.raw<Screen>({ name: "checking" });
  // The one call that ends the session, while it is in flight (session.end),
  // which is at most UNARY_TIMEOUT_MS (api.ts): the Frame whose session it
  // ends, and the note for Login.
  let ending = $state.raw<{ frame: FrameScreen; note: string } | null>(null);
  // The call that sets the first password, while it is in flight
  // (firstPassword.set): the open Frame it was sent from, and whether a call
  // came back Unauthenticated meanwhile, which means a password is set, by
  // that call or elsewhere.
  let settingFirst: { frame: FrameScreen; passwordSet: boolean } | null = null;
  // Calls that answer after the page is gone change nothing: above all, they
  // start no store, which nothing would stop.
  let destroyed = false;

  async function check(): Promise<void> {
    screen = { name: "checking" };
    let status: { needed: boolean; passwordSet: boolean };
    try {
      status = await clients.setup.status({});
    } catch (err) {
      if (!destroyed) screen = { name: "unreachable", error: errorText(err) };
      return;
    }
    if (destroyed) return;
    if (status.needed) screen = { name: "setup" };
    else showFrame(!status.passwordSet);
  }

  // The Frame reads the Watch stores, which also prove the session: Watch
  // is Unauthenticated without one, and that leads to Login.
  function showFrame(open: boolean): void {
    if (destroyed) return;
    const store = new ClusterStore(clients.nodes);
    const workloads = new WorkloadsStore(clients.workloads);
    store.start();
    workloads.start();
    screen = { name: "frame", store, workloads, open };
  }

  function stopStores(frame: FrameScreen): void {
    frame.store.stop();
    frame.workloads.stop();
  }

  function showLogin(note: string | null): void {
    if (screen.name === "frame") stopStores(screen);
    screen = { name: "login", note };
  }

  // The session, as the Frame's screens end it. end sends send, a call that
  // ends the session, and once it answers shows Login with note, if the Frame
  // whose session it ended still shows. Watch ends Unauthenticated as soon
  // as the session ends, which can be before send answers: Login then shows
  // note too (onUnauthenticated). The answer comes back here, not to the
  // screen that asked, which the session's end may have taken away. One such
  // call is in flight at a time, page-wide: the screens disable what would
  // send another, so a second is the page's own bug, and end throws.
  const session: Session = {
    get ending() {
      return ending !== null;
    },
    async end(note, send) {
      const frame = screen;
      if (frame.name !== "frame") throw new Error("Session.end: no Frame shows, so there is no session to end");
      if (ending !== null) {
        throw new Error("Session.end: a call that ends the session is in flight already, so the page disables what would send another");
      }
      ending = { frame, note };
      try {
        await send();
      } finally {
        ending = null;
      }
      if (screen === frame) showLogin(note);
    },
  };

  // The first password, as the open Frame's dialog sets it. The answer of
  // its call says whose password is set: this page's, or, on
  // FailedPrecondition, one set elsewhere first. A call that fails
  // otherwise, once a password is set meanwhile, did not set it either. One
  // such call is in flight at a time: the dialog disables what would send
  // another, so a second is the page's own bug, and set throws.
  const firstPassword: FirstPassword = {
    async set(send) {
      const frame = screen;
      if (frame.name !== "frame" || !frame.open) {
        throw new Error("FirstPassword.set: no open Frame shows, so the cluster has a password already");
      }
      if (settingFirst !== null) {
        throw new Error("FirstPassword.set: a call that sets the first password is in flight already, so the page disables what would send another");
      }
      const setting = { frame, passwordSet: false };
      settingFirst = setting;
      let answer: unknown;
      try {
        answer = await staleOn(Code.FailedPrecondition, send);
      } catch (err) {
        if (setting.passwordSet && screen === frame) showLogin(SET_ELSEWHERE);
        throw err;
      } finally {
        settingFirst = null;
      }
      if (screen === frame) showLogin(answer === "stale" ? SET_ELSEWHERE : PASSWORD_SET);
    },
  };

  onMount(() => {
    void check();
    // Only the Frame's calls need a session, so only they can lead to Login.
    // On an open Frame, that means a password is set now: Watch, which
    // started with no session, ends Unauthenticated as soon as one is. While
    // this page's call to set one is in flight, its answer says whose it is
    // (firstPassword.set), even when Watch ends first; otherwise it was set
    // elsewhere. On a Frame with a password, this Frame's session ended: by
    // the call of session.end's in flight for it, whose note Login shows, or
    // on its own, which needs none.
    return clients.onUnauthenticated(() => {
      if (screen.name !== "frame") return;
      if (!screen.open) showLogin(ending?.frame === screen ? ending.note : null);
      else if (settingFirst?.frame === screen) settingFirst.passwordSet = true;
      else showLogin(SET_ELSEWHERE);
    });
  });

  onDestroy(() => {
    destroyed = true;
    if (screen.name === "frame") stopStores(screen);
  });

  function message(error: unknown): string {
    return error instanceof Error ? error.message : String(error);
  }
</script>

<svelte:boundary>
  {#if screen.name === "checking"}
    <main class="card"><p>Connecting to Homestead…</p></main>
  {:else if screen.name === "unreachable"}
    <main class="card">
      <h1>Homestead cannot be reached</h1>
      <p class="error" role="alert"><bdi>{screen.error}</bdi></p>
      <button type="button" class="primary" onclick={check}>Try again</button>
    </main>
  {:else if screen.name === "setup"}
    <Setup
      setup={clients.setup}
      oncomplete={() => showLogin(PASSWORD_SET)}
      onstale={() => void check()}
    />
  {:else if screen.name === "login"}
    <Login auth={clients.auth} note={screen.note} onloggedin={() => showFrame(false)} onstale={() => void check()} />
  {:else if screen.store.loaded}
    <Frame
      {clients}
      store={screen.store}
      workloads={screen.workloads}
      open={screen.open}
      {firstPassword}
      {session}
    />
  {:else}
    <main class="card">
      <p>Connecting to the cluster…</p>
      {#if screen.store.error}<p class="error" role="alert"><bdi>{screen.store.error}</bdi></p>{/if}
    </main>
  {/if}

  {#snippet failed(error)}
    <main class="card">
      <h1>The page stopped</h1>
      <p class="error" role="alert"><bdi>{message(error)}</bdi></p>
      <button type="button" class="primary" onclick={() => location.reload()}>Reload the page</button>
    </main>
  {/snippet}
</svelte:boundary>

<style>
  :global(:root) {
    --bg: #f4f5f7;
    --surface: #ffffff;
    --text: #1b2028;
    --muted: #5b6472;
    --border: #d6dae1;
    --hover: #eceff4;
    --accent: #2459c4;
    --accent-text: #ffffff;
    --ok: #1e9354;
    --warn: #c98510;
    --warn-text: #845400;
    --warn-bg: #fff4db;
    --bad: #c62f2b;
    --bad-text: #b3261e;
    --radius: 8px;
    --mono: ui-monospace, "SF Mono", Menlo, Consolas, monospace;
    color-scheme: light dark;
  }

  @media (prefers-color-scheme: dark) {
    :global(:root) {
      --bg: #121418;
      --surface: #1b1f25;
      --text: #e6e9ee;
      --muted: #9ba4b2;
      --border: #313843;
      --hover: #252b34;
      --accent: #78a6ff;
      --accent-text: #0c1018;
      --ok: #3fbf74;
      --warn: #e2a63a;
      --warn-text: #f2c46a;
      --warn-bg: #2c2616;
      --bad: #f0625d;
      --bad-text: #ff8c87;
    }
  }

  :global(body) {
    margin: 0;
    background: var(--bg);
    color: var(--text);
    font-family: system-ui, -apple-system, "Segoe UI", sans-serif;
    font-size: 1rem;
    line-height: 1.5;
  }

  :global(a) {
    color: var(--accent);
  }

  :global(code) {
    font-family: var(--mono);
  }

  :global(:focus-visible) {
    outline: 2px solid var(--accent);
    outline-offset: 2px;
  }

  :global(button),
  :global(a.button) {
    display: inline-block;
    font: inherit;
    text-decoration: none;
    padding: 0.4rem 0.9rem;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--surface);
    color: var(--text);
    cursor: pointer;
  }

  :global(button:hover:not(:disabled)),
  :global(a.button:hover) {
    background: var(--hover);
  }

  :global(button:disabled) {
    opacity: 0.6;
    cursor: default;
  }

  :global(button.primary),
  :global(a.button.primary) {
    background: var(--accent);
    border-color: var(--accent);
    color: var(--accent-text);
  }

  :global(button.primary:hover:not(:disabled)),
  :global(a.button.primary:hover) {
    background: var(--accent);
    filter: brightness(1.1);
  }

  :global(button.danger) {
    border-color: var(--bad);
    color: var(--bad-text);
  }

  :global(label) {
    display: block;
    margin: 0.75rem 0 0.25rem;
    font-weight: 600;
  }

  :global(input:not([type="checkbox"], [type="radio"]), select) {
    box-sizing: border-box;
    width: 100%;
    max-width: 24rem;
    font: inherit;
    padding: 0.4rem 0.6rem;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--surface);
    color: var(--text);
  }

  :global(.hint) {
    margin: 0.25rem 0;
    color: var(--muted);
    font-size: 0.875rem;
  }

  /* Text with more in its tooltip: anything with a title that is not a
     control or inside one, where the control's own cursor says more. */
  :global([title]:not(a, button, input, select, textarea, label, a *, button *, label *)) {
    cursor: help;
  }

  :global(.error) {
    color: var(--bad-text);
  }

  :global(.notice) {
    color: var(--muted);
  }

  /* A form on a page sends from the left, under its fields. */
  :global(form > button[type="submit"]) {
    display: block;
    margin-top: 0.75rem;
  }

  /* A section of a page: the node page's and Settings' parts. */
  :global(.page-section) {
    margin-top: 1.5rem;
  }

  :global(.page-section > h2) {
    font-size: 1.125rem;
  }

  /* A bordered surface: the Overview's boxes and the node page's sections. */
  :global(.panel) {
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  :global(.actions) {
    display: flex;
    flex-wrap: wrap;
    justify-content: flex-end;
    gap: 0.5rem;
    margin-top: 1.25rem;
  }

  /* 24rem of content, the width of an input, inside 1.5rem of padding. */
  :global(.card) {
    box-sizing: border-box;
    max-width: 27rem;
    margin: 10vh auto 2rem;
    padding: 1.5rem;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  :global(.card h1) {
    margin-top: 0;
    font-size: 1.5rem;
  }

  :global(.banner) {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.5rem 1rem;
    margin-bottom: 0.75rem;
    padding: 0.75rem 1rem;
    background: var(--warn-bg);
    border: 1px solid var(--warn);
    border-radius: var(--radius);
  }

  :global(.banner p) {
    flex: 1;
    margin: 0;
  }

  :global(dialog) {
    box-sizing: border-box;
    width: min(32rem, calc(100vw - 2rem));
    padding: 1.5rem;
    background: var(--surface);
    color: var(--text);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  :global(dialog h2) {
    margin-top: 0;
  }

  :global(dialog::backdrop) {
    background: rgb(0 0 0 / 0.45);
  }

  :global(.visually-hidden) {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip-path: inset(50%);
    white-space: nowrap;
  }
</style>
