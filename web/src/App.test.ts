import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "./App.svelte";
import { createClients } from "./lib/api";
import { RECONNECT_DELAY_MS } from "./lib/state.svelte";
import { held } from "./testing/dialog";
import {
  fixtureSnapshot,
  fixtureTransport,
  snapshotThenHold,
  type FixtureOverrides,
  type FixtureStart,
} from "./testing/fixtures";

function renderApp(start: FixtureStart, overrides: FixtureOverrides = {}) {
  return render(App, { props: { clients: createClients(fixtureTransport(start, overrides)) } });
}

const LOGGED_IN: FixtureStart = { setupNeeded: false, loggedIn: true };
const LOGGED_OUT: FixtureStart = { setupNeeded: false, loggedIn: false };

const loginHeading = () => screen.findByRole("heading", { name: "Log in to Homestead" });

afterEach(() => {
  location.hash = "";
  vi.useRealTimers();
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

  it("asks Status again when Complete finds no setup code waiting, as when setup finished elsewhere", async () => {
    let needed = true;
    renderApp(
      { setupNeeded: true, loggedIn: false },
      {
        setup: {
          status: () => ({ needed }),
          complete: () => {
            needed = false;
            throw new ConnectError("no setup code is waiting to be used", Code.FailedPrecondition);
          },
        },
      },
    );
    await screen.findByRole("heading", { name: "Set up Homestead" });
    await fireEvent.input(screen.getByLabelText("Setup code"), { target: { value: "abcd2345" } });
    await fireEvent.input(screen.getByLabelText("New password"), { target: { value: "correct horse" } });
    await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: "correct horse" } });
    await fireEvent.click(screen.getByRole("button", { name: "Set the password" }));
    expect(await loginHeading()).toBeTruthy();
  });

  it("logs out to Login", async () => {
    renderApp(LOGGED_IN);
    await screen.findByRole("banner");
    await fireEvent.click(screen.getByRole("button", { name: "Log out" }));
    await loginHeading();
    expect(screen.getByText("You are logged out.")).toBeTruthy();
  });
});

describe("once App is destroyed", () => {
  function counting(watch: () => void): FixtureOverrides["nodes"] {
    return {
      async *watch(_req, ctx) {
        watch();
        yield* snapshotThenHold(fixtureSnapshot(), ctx.signal);
      },
    };
  }

  it("starts no store when SetupService.Status answers late", async () => {
    vi.useFakeTimers();
    const status = held<{ needed: boolean }>();
    const watch = vi.fn();
    const { unmount } = renderApp(LOGGED_IN, { setup: { status: () => status.promise }, nodes: counting(watch) });
    await vi.advanceTimersByTimeAsync(0);
    unmount();
    status.resolve({ needed: false });
    await vi.advanceTimersByTimeAsync(10 * RECONNECT_DELAY_MS);
    expect(watch).not.toHaveBeenCalled();
  });

  it("starts no store when Login answers late", async () => {
    const login = held<object>();
    const watch = vi.fn(() => {
      if (watch.mock.calls.length === 1) throw new ConnectError("no valid session", Code.Unauthenticated);
    });
    const { unmount } = renderApp(LOGGED_IN, { auth: { login: () => login.promise }, nodes: counting(watch) });
    await loginHeading();
    vi.useFakeTimers();
    await fireEvent.input(screen.getByLabelText("Password"), { target: { value: "correct horse" } });
    await fireEvent.click(screen.getByRole("button", { name: "Log in" }));
    unmount();
    login.resolve({});
    await vi.advanceTimersByTimeAsync(10 * RECONNECT_DELAY_MS);
    expect(watch).toHaveBeenCalledTimes(1);
  });
});
