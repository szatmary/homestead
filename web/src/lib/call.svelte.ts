// One call that a dialog or a form makes: whether it is in flight, and the
// words for why it failed. While a call is in flight its screen holds still:
// the buttons that would send another are disabled, and a dialog cannot be
// dismissed (CallDialog), so the outcome is always shown, unless the page
// takes the whole screen away, as when the session ends: then the outcome
// changes nothing.

import { Code, ConnectError } from "@connectrpc/connect";
import { onDestroy } from "svelte";
import { errorText, type Meanings } from "./outcomes";

// The answer of send, or "stale" when it fails with code: a code that means
// the screen no longer matches the server's state, so the page asks
// SetupService.Status again, or the editor offers to reload a container,
// instead of showing an error.
export async function staleOn<T>(code: Code, send: () => Promise<T>): Promise<T | "stale"> {
  try {
    return await send();
  } catch (err) {
    if (ConnectError.from(err).code === code) return "stale";
    throw err;
  }
}

// The session, as a screen ends it with a call, as Log out and a password
// change do (App.svelte makes it). One such call is in flight at a time:
// while ending is true, a screen disables what would send another, and end
// throws.
export interface Session {
  // A call that ends the session is in flight.
  readonly ending: boolean;
  // Sends send, a call that ends the session, and shows Login with note once
  // the session ends. It fails as send fails.
  end(note: string, send: () => Promise<unknown>): Promise<void>;
}

// The cluster's first admin password, as the open Frame's dialog sets it
// (App.svelte makes it). Once a password is set, by this page or elsewhere,
// the page goes to Login, saying which.
export interface FirstPassword {
  // Sends send, SetupService.Complete with no code, and shows Login once it
  // answers: saying the password is set, or, on FailedPrecondition, that one
  // was set elsewhere first. It fails as send fails otherwise.
  set(send: () => Promise<unknown>): Promise<void>;
}

export class Call {
  running = $state(false);
  // Why the last call failed, or why a check made before sending refused it.
  error = $state<string | null>(null);
  // The last call's failure, or null.
  failure = $state<ConnectError | null>(null);

  readonly #meanings: Meanings;
  // The component that made the call is gone.
  #destroyed = false;

  // meanings: what the call's codes mean, from its table in public.proto.
  // Made as its component starts, so that it knows when the component goes.
  constructor(meanings: Meanings = {}) {
    this.#meanings = meanings;
    onDestroy(() => {
      this.#destroyed = true;
    });
  }

  // Sends the call, then hands its answer to answered once running is false
  // again; a failure becomes error instead. Only one call is in flight at a
  // time: the screen disables whatever would send a second. An answer or a
  // failure that arrives once the component is gone is dropped: nothing is
  // left to show it, or to act on it.
  async run<T>(send: () => Promise<T>, answered: (answer: T) => void): Promise<void> {
    if (this.running) throw new Error("Call.run: a call is already in flight");
    this.running = true;
    this.error = null;
    this.failure = null;
    let answer: T;
    try {
      answer = await send();
    } catch (err) {
      if (!this.#destroyed) {
        this.failure = ConnectError.from(err);
        this.error = errorText(this.failure, this.#meanings);
      }
      return;
    } finally {
      this.running = false;
    }
    if (!this.#destroyed) answered(answer);
  }
}
