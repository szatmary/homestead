import { create } from "@bufbuild/protobuf";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  AuthService,
  ClusterSnapshotSchema,
  NodesService,
  NodesServiceWatchResponseSchema,
  SetupService,
  TokenService,
} from "../gen/homestead/v1/public_pb";
import { createClients, required, UNARY_TIMEOUT_MS } from "./api";

function clientsWith(fail: Code) {
  return createClients(
    createRouterTransport(({ service }) => {
      service(SetupService, { status: () => ({ needed: true }) });
      service(TokenService, {
        list: () => {
          throw new ConnectError("no valid session", fail);
        },
      });
      service(NodesService, {
        async *watch() {
          yield create(NodesServiceWatchResponseSchema, {
            event: { case: "snapshot", value: create(ClusterSnapshotSchema) },
          });
          throw new ConnectError("the session ended", fail);
        },
      });
    }),
  );
}

async function drain(stream: AsyncIterable<unknown>): Promise<void> {
  for await (const _ of stream);
}

describe("createClients", () => {
  it("calls the services through the transport it is given", async () => {
    const clients = clientsWith(Code.Unauthenticated);
    expect((await clients.setup.status({})).needed).toBe(true);
  });

  it("tells its listeners when a unary call is Unauthenticated, and still fails the call", async () => {
    const clients = clientsWith(Code.Unauthenticated);
    const listener = vi.fn();
    clients.onUnauthenticated(listener);
    await expect(clients.tokens.list({})).rejects.toMatchObject({ code: Code.Unauthenticated });
    expect(listener).toHaveBeenCalledTimes(1);
  });

  it("tells its listeners when a stream fails Unauthenticated after its first message", async () => {
    const clients = clientsWith(Code.Unauthenticated);
    const listener = vi.fn();
    clients.onUnauthenticated(listener);
    let received = 0;
    await expect(
      (async () => {
        for await (const _ of clients.nodes.watch({})) received++;
      })(),
    ).rejects.toMatchObject({ code: Code.Unauthenticated });
    expect(received).toBe(1);
    expect(listener).toHaveBeenCalledTimes(1);
  });

  it("does not tell them about any other code", async () => {
    const clients = clientsWith(Code.PermissionDenied);
    const listener = vi.fn();
    clients.onUnauthenticated(listener);
    await expect(clients.tokens.list({})).rejects.toMatchObject({ code: Code.PermissionDenied });
    await expect(drain(clients.nodes.watch({}))).rejects.toMatchObject({ code: Code.PermissionDenied });
    expect(listener).not.toHaveBeenCalled();
  });

  it("stops telling a listener once it unsubscribes", async () => {
    const clients = clientsWith(Code.Unauthenticated);
    const listener = vi.fn();
    const stop = clients.onUnauthenticated(listener);
    stop();
    await expect(clients.tokens.list({})).rejects.toMatchObject({ code: Code.Unauthenticated });
    expect(listener).not.toHaveBeenCalled();
  });
});

describe("required", () => {
  it("returns a value that is set", () => {
    expect(required(3, "x")).toBe(3);
  });

  it("names the field the server left unset", () => {
    expect(() => required(undefined, "TokenServiceCreateResponse.token")).toThrow(
      "The server broke the API's contract: it left TokenServiceCreateResponse.token unset.",
    );
  });
});

// Resolves once signal aborts: a call whose handler waits on it never
// answers.
function untilAborted(signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => signal.addEventListener("abort", () => resolve(), { once: true }));
}

// The code a call ended with, or "answered"; and whether it has ended yet.
function outcomeOf(call: Promise<unknown>): { ended: () => boolean; code: Promise<Code | "answered"> } {
  let ended = false;
  const code = call.then(
    () => "answered" as const,
    (err: unknown) => ConnectError.from(err).code,
  );
  void code.finally(() => (ended = true));
  return { ended: () => ended, code };
}

describe("the time a call may take", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("fails a unary call that has not answered in UNARY_TIMEOUT_MS DeadlineExceeded", async () => {
    vi.useFakeTimers();
    const clients = createClients(
      createRouterTransport(({ service }) => {
        service(AuthService, { logout: async (_req, ctx) => (await untilAborted(ctx.signal), {}) });
      }),
    );
    const logout = outcomeOf(clients.auth.logout({}));
    await vi.advanceTimersByTimeAsync(UNARY_TIMEOUT_MS - 1);
    expect(logout.ended()).toBe(false);
    await vi.advanceTimersByTimeAsync(1);
    expect(await logout.code).toBe(Code.DeadlineExceeded);
  });

  it("lets Watch, a stream, last as long as the page keeps it", async () => {
    vi.useFakeTimers();
    const clients = createClients(
      createRouterTransport(({ service }) => {
        service(NodesService, {
          async *watch(_req, ctx) {
            yield create(NodesServiceWatchResponseSchema, {
              event: { case: "snapshot", value: create(ClusterSnapshotSchema) },
            });
            await untilAborted(ctx.signal);
          },
        });
      }),
    );
    const stop = new AbortController();
    const messages = clients.nodes.watch({}, { signal: stop.signal })[Symbol.asyncIterator]();
    await messages.next();
    const next = outcomeOf(messages.next());
    await vi.advanceTimersByTimeAsync(10 * UNARY_TIMEOUT_MS);
    expect(next.ended()).toBe(false);
    stop.abort();
    expect(await next.code).toBe(Code.Canceled);
  });
});
