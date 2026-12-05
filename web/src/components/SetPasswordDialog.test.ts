import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import type { AuthServiceLoginRequest, SetupServiceCompleteRequest } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { fixtureTransport } from "../testing/fixtures";
import SetPasswordDialog from "./SetPasswordDialog.svelte";

function renderDialog(complete: (req: SetupServiceCompleteRequest) => object = () => ({})) {
  const completeSpy = vi.fn(complete);
  const loginSpy = vi.fn((_req: AuthServiceLoginRequest) => ({}));
  const { setup, auth } = createClients(
    fixtureTransport(
      { setupNeeded: false, passwordSet: false, loggedIn: false },
      { setup: { complete: completeSpy }, auth: { login: loginSpy } },
    ),
  );
  const props = { setup, auth, onclose: vi.fn(), onset: vi.fn(), onstale: vi.fn() };
  render(SetPasswordDialog, { props });
  return { complete: completeSpy, login: loginSpy, ...props };
}

async function fill(password: string, again = password): Promise<void> {
  await fireEvent.input(screen.getByLabelText("New password"), { target: { value: password } });
  await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: again } });
  await fireEvent.click(screen.getByRole("button", { name: "Set password" }));
}

describe("SetPasswordDialog", () => {
  it("sets the first password with no code, logs in with it, and closes", async () => {
    const p = renderDialog();
    await fill("correct horse");
    await vi.waitFor(() => expect(p.onset).toHaveBeenCalledTimes(1));
    expect(p.complete.mock.calls[0]?.[0]).toMatchObject({ code: "", password: "correct horse" });
    expect(p.login.mock.calls[0]?.[0]).toMatchObject({ password: "correct horse" });
    expect(p.complete.mock.invocationCallOrder[0]).toBeLessThan(p.login.mock.invocationCallOrder[0] ?? 0);
    await vi.waitFor(() => expect(p.onclose).toHaveBeenCalled());
    expect(p.onstale).not.toHaveBeenCalled();
  });

  it("says what is wrong before sending, and sends nothing", async () => {
    const p = renderDialog();
    await fill("short");
    expect(screen.getByRole("alert").textContent).toBe("A password needs at least 8 characters; this has 5.");
    await fill("correct horse", "correct horse!");
    expect(screen.getByRole("alert").textContent).toBe("The two passwords differ.");
    expect(p.complete).not.toHaveBeenCalled();
  });

  it("shows the server's refusal, and stays open", async () => {
    const p = renderDialog(() => {
      throw new ConnectError("auth: the password is too long", Code.InvalidArgument);
    });
    await fill("correct horse");
    expect((await screen.findByRole("alert")).textContent).toBe(
      "The cluster refused the password. (auth: the password is too long)",
    );
    expect(p.login).not.toHaveBeenCalled();
    expect(p.onset).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog")).toBeTruthy();
  });

  it("hands a password set first elsewhere to App, to ask Status again, rather than show an error", async () => {
    const p = renderDialog(() => {
      throw new ConnectError("auth: an admin password is set already", Code.FailedPrecondition);
    });
    await fill("correct horse");
    await vi.waitFor(() => expect(p.onstale).toHaveBeenCalledTimes(1));
    expect(p.login).not.toHaveBeenCalled();
    expect(p.onset).not.toHaveBeenCalled();
    expect(screen.queryByRole("alert")).toBeNull();
  });
});
