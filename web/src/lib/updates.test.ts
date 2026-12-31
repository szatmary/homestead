import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { type UpdatesServiceStatusResponse, UpdatesServiceStatusResponseSchema, UpdateStatusSchema } from "../gen/homestead/v1/public_pb";
import { held } from "../testing/dialog";
import { fixtureTransport, fixtureUpdate } from "../testing/fixtures";
import { createClients } from "./api";
import { UpdatesStore } from "./updates.svelte";

const answer = (state: Parameters<typeof fixtureUpdate>[0]) => create(UpdatesServiceStatusResponseSchema, { status: fixtureUpdate(state) });

let stop = (): void => {};

function started(status: () => UpdatesServiceStatusResponse | Promise<UpdatesServiceStatusResponse>): UpdatesStore {
  const store = new UpdatesStore(createClients(fixtureTransport(undefined, { updates: { status } })).updates);
  stop = store.start();
  return store;
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  stop();
  vi.useRealTimers();
});

describe("UpdatesStore", () => {
  it("asks again and again, until it is stopped", async () => {
    let state: "available" | "running" = "available";
    const status = vi.fn(() => answer(state));
    const store = started(status);
    expect(store.known).toBe(false);
    await vi.advanceTimersByTimeAsync(100);
    expect(store.known).toBe(true);
    expect(store.status?.summary).toBe("v0.2.0 available");
    state = "running";
    await vi.advanceTimersByTimeAsync(6_000);
    expect(store.status?.summary).toBe("v0.2.0 installing");
    stop();
    const asked = status.mock.calls.length;
    await vi.advanceTimersByTimeAsync(60_000);
    expect(status).toHaveBeenCalledTimes(asked);
  });

  // The node that serves the page restarts as it is updated.
  it("keeps what it knew through a failure, and says one that lasts", async () => {
    let fails = false;
    const store = started(() => {
      if (fails) throw new ConnectError("connection refused", Code.Internal);
      return answer("running");
    });
    await vi.advanceTimersByTimeAsync(100);
    fails = true;
    await vi.advanceTimersByTimeAsync(20_000);
    expect(store.status?.summary).toBe("v0.2.0 installing");
    expect(store.error).toBeNull();
    await vi.advanceTimersByTimeAsync(30_000);
    expect(store.status?.summary).toBe("v0.2.0 installing");
    expect(store.error).toBe("connection refused");
    fails = false;
    await vi.advanceTimersByTimeAsync(6_000);
    expect(store.error).toBeNull();
  });

  it("has nothing to say of a leader whose release has no updates", async () => {
    const store = started(() => {
      throw new ConnectError("not found", Code.Unimplemented);
    });
    await vi.advanceTimersByTimeAsync(60_000);
    expect(store.known).toBe(true);
    expect(store.status).toBeUndefined();
    expect(store.error).toBeNull();
  });

  it("takes the answer of a Start over a Status asked before it", async () => {
    const slow = held<UpdatesServiceStatusResponse>();
    const store = started(() => slow.promise);
    await vi.advanceTimersByTimeAsync(100);
    store.take(create(UpdateStatusSchema, { summary: "v0.2.0 installing" }));
    slow.resolve(answer("available"));
    await vi.advanceTimersByTimeAsync(100);
    expect(store.status?.summary).toBe("v0.2.0 installing");
  });
});
