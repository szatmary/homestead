import { create } from "@bufbuild/protobuf";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { describe, expect, it, vi } from "vitest";
import {
  ClusterSnapshotSchema,
  NodesService,
  NodesServiceWatchResponseSchema,
  SetupService,
  TokenService,
} from "../gen/homestead/v1/public_pb";
import { createClients, required } from "./api";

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
