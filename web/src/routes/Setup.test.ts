import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import type { SetupServiceCompleteRequest } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { fixtureTransport } from "../testing/fixtures";
import Setup from "./Setup.svelte";

function renderSetup(complete: (req: SetupServiceCompleteRequest) => object = () => ({})) {
  const spy = vi.fn(complete);
  const { setup } = createClients(fixtureTransport(
    { setupNeeded: true, passwordSet: true, loggedIn: false },
    { setup: { complete: spy } },
  ));
  const oncomplete = vi.fn();
  const onstale = vi.fn();
  render(Setup, { props: { setup, oncomplete, onstale } });
  return { complete: spy, oncomplete, onstale };
}

async function fill(code: string, password: string, again = password): Promise<void> {
  await fireEvent.input(screen.getByLabelText("Setup code"), { target: { value: code } });
  await fireEvent.input(screen.getByLabelText("New password"), { target: { value: password } });
  await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: again } });
  await fireEvent.click(screen.getByRole("button", { name: "Set the password" }));
}

describe("Setup", () => {
  it("shows the code in upper case as the user types", async () => {
    renderSetup();
    const input = screen.getByLabelText("Setup code") as HTMLInputElement;
    await fireEvent.input(input, { target: { value: "abcd23" } });
    expect(input.value).toBe("ABCD23");
  });

  it("sends the code and the new password", async () => {
    const { complete, oncomplete } = renderSetup();
    await fill("abcd2345", "correct horse");
    await vi.waitFor(() => expect(oncomplete).toHaveBeenCalled());
    expect(complete.mock.calls[0]?.[0]).toMatchObject({ code: "ABCD2345", password: "correct horse" });
  });

  it("says what is wrong before sending, and sends nothing", async () => {
    const { complete } = renderSetup();
    await fill("abcd234", "correct horse");
    expect(screen.getByRole("alert").textContent).toBe("The setup code is 8 characters; this is 7.");
    await fill("abcd2345", "short");
    expect(screen.getByRole("alert").textContent).toBe("A password needs at least 8 characters; this has 5.");
    await fill("abcd2345", "correct horse", "correct horse!");
    expect(screen.getByRole("alert").textContent).toBe("The two passwords differ.");
    expect(complete).not.toHaveBeenCalled();
  });

  it("shows the server's refusal", async () => {
    const { oncomplete } = renderSetup(() => {
      throw new ConnectError("auth: wrong setup code", Code.PermissionDenied);
    });
    await fill("abcd2345", "correct horse");
    expect((await screen.findByRole("alert")).textContent).toBe("Wrong setup code. (auth: wrong setup code)");
    expect(oncomplete).not.toHaveBeenCalled();
  });

  it("hands a missing setup code to App, to ask Status again, rather than show an error", async () => {
    const { oncomplete, onstale } = renderSetup(() => {
      throw new ConnectError("no setup code is waiting to be used", Code.FailedPrecondition);
    });
    await fill("abcd2345", "correct horse");
    await vi.waitFor(() => expect(onstale).toHaveBeenCalledTimes(1));
    expect(oncomplete).not.toHaveBeenCalled();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("shows a rate limit's message", async () => {
    renderSetup(() => {
      throw new ConnectError("auth: too many attempts; try again in 4s", Code.ResourceExhausted);
    });
    await fill("abcd2345", "correct horse");
    expect((await screen.findByRole("alert")).textContent).toBe(
      "Too many attempts; wait a while and try again. (auth: too many attempts; try again in 4s)",
    );
  });
});
