// The store the Frame reads for containers: every container and how each
// node runs it, kept current by WorkloadsService.Watch, which sends the
// whole view with each message.

import type { Client } from "@connectrpc/connect";
import type {
  WorkloadsService,
  WorkloadsServiceWatchResponse,
  WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { required } from "./api";
import { WatchLoop } from "./watch";

export class WorkloadsStore {
  // The latest view; undefined until the first message arrives, and kept
  // while the stream is down.
  view = $state.raw<WorkloadsView | undefined>(undefined);
  // The stream is open and a view has arrived on it.
  live = $state.raw(false);
  // Why the stream last failed; cleared by the next view.
  error = $state.raw<string | undefined>(undefined);

  readonly #loop: WatchLoop<WorkloadsServiceWatchResponse>;

  constructor(client: Client<typeof WorkloadsService>) {
    this.#loop = new WatchLoop("WorkloadsStore", " of containers", {
      open: (signal) => client.watch({}, { signal }),
      apply: (response) => {
        this.view = required(response.view, "the view in a Watch message");
        this.live = true;
        this.error = undefined;
      },
      closed: () => (this.live = false),
      failed: (text) => (this.error = text),
    });
  }

  // Watches until stop, calling Watch again RECONNECT_DELAY_MS after each
  // stream ends or fails, except after Unauthenticated, which needs a login.
  start(): void {
    this.#loop.start();
  }

  // Ends the stream and any wait to reconnect.
  stop(): void {
    this.#loop.stop();
  }
}
