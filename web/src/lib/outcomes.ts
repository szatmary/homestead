// How each call's outcome reads to the user: what its error codes mean, from
// its table in public.proto, and the words several screens share. Each piece
// of wording lives here once.

import { Code, ConnectError } from "@connectrpc/connect";
import { NotMovedSchema } from "../gen/homestead/v1/public_pb";
import { REMOVE_TIMEOUT_MS, UNARY_TIMEOUT_MS } from "./api";

// What a code means for one call: in words, or, for a code that has two
// meanings, told apart by the error's details, the words for the error.
export type Meanings = Partial<Record<Code, string | ((err: ConnectError) => string)>>;

// What a code means for every call (public.proto, the file's header), and
// DeadlineExceeded, the page's own bound on its wait for an answer (api.ts).
const EVERY_CALL: Meanings = {
  [Code.ResourceExhausted]: "Too many attempts; wait a while and try again.",
  [Code.Unavailable]: "No leader is known, so the cluster cannot do this now.",
  [Code.DeadlineExceeded]: noAnswerWithin(UNARY_TIMEOUT_MS),
};

// DeadlineExceeded, for a call the page waits ms for.
function noAnswerWithin(ms: number): string {
  return `The cluster did not answer within ${ms / 1000} seconds. A change you asked for may still be made: check before you try again.`;
}

// The words the page shows for a failed call: what the code means for the
// call, when its table says, then the server's own message in parentheses,
// unless that message already contains the meaning: then the meaning alone,
// so that a sentence the server and the page share shows once.
export function errorText(err: unknown, meanings: Meanings = {}): string {
  const e = ConnectError.from(err);
  const said = meanings[e.code] ?? EVERY_CALL[e.code];
  const meaning = typeof said === "function" ? said(e) : said;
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

export const NETWORK_FOLDER_SAVE: Meanings = {
  [Code.NotFound]: "This network folder was removed.",
};

export const NETWORK_FOLDER_REMOVE: Meanings = {
  [Code.NotFound]: "This network folder was removed already.",
};

// ImagesService.List. Its Unavailable is the registry's or the recipes' copy
// in charge not answering, as while its charge moves, or, through a worker, no
// leader known: the cluster's message says which.
export const IMAGES_LIST: Meanings = {
  [Code.Unavailable]: "Can't reach the images now.",
};

export const IMAGE_REMOVE: Meanings = {
  [Code.Unavailable]: "Can't reach the registry now.",
  [Code.NotFound]: "This image was removed already.",
};

// ImagesService.ListOld, RemoveOld and RemoveOldTags: their Unavailable is a
// node or the registry not answering.
export const OLD_IMAGES: Meanings = {
  [Code.Unavailable]: "Can't reach the old images now.",
};

// RecipesService's calls.
export const RECIPE: Meanings = {
  [Code.Unavailable]: "Can't reach the recipes now.",
};

export const TOKEN_REVOKE: Meanings = {
  [Code.NotFound]: "No token has this id any more.",
};

// What FailedPrecondition means for a call that would make a node store
// the CA: its Podman doesn't work.
const NEEDS_PODMAN = "Needs Podman.";

// NodesService.Approve and NodesService.Reject. Approve's FailedPrecondition
// is a node approved to store the CA whose Podman doesn't work.
export const APPROVE_OR_REJECT: Meanings = {
  [Code.FailedPrecondition]: NEEDS_PODMAN,
  [Code.NotFound]: "This node is no longer waiting for approval.",
};

const HAND_OFF_TIMED_OUT = "The leader's hand-off timed out, so nothing changed. You can try again.";
const NOT_APPROVED = "This node is no longer an approved member.";

// Whether err refuses a removal as a container with Cluster folders didn't move off the
// node first: Aborted, with a NotMoved detail (public.proto), whose message
// says which in a few words. Removing the node with force goes past it.
export function notMoved(err: ConnectError): boolean {
  return err.code === Code.Aborted && err.findDetails(NotMovedSchema).length > 0;
}

// NodesService.Remove. Its Aborted is a container with Cluster folders that didn't move
// off the node first (notMoved), or a leader's hand-off that timed out.
// Neither is "nothing changed": other containers may have moved first.
export const REMOVE: Meanings = {
  [Code.Aborted]: (err) =>
    notMoved(err) ? "Not removed." : "The leader's hand-off timed out: not removed. You can try again.",
  [Code.DeadlineExceeded]: noAnswerWithin(REMOVE_TIMEOUT_MS),
  [Code.FailedPrecondition]: "This is the last node that stores the CA, so it cannot be removed.",
  [Code.NotFound]: NOT_APPROVED,
};

// WorkloadsService.Remove.
export const REMOVE_WORKLOAD: Meanings = {
  [Code.NotFound]: "No container has this name; it may already be removed.",
};

// The Unavailable of a call that stores secret values: no leader known, or
// the secret store can't be reached now; the cluster's message says which.
const CANT_SAVE_NOW = "Can't save now.";

// WorkloadsService.Create. Its AlreadyExists message names the container
// itself.
export const CREATE_WORKLOAD: Meanings = {
  [Code.InvalidArgument]: "The cluster refused the name or the definition.",
  [Code.Unavailable]: CANT_SAVE_NOW,
};

const CONTAINER_GONE = "No container has this name any more; it may have been removed.";

// WorkloadsService.Update. Its Aborted, a container changed since the editor
// opened it, is not an error to show: the editor offers to reload it.
// WorkloadsService.ImageFolders. Its InvalidArgument, an image that names no
// registry host, is not shown: the form's problems say so already.
export const IMAGE_FOLDERS: Meanings = {
  [Code.FailedPrecondition]: "Can't read the image.",
};

export const UPDATE_WORKLOAD: Meanings = {
  [Code.InvalidArgument]: "The cluster refused the definition.",
  [Code.NotFound]: CONTAINER_GONE,
  [Code.Unavailable]: CANT_SAVE_NOW,
};

// WorkloadsService.Stop, Start and Restart. Restart's FailedPrecondition
// message says that the container is stopped.
export const RUN_WORKLOAD: Meanings = {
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

// NodesService.Update. Its FailedPrecondition is the last node that stores
// the CA turned off; a change that turns it on is STORE_CA_ON.
export const UPDATE: Meanings = {
  [Code.Aborted]: HAND_OFF_TIMED_OUT,
  [Code.FailedPrecondition]: "At least one node must store the CA: turn it on for another node first.",
  [Code.NotFound]: NOT_APPROVED,
  [Code.InvalidArgument]: "The cluster refused the name or the priority.",
};

// NodesService.Update that turns Store CA on for a node: its
// FailedPrecondition is the node's Podman, which doesn't work.
export const STORE_CA_ON: Meanings = {
  ...UPDATE,
  [Code.FailedPrecondition]: NEEDS_PODMAN,
};

// What confirmed=false means, for Remove and Update (public.proto): the
// leader wrote the change, and no other node has confirmed it yet.
export function unconfirmed(what: "removal" | "change"): string {
  return `The ${what} is recorded and waiting for another node to confirm it. It finishes on its own; you do not need to try again.`;
}
