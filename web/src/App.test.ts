import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, describe, expect, it } from "vitest";
import App from "./App.svelte";
import { createClients } from "./lib/api";
import { fixtureTransport, type FixtureOverrides, type FixtureStart } from "./testing/fixtures";

function renderApp(start: FixtureStart, overrides: FixtureOverrides = {}) {
  return render(App, { props: { clients: createClients(fixtureTransport(start, overrides)) } });
}

const LOGGED_IN: FixtureStart = { setupNeeded: false, loggedIn: true };
const LOGGED_OUT: FixtureStart = { setupNeeded: false, loggedIn: false };

const loginHeading = () => screen.findByRole("heading", { name: "Log in to Homestead" });

afterEach(() => {
  location.hash = "";
});

describe("routing", () => {
  it("shows Setup when SetupService.Status says setup is needed", async () => {
    renderApp({ setupNeeded: true, loggedIn: false });
    expect(await screen.findByRole("heading", { name: "Set up Homestead" })).toBeTruthy();
  });

  it("shows Login when Watch is Unauthenticated", async () => {
    renderApp(LOGGED_OUT);
    expect(await loginHeading()).toBeTruthy();
  });

  it("shows the Frame otherwise, with the cluster status in its header", async () => {
    renderApp(LOGGED_IN);
    const header = await screen.findByRole("banner");
    expect(header.textContent).toContain("Homestead");
    expect(screen.getByRole("status", { name: "Cluster status" }).textContent).toBe(
      "1 node offline · 1 node missing the data key",
    );
    expect(screen.getByRole("navigation").textContent?.replace(/\s+/g, " ").trim()).toBe("Overview Nodes Settings");
  });

  it("shows Login when any later call is Unauthenticated", async () => {
    location.hash = "#/settings";
    renderApp(LOGGED_IN, {
      tokens: {
        list: () => {
          throw new ConnectError("no valid session", Code.Unauthenticated);
        },
      },
    });
    expect(await loginHeading()).toBeTruthy();
  });

  it("says why when SetupService.Status fails, and tries again on request", async () => {
    let fail = true;
    renderApp(LOGGED_IN, {
      setup: {
        status: () => {
          if (fail) throw new ConnectError("Failed to fetch", Code.Unknown);
          return { needed: true };
        },
      },
    });
    expect((await screen.findByRole("alert")).textContent).toBe("Failed to fetch");
    fail = false;
    await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("heading", { name: "Set up Homestead" })).toBeTruthy();
  });
});

describe("the session", () => {
  it("logs in, then shows the Frame", async () => {
    renderApp(LOGGED_OUT);
    await loginHeading();
    await fireEvent.input(screen.getByLabelText("Password"), { target: { value: "correct horse" } });
    await fireEvent.click(screen.getByRole("button", { name: "Log in" }));
    expect(await screen.findByRole("banner")).toBeTruthy();
  });

  it("leads from completing setup to Login, saying the password is set", async () => {
    renderApp({ setupNeeded: true, loggedIn: false });
    await screen.findByRole("heading", { name: "Set up Homestead" });
    await fireEvent.input(screen.getByLabelText("Setup code"), { target: { value: "abcd2345" } });
    await fireEvent.input(screen.getByLabelText("New password"), { target: { value: "correct horse" } });
    await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: "correct horse" } });
    await fireEvent.click(screen.getByRole("button", { name: "Set the password" }));
    await loginHeading();
    expect(screen.getByText("The password is set. Log in with it.")).toBeTruthy();
  });

  it("logs out to Login", async () => {
    renderApp(LOGGED_IN);
    await screen.findByRole("banner");
    await fireEvent.click(screen.getByRole("button", { name: "Log out" }));
    await loginHeading();
    expect(screen.getByText("You are logged out.")).toBeTruthy();
  });

  it("leads from a password change to Login, saying why", async () => {
    location.hash = "#/settings";
    renderApp(LOGGED_IN);
    await screen.findByRole("heading", { name: "Change the password" });
    await fireEvent.input(screen.getByLabelText("Current password"), { target: { value: "old password" } });
    await fireEvent.input(screen.getByLabelText("New password"), { target: { value: "new password" } });
    await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: "new password" } });
    await fireEvent.click(screen.getByRole("button", { name: "Change the password" }));
    await loginHeading();
    expect(
      screen.getByText("The password was changed, which ended every session. Log in with the new password."),
    ).toBeTruthy();
  });
});
