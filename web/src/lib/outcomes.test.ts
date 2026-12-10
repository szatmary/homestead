import { Code, ConnectError } from "@connectrpc/connect";
import { describe, expect, it } from "vitest";
import { errorText, REMOVE, unconfirmed, UPDATE } from "./outcomes";

describe("errorText", () => {
  it("says what the code means for the call, then gives the server's message", () => {
    const err = new ConnectError("auth: wrong password", Code.PermissionDenied);
    expect(errorText(err, { [Code.PermissionDenied]: "Wrong password." })).toBe(
      "Wrong password. (auth: wrong password)",
    );
  });

  it("gives the meaning alone when the server's message already contains it", () => {
    const err = new ConnectError("auth: Wrong password. more", Code.PermissionDenied);
    expect(errorText(err, { [Code.PermissionDenied]: "Wrong password." })).toBe("Wrong password.");
  });

  it("explains ResourceExhausted for every call", () => {
    const err = new ConnectError("auth: too many attempts", Code.ResourceExhausted);
    expect(errorText(err)).toBe("Too many attempts; wait a while and try again. (auth: too many attempts)");
  });

  it("explains Unavailable for every call: no leader is known", () => {
    const err = new ConnectError("no leader", Code.Unavailable);
    expect(errorText(err)).toBe("No leader is known, so the cluster cannot do this now. (no leader)");
  });

  it("explains DeadlineExceeded for every call: the page's own bound on its wait", () => {
    const err = new ConnectError("the operation timed out", Code.DeadlineExceeded);
    expect(errorText(err)).toBe(
      "The cluster did not answer within 60 seconds. A change you asked for may still be made: check before you try again. (the operation timed out)",
    );
  });

  it("gives the server's message alone when the call's table has no meaning for the code", () => {
    expect(errorText(new ConnectError("node is PENDING", Code.NotFound))).toBe("node is PENDING");
  });

  it("names the code when the server sent no message", () => {
    expect(errorText(new ConnectError("", Code.Internal))).toBe("The call failed (Internal).");
  });

  it("gives the message of an error that is not from a call", () => {
    expect(errorText(new Error("the server left token unset"))).toBe("the server left token unset");
  });
});

const SENTENCE = "At least one node must store the CA: turn it on for another node first.";
const WIRE = `daemon: the last leader-eligible node cannot be demoted or removed. ${SENTENCE}: node 8b4d2f6a is the only APPROVED node whose priority is not NEVER`;

describe("the last node that stores the CA", () => {
  const refusal = new ConnectError("the last leader-eligible node", Code.FailedPrecondition);

  it("is refused in Update with the sentence once, when the server's message holds it", () => {
    expect(errorText(new ConnectError(WIRE, Code.FailedPrecondition), UPDATE)).toBe(SENTENCE);
  });

  it("is refused in Update with the sentence, then a server message that lacks it", () => {
    expect(errorText(refusal, UPDATE)).toBe(`${SENTENCE} (the last leader-eligible node)`);
  });

  it("is refused in Remove by naming the node as the last that stores the CA", () => {
    expect(errorText(refusal, REMOVE)).toBe(
      "This is the last node that stores the CA, so it cannot be removed. (the last leader-eligible node)",
    );
  });
});

describe("unconfirmed", () => {
  it("says the change is recorded and finishes on its own", () => {
    expect(unconfirmed("removal")).toBe(
      "The removal is recorded and waiting for another node to confirm it. It finishes on its own; you do not need to try again.",
    );
    expect(unconfirmed("change")).toMatch(/^The change is recorded and waiting for another node to confirm it\./);
  });
});
