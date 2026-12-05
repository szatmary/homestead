import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import {
  TokenScope,
  type TokenServiceCreateRequest,
  type TokenServiceRevokeRequest,
} from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import type { Session } from "../lib/call.svelte";
import { held, pressEscape } from "../testing/dialog";
import {
  CA_FINGERPRINT,
  CLUSTER_CA_CERT_PEM,
  CREATED_TOKEN_PLAINTEXT,
  fixtureTokens,
  fixtureTransport,
  WEB_CA_CERT_PEM,
  type FixtureOverrides,
} from "../testing/fixtures";
import Settings from "./Settings.svelte";

// Settings, with the session as App gives it, no call that ends it in
// flight. Its end sends the call, as App's does, and tells sessionEnded
// once the call succeeds, where App shows Login (App.test.ts tests that).
function renderSettings(overrides: FixtureOverrides = {}) {
  const clients = createClients(fixtureTransport(undefined, overrides));
  const sessionEnded = vi.fn();
  const session: Session = {
    ending: false,
    async end(note, send) {
      await send();
      sessionEnded(note);
    },
  };
  render(Settings, { props: { clients, open: false, session } });
  return { sessionEnded };
}

async function createToken(name: string): Promise<void> {
  await fireEvent.input(await screen.findByLabelText("Token name"), { target: { value: name } });
  await fireEvent.click(screen.getByRole("button", { name: "Create the token" }));
}

describe("Settings", () => {
  it("shows the cluster CA's fingerprint, labelled as that CA's", async () => {
    renderSettings();
    const fingerprint = await screen.findByText(CA_FINGERPRINT);
    expect(fingerprint.closest("section")?.textContent).toContain("Cluster CA fingerprint");
  });

  it("offers the web CA certificate, not the cluster CA's, labelled as the web CA's", async () => {
    renderSettings();
    const link = await screen.findByRole("link", { name: "Download the web CA certificate" });
    const href = link.getAttribute("href");
    if (href === null) throw new Error("the download link has no href");
    expect(decodeURIComponent(href)).toBe(`data:application/x-x509-ca-cert;charset=utf-8,${WEB_CA_CERT_PEM}`);
    expect(decodeURIComponent(href)).not.toContain(CLUSTER_CA_CERT_PEM);
  });

  it("lists the tokens, names inside <bdi>", async () => {
    renderSettings();
    const name = await screen.findByText("backup-script");
    expect(name.tagName).toBe("BDI");
    expect(screen.getByText("deploy from laptop")).toBeTruthy();
  });

  it("creates a token with the scope chosen, and shows it once", async () => {
    const create = vi.fn((req: TokenServiceCreateRequest) => ({
      token: { id: "tok_new", name: req.name, scope: req.scope },
      plaintext: CREATED_TOKEN_PLAINTEXT,
    }));
    renderSettings({ tokens: { create } });
    await fireEvent.change(await screen.findByLabelText("Scope"), { target: { value: String(TokenScope.WRITE) } });
    await createToken("ci");
    expect(await screen.findByText(CREATED_TOKEN_PLAINTEXT)).toBeTruthy();
    expect(create.mock.calls[0]?.[0]).toMatchObject({ name: "ci", scope: TokenScope.WRITE });
  });

  it("removes the token's plaintext from the page when its dialog closes", async () => {
    renderSettings();
    await createToken("ci");
    await screen.findByText(CREATED_TOKEN_PLAINTEXT);
    await fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(document.body.innerHTML).not.toContain(CREATED_TOKEN_PLAINTEXT);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("asks before revoking a token, then revokes it and lists the tokens again", async () => {
    const revoke = vi.fn((_req: TokenServiceRevokeRequest) => ({}));
    let tokens = fixtureTokens();
    renderSettings({
      tokens: {
        revoke,
        list: () => {
          const listed = tokens;
          tokens = [];
          return { tokens: listed };
        },
      },
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Revoke backup-script" }));
    expect(screen.getByRole("dialog", { name: "Revoke backup-script?" })).toBeTruthy();
    expect(revoke).not.toHaveBeenCalled();
    await fireEvent.click(screen.getByRole("button", { name: "Revoke" }));
    expect(await screen.findByText("No API tokens.")).toBeTruthy();
    expect(revoke).toHaveBeenCalledTimes(1);
    expect(revoke.mock.calls[0]?.[0]).toMatchObject({ id: "tok_5d2e8a1f" });
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("holds the revoke dialog while its call is in flight, and then shows the call's error", async () => {
    const answer = held<object>();
    const revoke = vi.fn(() => answer.promise);
    renderSettings({ tokens: { revoke } });
    await fireEvent.click(await screen.findByRole("button", { name: "Revoke backup-script" }));
    await fireEvent.click(screen.getByRole("button", { name: "Revoke" }));
    await vi.waitFor(() => expect(revoke).toHaveBeenCalled());

    const dialog = screen.getByRole("dialog", { name: "Revoke backup-script?" });
    for (const name of ["Cancel", "Revoking…"]) {
      expect((screen.getByRole("button", { name }) as HTMLButtonElement).disabled, name).toBe(true);
    }
    expect(pressEscape(dialog)).toBe(true);

    answer.reject(new ConnectError("no token tok_5d2e8a1f", Code.NotFound));
    expect((await within(dialog).findByRole("alert")).textContent).toBe(
      "No token has this id any more. (no token tok_5d2e8a1f)",
    );
    expect(revoke).toHaveBeenCalledTimes(1);
  });

  it("shows why creating a token failed", async () => {
    renderSettings({
      tokens: {
        create: () => {
          throw new ConnectError("token name has a control character", Code.InvalidArgument);
        },
      },
    });
    await createToken("bad");
    expect((await screen.findByRole("alert")).textContent).toBe(
      "The cluster refused the token's name or scope. (token name has a control character)",
    );
  });

  it("checks the new password before sending it", async () => {
    const changePassword = vi.fn(() => ({}));
    renderSettings({ auth: { changePassword } });
    await fireEvent.input(screen.getByLabelText("Current password"), { target: { value: "old password" } });
    await fireEvent.input(screen.getByLabelText("New password"), { target: { value: "new password" } });
    await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: "new passw0rd" } });
    await fireEvent.click(screen.getByRole("button", { name: "Change the password" }));
    expect(screen.getByRole("alert").textContent).toBe("The two passwords differ.");
    expect(changePassword).not.toHaveBeenCalled();
  });

  it("says when the current password is wrong", async () => {
    const { sessionEnded } = renderSettings({
      auth: {
        changePassword: () => {
          throw new ConnectError("auth: wrong password", Code.PermissionDenied);
        },
      },
    });
    await fireEvent.input(screen.getByLabelText("Current password"), { target: { value: "not it at all" } });
    await fireEvent.input(screen.getByLabelText("New password"), { target: { value: "new password" } });
    await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: "new password" } });
    await fireEvent.click(screen.getByRole("button", { name: "Change the password" }));
    expect((await screen.findByRole("alert")).textContent).toBe(
      "The current password is wrong. (auth: wrong password)",
    );
    expect(sessionEnded).not.toHaveBeenCalled();
  });
});
