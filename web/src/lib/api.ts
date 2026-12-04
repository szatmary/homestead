// The page's one connection to the daemon: a client per service of the
// public API (public.proto) the page uses, the signal that a call came back
// Unauthenticated, and the error for an answer the contract does not allow.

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
  // a function that unsubscribes the listener.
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
