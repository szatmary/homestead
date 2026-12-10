// The loop that the page's stores share: keep one server-streaming Watch
// open until stopped, and open it again when it ends or fails.

import { Code, ConnectError } from "@connectrpc/connect";
import { errorText } from "./outcomes";

export const RECONNECT_DELAY_MS = 2_000;

// What a store gives its WatchLoop.
export interface WatchSink<R> {
  // Opens the stream, which ends when signal does.
  open(signal: AbortSignal): AsyncIterable<R>;
  // Takes one message; first says it is the stream's first. Throws for a
  // message that breaks the API's contract, which ends the stream. signal
  // ends with this stream, for the calls the message starts.
  apply(response: R, first: boolean, signal: AbortSignal): void;
  // The stream ended or failed, or the loop was stopped.
  closed(): void;
  // The stream failed, with the text to show; not called for a stop.
  failed(text: string): void;
}

// Watches until stop, opening the stream again RECONNECT_DELAY_MS after each
// ends or fails, except after Unauthenticated, which needs a login.
export class WatchLoop<R> {
  readonly #name: string;
  readonly #what: string;
  readonly #sink: WatchSink<R>;
  #run: AbortController | null = null;

  // name is the store's, for errors; what says what the live updates are of,
  // in "Live updates<what> stopped: ...".
  constructor(name: string, what: string, sink: WatchSink<R>) {
    this.#name = name;
    this.#what = what;
    this.#sink = sink;
  }

  start(): void {
    if (this.#run !== null) throw new Error(`${this.#name}.start: the store is already watching`);
    const run = new AbortController();
    this.#run = run;
    void this.#watchUntilStopped(run.signal);
  }

  // Ends the stream, whatever its message started, and any wait to reconnect.
  stop(): void {
    this.#run?.abort();
    this.#run = null;
    this.#sink.closed();
  }

  async #watchUntilStopped(stopped: AbortSignal): Promise<void> {
    while (!stopped.aborted) {
      await this.#watchOnce(stopped);
      await delay(RECONNECT_DELAY_MS, stopped);
    }
  }

  async #watchOnce(stopped: AbortSignal): Promise<void> {
    const connection = new AbortController();
    const signal = AbortSignal.any([stopped, connection.signal]);
    try {
      let first = true;
      for await (const response of this.#sink.open(signal)) {
        this.#sink.apply(response, first, signal);
        first = false;
      }
    } catch (err) {
      if (stopped.aborted) return;
      if (ConnectError.from(err).code === Code.Unauthenticated) this.stop();
      this.#sink.failed(`Live updates${this.#what} stopped: ${errorText(err)}`);
    } finally {
      // Ends the stream when a message broke the contract, and whatever its
      // messages started, in every case.
      connection.abort();
      this.#sink.closed();
    }
  }
}

// Resolves after ms, or as soon as stopped is aborted, which it may already be.
function delay(ms: number, stopped: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (stopped.aborted) {
      resolve();
      return;
    }
    const cancel = (): void => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      stopped.removeEventListener("abort", cancel);
      resolve();
    }, ms);
    stopped.addEventListener("abort", cancel, { once: true });
  });
}
