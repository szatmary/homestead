// How updates of Homestead itself stand, as the cluster's leader last said
// (public.proto, UpdatesService.Status), for the screens that show it. It
// asks while such a screen is open, and never has the cluster look for a
// release, which asks GitHub: a person or a job does (Check).

import { Code, ConnectError, type Client } from "@connectrpc/connect";
import type { UpdatesService, UpdateStatus } from "../gen/homestead/v1/public_pb";
import { errorText } from "./outcomes";
import { delay } from "./watch";

const ASK_EVERY_MS = 5_000;

// How long one answer may take: the node that serves the page may be the one
// that restarts.
const ANSWER_MS = 10_000;

// How long no answer goes unsaid, as while a node is updated.
const SILENT_MS = 30_000;

export class UpdatesStore {
  // What the cluster last said; undefined before it did, or when its leader
  // runs a release that has no updates.
  status = $state.raw<UpdateStatus | undefined>(undefined);
  // The cluster has said how they stand, or that it has none.
  known = $state(false);
  // Why there has been no answer for a while.
  error = $state<string | null>(null);

  readonly #updates: Client<typeof UpdatesService>;
  // Counts the answers of Start and Stop: a Status asked for before one is
  // older than it.
  #taken = 0;

  constructor(updates: Client<typeof UpdatesService>) {
    this.#updates = updates;
  }

  // Asks until the function it returns is called.
  start(): () => void {
    const run = new AbortController();
    void this.#askUntil(run.signal);
    return () => run.abort();
  }

  // Takes the answer of a Start or a Stop.
  take(status: UpdateStatus | undefined): void {
    this.#taken++;
    this.#answered(status);
  }

  #answered(status: UpdateStatus | undefined): void {
    this.status = status;
    this.known = true;
    this.error = null;
  }

  async #askUntil(stopped: AbortSignal): Promise<void> {
    let answered = Date.now();
    while (!stopped.aborted) {
      const taken = this.#taken;
      try {
        const { status } = await this.#updates.status({}, { signal: stopped, timeoutMs: ANSWER_MS });
        answered = Date.now();
        if (!stopped.aborted && taken === this.#taken) this.#answered(status);
      } catch (err) {
        if (stopped.aborted) return;
        if (ConnectError.from(err).code === Code.Unimplemented) {
          answered = Date.now();
          this.#answered(undefined);
        } else if (Date.now() - answered >= SILENT_MS) {
          this.error = errorText(err);
        }
      }
      await delay(ASK_EVERY_MS, stopped);
    }
  }
}
