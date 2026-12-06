import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import { createClients } from "../lib/api";
import { fixtureTransport, type FixtureOverrides, type FixtureStart } from "../testing/fixtures";

function renderApp(start: FixtureStart, overrides: FixtureOverrides = {}): void {
  render(App, { props: { clients: createClients(fixtureTransport(start, overrides)) } });
}

const LOGGED_OUT: FixtureStart = { setupNeeded: false, passwordSet: true, loggedIn: false };

async function logIn(password: string): Promise<void> {
  await screen.findByRole("heading", { name: "Log in to Homestead" });
  await fireEvent.input(screen.getByLabelText("Password"), { target: { value: password } });
  await fireEvent.click(screen.getByRole("button", { name: "Log in" }));
}

function refusing(code: Code, message: string): FixtureOverrides {
  return {
    auth: {
      login: () => {
        throw new ConnectError(message, code);
      },
    },
  };
}

afterEach(() => {
  location.hash = "";
});

describe("Login", () => {
  it("logs in, then shows the Frame", async () => {
    renderApp(LOGGED_OUT);
    await logIn("correct horse");
    expect(await screen.findByRole("banner")).toBeTruthy();
  });

  it("says the password is wrong, with the server's message", async () => {
    renderApp(LOGGED_OUT, refusing(Code.PermissionDenied, "auth: wrong password"));
    await logIn("not it");
    expect((await screen.findByRole("alert")).textContent).toBe("Wrong password. (auth: wrong password)");
  });

  it("shows the server's message when attempts are rate-limited", async () => {
    renderApp(LOGGED_OUT, refusing(Code.ResourceExhausted, "auth: too many attempts; try again in 4s"));
    await logIn("not it");
    expect((await screen.findByRole("alert")).textContent).toBe(
      "Too many attempts; wait a while and try again. (auth: too many attempts; try again in 4s)",
    );
  });

  it("asks Status again, rather than show an error, when no admin password is set", async () => {
    const status = vi.fn(() => ({ needed: false, passwordSet: true }));
    renderApp(LOGGED_OUT, {
      setup: { status },
      ...refusing(Code.FailedPrecondition, "auth: no admin password is set"),
    });
    await logIn("correct horse");
    await vi.waitFor(() => expect(status).toHaveBeenCalledTimes(2));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("after a password change, says why it asks to log in again", async () => {
    location.hash = "#/settings";
    renderApp({ setupNeeded: false, passwordSet: true, loggedIn: true });
    await screen.findByRole("heading", { name: "Change the password" });
    await fireEvent.input(screen.getByLabelText("Current password"), { target: { value: "old password" } });
    await fireEvent.input(screen.getByLabelText("New password"), { target: { value: "new password" } });
    await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: "new password" } });
    await fireEvent.click(screen.getByRole("button", { name: "Change the password" }));
    await screen.findByRole("heading", { name: "Log in to Homestead" });
    expect(screen.getByRole("status").textContent).toBe(
      "The password was changed, which ended every session. Log in with the new password.",
    );
  });
});
