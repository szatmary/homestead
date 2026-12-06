import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import type { SetupServiceCompleteRequest } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { fixtureTransport } from "../testing/fixtures";
import SetPasswordDialog from "./SetPasswordDialog.svelte";

// The dialog, whose FirstPassword sends the call it is given, as App's does,
// and leaves what follows to the test.
function renderDialog(complete: (req: SetupServiceCompleteRequest) => object = () => ({})) {
  const completeSpy = vi.fn(complete);
  const { setup } = createClients(
    fixtureTransport({ setupNeeded: false, passwordSet: false, loggedIn: false }, { setup: { complete: completeSpy } }),
  );
  const set = vi.fn(async (send: () => Promise<unknown>) => {
    await send();
  });
  const props = { setup, firstPassword: { set }, onclose: vi.fn() };
  render(SetPasswordDialog, { props });
  return { complete: completeSpy, set, ...props };
}

async function fill(password: string, again = password): Promise<void> {
  await fireEvent.input(screen.getByLabelText("New password"), { target: { value: password } });
  await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: again } });
  await fireEvent.click(screen.getByRole("button", { name: "Set password" }));
}

describe("SetPasswordDialog", () => {
  it("sets the first password with no code, through the page's FirstPassword, and closes", async () => {
    const p = renderDialog();
    await fill("correct horse");
    await vi.waitFor(() => expect(p.onclose).toHaveBeenCalled());
    expect(p.set).toHaveBeenCalledTimes(1);
    expect(p.complete.mock.calls[0]?.[0]).toMatchObject({ code: "", password: "correct horse" });
  });

  it("says what is wrong before sending, and sends nothing", async () => {
    const p = renderDialog();
    await fill("short");
    expect(screen.getByRole("alert").textContent).toBe("A password needs at least 8 characters; this has 5.");
    await fill("correct horse", "correct horse!");
    expect(screen.getByRole("alert").textContent).toBe("The two passwords differ.");
    expect(p.set).not.toHaveBeenCalled();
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
    expect(p.onclose).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog")).toBeTruthy();
  });
});
