// The page's one connection to the daemon: a client per service of the
// public API (public.proto) the page uses, the signal that a call came back
// Unauthenticated, and how a failed call reads to the user.

import { Code, ConnectError, createClient, type Client, type Transport } from "@connectrpc/connect";
import {
  AuthService,
  ClusterService,
  NodesService,
  SetupService,
  TokenService,
} from "../gen/homestead/v1/public_pb";

export interface Clients {
  setup: Client<typeof SetupService>;
  auth: Client<typeof AuthService>;
  tokens: Client<typeof TokenService>;
  cluster: Client<typeof ClusterService>;
  nodes: Client<typeof NodesService>;
  // Calls listener whenever any call through these clients fails
  // Unauthenticated, the API's one code for "log in" (public.proto). Returns
  // a function that stops the calls.
  onUnauthenticated(listener: () => void): () => void;
}

export function createClients(transport: Transport): Clients {
  const listeners = new Set<() => void>();
  const watched = reportingUnauthenticated(transport, () => {
    for (const listener of listeners) listener();
  });
  return {
    setup: createClient(SetupService, watched),
    auth: createClient(AuthService, watched),
    tokens: createClient(TokenService, watched),
    cluster: createClient(ClusterService, watched),
    nodes: createClient(NodesService, watched),
    onUnauthenticated(listener) {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
  };
}

// The transport, unchanged, except that every call that fails
// Unauthenticated, whether at its start or partway through a stream, calls
// report before the error reaches the caller.
function reportingUnauthenticated(inner: Transport, report: () => void): Transport {
  const rethrow = (err: unknown): never => {
    if (ConnectError.from(err).code === Code.Unauthenticated) report();
    throw err;
  };
  return {
    unary(method, signal, timeoutMs, header, input, contextValues) {
      return inner.unary(method, signal, timeoutMs, header, input, contextValues).catch(rethrow);
    },
    async stream(method, signal, timeoutMs, header, input, contextValues) {
      const response = await inner.stream(method, signal, timeoutMs, header, input, contextValues).catch(rethrow);
      return { ...response, message: rethrowing(response.message, rethrow) };
    },
  };
}

async function* rethrowing<T>(messages: AsyncIterable<T>, rethrow: (err: unknown) => never): AsyncGenerator<T> {
  try {
    yield* messages;
  } catch (err) {
    rethrow(err);
  }
}

// What a code means for one call, from that call's table in public.proto.
export type Meanings = Partial<Record<Code, string>>;

// What a code means for every call (public.proto, the file's header).
const EVERY_CALL: Meanings = {
  [Code.ResourceExhausted]: "Too many attempts; wait a while and try again.",
  [Code.Unavailable]: "No leader is known, so the cluster cannot do this now.",
};

// The words the page shows for a failed call: what the code means for the
// call, when its table says, then the server's own message.
export function errorText(err: unknown, meanings: Meanings = {}): string {
  const e = ConnectError.from(err);
  const meaning = meanings[e.code] ?? EVERY_CALL[e.code];
  const server = e.rawMessage;
  if (meaning !== undefined) return server === "" ? meaning : `${meaning} (${server})`;
  if (server !== "") return server;
  return `The call failed (${Code[e.code]}).`;
}

// The error for an answer that public.proto does not allow. The page stops
// what it was doing and shows it, rather than guess.
export function contractError(what: string): Error {
  return new Error(`The server broke the API's contract: ${what}.`);
}

// A field the API promises to set.
export function required<T>(value: T | undefined, field: string): T {
  if (value === undefined) throw contractError(`it left ${field} unset`);
  return value;
}
