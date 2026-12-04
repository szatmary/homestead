// One call that a dialog or a form makes: whether it is in flight, and the
// words for why it failed. While a call is in flight its screen holds still:
// the buttons that would send another are disabled, and a dialog cannot be
// dismissed (CallDialog), so the outcome is always shown.

import { Code, ConnectError } from "@connectrpc/connect";
import { errorText, type Meanings } from "./outcomes";

// The answer of send, or "stale" when it fails with code: a code that means
// the screen no longer matches the server's state, so the page asks
// SetupService.Status again instead of showing an error.
export async function staleOn<T>(code: Code, send: () => Promise<T>): Promise<T | "stale"> {
  try {
    return await send();
  } catch (err) {
    if (ConnectError.from(err).code === code) return "stale";
    throw err;
  }
}

export class Call {
  running = $state(false);
  // Why the last call failed, or why a check made before sending refused it.
  error = $state<string | null>(null);

  readonly #meanings: Meanings;

  // meanings: what the call's codes mean, from its table in public.proto.
  constructor(meanings: Meanings = {}) {
    this.#meanings = meanings;
  }

  // Sends the call, then hands its answer to answered once running is false
  // again; a failure becomes error instead. Only one call is in flight at a
  // time: the screen disables whatever would send a second.
  async run<T>(send: () => Promise<T>, answered: (answer: T) => void): Promise<void> {
    if (this.running) throw new Error("Call.run: a call is already in flight");
    this.running = true;
    this.error = null;
    let answer: T;
    try {
      answer = await send();
    } catch (err) {
      this.error = errorText(err, this.#meanings);
      return;
    } finally {
      this.running = false;
    }
    answered(answer);
  }
}
