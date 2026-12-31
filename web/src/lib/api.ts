// The page's one connection to the daemon: a client per service of the
// public API (public.proto) the page uses, the time a unary call may take,
// the signal that a call came back Unauthenticated, and the error for an
// answer the contract does not allow.

import { Code, ConnectError, createClient, type Client, type Transport } from "@connectrpc/connect";
import {
  AuthService,
  ClusterService,
  ImagesService,
  JobsService,
  NodesService,
  RecipesService,
  SecretsService,
  SetupService,
  TokenService,
  UpdatesService,
  WorkloadsService,
} from "../gen/homestead/v1/public_pb";

export interface Clients {
  setup: Client<typeof SetupService>;
  auth: Client<typeof AuthService>;
  tokens: Client<typeof TokenService>;
  cluster: Client<typeof ClusterService>;
  nodes: Client<typeof NodesService>;
  workloads: Client<typeof WorkloadsService>;
  secrets: Client<typeof SecretsService>;
  images: Client<typeof ImagesService>;
  recipes: Client<typeof RecipesService>;
  jobs: Client<typeof JobsService>;
  updates: Client<typeof UpdatesService>;
  // Calls listener whenever any call through these clients fails
  // Unauthenticated, the API's one code for "log in" (public.proto). Returns
  // a function that unsubscribes the listener.
  onUnauthenticated(listener: () => void): () => void;
}

// How long the page waits for the answer of a unary call: a minute, twice
// the longest a call waits on the cluster, for a leader's hand-off
// (daemon.HandoffTimeout, 30 seconds), so that no call that can still answer
// is cut short. One that has not answered by then fails DeadlineExceeded,
// and what waits on it goes on: above all, the session's end (App.svelte),
// which disables Log out and the password change until it ends. A stream,
// Watch, has no bound: it lasts as long as the page keeps it.
export const UNARY_TIMEOUT_MS = 60_000;

// How long the page waits for the answer of NodesService.Remove without
// force: five minutes, twice the longest it waits on the cluster, for the
// node's containers with Cluster folders to move off it (daemon.RemovalMoveTimeout, two
// minutes) and then for a leader's hand-off.
export const REMOVE_TIMEOUT_MS = 300_000;

// How long the page waits for the answer of ImagesService.Check, and of
// WorkloadsService.UpdateImage and GoBack: two minutes, longer than their
// reads of the registries take one after another at the most, each up to 30
// seconds (daemon, registryTimeout), and the nodes' answers, 20 (api,
// nodeImagesLimit).
export const IMAGE_TIMEOUT_MS = 120_000;

export function createClients(transport: Transport): Clients {
  const listeners = new Set<() => void>();
  const watched = reportingUnauthenticated(boundingUnary(transport), () => {
    for (const listener of listeners) listener();
  });
  return {
    setup: createClient(SetupService, watched),
    auth: createClient(AuthService, watched),
    tokens: createClient(TokenService, watched),
    cluster: createClient(ClusterService, watched),
    nodes: createClient(NodesService, watched),
    workloads: createClient(WorkloadsService, watched),
    secrets: createClient(SecretsService, watched),
    images: createClient(ImagesService, watched),
    recipes: createClient(RecipesService, watched),
    jobs: createClient(JobsService, watched),
    updates: createClient(UpdatesService, watched),
    onUnauthenticated(listener) {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
  };
}

// The transport, unchanged, except that a unary call that sets no time of
// its own may take UNARY_TIMEOUT_MS.
function boundingUnary(inner: Transport): Transport {
  return {
    unary: (method, signal, timeoutMs, header, input, contextValues) =>
      inner.unary(method, signal, timeoutMs ?? UNARY_TIMEOUT_MS, header, input, contextValues),
    stream: (method, signal, timeoutMs, header, input, contextValues) =>
      inner.stream(method, signal, timeoutMs, header, input, contextValues),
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
