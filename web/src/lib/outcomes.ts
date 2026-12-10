// How each call's outcome reads to the user: what its error codes mean, from
// its table in public.proto, and the words several screens share. Each piece
// of wording lives here once.

import { Code, ConnectError } from "@connectrpc/connect";
import { UNARY_TIMEOUT_MS } from "./api";

// What a code means for one call.
export type Meanings = Partial<Record<Code, string>>;

// What a code means for every call (public.proto, the file's header), and
// DeadlineExceeded, the page's own bound on its wait for an answer (api.ts).
const EVERY_CALL: Meanings = {
  [Code.ResourceExhausted]: "Too many attempts; wait a while and try again.",
  [Code.Unavailable]: "No leader is known, so the cluster cannot do this now.",
  [Code.DeadlineExceeded]: `The cluster did not answer within ${UNARY_TIMEOUT_MS / 1000} seconds. A change you asked for may still be made: check before you try again.`,
};

// The words the page shows for a failed call: what the code means for the
// call, when its table says, then the server's own message in parentheses,
// unless that message already contains the meaning: then the meaning alone,
// so that a sentence the server and the page share shows once.
export function errorText(err: unknown, meanings: Meanings = {}): string {
  const e = ConnectError.from(err);
  const meaning = meanings[e.code] ?? EVERY_CALL[e.code];
  const server = e.rawMessage;
  if (meaning !== undefined) return server === "" || server.includes(meaning) ? meaning : `${meaning} (${server})`;
  if (server !== "") return server;
  return `The call failed (${Code[e.code]}).`;
}

// SetupService.Complete. Its FailedPrecondition, no setup code waiting, is
// not an error to show: the page asks Status again (App.svelte).
export const SETUP_COMPLETE: Meanings = {
  [Code.PermissionDenied]: "Wrong setup code.",
  [Code.InvalidArgument]: "The cluster refused the password.",
};

// SetupService.Complete with no code, for the first password. Its
// FailedPrecondition, a password set first elsewhere, is not an error to
// show: a password is set, and the page goes to Login, saying it was set
// elsewhere (App.svelte, FirstPassword).
export const SET_FIRST_PASSWORD: Meanings = {
  [Code.InvalidArgument]: "The cluster refused the password.",
};

// AuthService.Login. Its FailedPrecondition, no admin password set, is not
// an error to show either: the page asks Status again, which leads to the
// open Frame.
export const LOGIN: Meanings = {
  [Code.PermissionDenied]: "Wrong password.",
};

export const CHANGE_PASSWORD: Meanings = {
  [Code.PermissionDenied]: "The current password is wrong.",
  [Code.InvalidArgument]: "The cluster refused the new password.",
};

export const TOKEN_CREATE: Meanings = {
  [Code.InvalidArgument]: "The cluster refused the token's name or scope.",
};

export const TOKEN_REVOKE: Meanings = {
  [Code.NotFound]: "No token has this id any more.",
};

// NodesService.Approve and NodesService.Reject.
export const APPROVE_OR_REJECT: Meanings = {
  [Code.NotFound]: "This node is no longer waiting for approval.",
};

const HAND_OFF_TIMED_OUT = "The leader's hand-off timed out, so nothing changed. You can try again.";
const NOT_APPROVED = "This node is no longer an approved member.";

export const REMOVE: Meanings = {
  [Code.Aborted]: HAND_OFF_TIMED_OUT,
  [Code.FailedPrecondition]: "This is the last node that stores the CA, so it cannot be removed.",
  [Code.NotFound]: NOT_APPROVED,
};

// WorkloadsService.Remove.
export const REMOVE_WORKLOAD: Meanings = {
  [Code.NotFound]: "No container has this name; it may already be removed.",
};

// WorkloadsService.Create. Its AlreadyExists message names the container
// itself.
export const CREATE_WORKLOAD: Meanings = {
  [Code.InvalidArgument]: "The cluster refused the name or the definition.",
};

const CONTAINER_GONE = "No container has this name any more; it may have been removed.";

// WorkloadsService.Update. Its Aborted, a container changed since the editor
// opened it, is not an error to show: the editor offers to reload it.
export const UPDATE_WORKLOAD: Meanings = {
  [Code.InvalidArgument]: "The cluster refused the definition.",
  [Code.NotFound]: CONTAINER_GONE,
};

// WorkloadsService.Move. Its FailedPrecondition message says why: the
// container's copies no longer wait for their node, or the node runs no copy
// of it now or is connected again, or no other node can take the copy, with
// each node's reason.
export const MOVE: Meanings = {
  [Code.FailedPrecondition]: "This copy can't move now.",
  [Code.NotFound]: CONTAINER_GONE,
};

// NodesService.RunFix and NodesService.FixRun. Unavailable is a node that is
// not connected, which the server's message names, or no leader known to
// forward the call to. A run that sudo refused for any reason but a wrong
// password is Internal, which has no meaning here: sudo's own words show.
export const FIX: Meanings = {
  [Code.NotFound]: NOT_APPROVED,
  [Code.Unavailable]: "The node or the cluster's leader cannot be reached now.",
  [Code.FailedPrecondition]: "The node will not run this fix now.",
};

export const UPDATE: Meanings = {
  [Code.Aborted]: HAND_OFF_TIMED_OUT,
  [Code.FailedPrecondition]: "At least one node must store the CA: turn it on for another node first.",
  [Code.NotFound]: NOT_APPROVED,
  [Code.InvalidArgument]: "The cluster refused the name or the priority.",
};

// What confirmed=false means, for Remove and Update (public.proto): the
// leader wrote the change, and no other node has confirmed it yet.
export function unconfirmed(what: "removal" | "change"): string {
  return `The ${what} is recorded and waiting for another node to confirm it. It finishes on its own; you do not need to try again.`;
}
