import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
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

const LOGGED_IN: FixtureStart = { setupNeeded: false, passwordSet: true, loggedIn: true };
const LOGGED_OUT: FixtureStart = { setupNeeded: false, passwordSet: true, loggedIn: false };
const RESET: FixtureStart = { setupNeeded: true, passwordSet: true, loggedIn: false };
const OPEN: FixtureStart = { setupNeeded: false, passwordSet: false, loggedIn: false };

const loginHeading = () => screen.findByRole("heading", { name: "Log in to Homestead" });
const setupHeading = () => screen.findByRole("heading", { name: "Reset the password" });
const openBanner = () => screen.queryByRole("region", { name: "No password" });

afterEach(() => {
  location.hash = "";
  vi.useRealTimers();
});

describe("routing", () => {
  it("shows Setup when SetupService.Status says setup is needed", async () => {
    renderApp(RESET);
    expect(await setupHeading()).toBeTruthy();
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
    expect(await setupHeading()).toBeTruthy();
  });
});

describe("the session", () => {
  it("leads from completing setup to Login, saying the password is set", async () => {
    renderApp(RESET);
    await setupHeading();
    await fireEvent.input(screen.getByLabelText("Setup code"), { target: { value: "abcd2345" } });
    await fireEvent.input(screen.getByLabelText("New password"), { target: { value: "correct horse" } });
    await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: "correct horse" } });
    await fireEvent.click(screen.getByRole("button", { name: "Set the password" }));
    await loginHeading();
    expect(screen.getByText("The password is set. Log in with it.")).toBeTruthy();
  });

  it("asks Status again when Complete finds no setup code waiting, as when setup finished elsewhere", async () => {
    let needed = true;
    renderApp(RESET, {
        setup: {
          status: () => ({ needed }),
        complete: () => {
          needed = false;
          throw new ConnectError("no setup code is waiting to be used", Code.FailedPrecondition);
        },
      },
    });
    await setupHeading();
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

describe("a cluster with no password", () => {
  async function setPassword(password: string): Promise<void> {
    await fireEvent.click(screen.getByRole("button", { name: "Set password" }));
    const dialog = screen.getByRole("dialog", { name: "Set password" });
    await fireEvent.input(within(dialog).getByLabelText("New password"), { target: { value: password } });
    await fireEvent.input(within(dialog).getByLabelText("New password, again"), { target: { value: password } });
    await fireEvent.click(within(dialog).getByRole("button", { name: "Set password" }));
  }

  it("shows the Frame with no login, under a red banner to set one, and no Log out", async () => {
    renderApp(OPEN);
    await screen.findByRole("banner");
    const banner = openBanner();
    expect(banner?.textContent).toContain("anyone who can reach this page can manage the cluster");
    expect(within(banner as HTMLElement).getByRole("button", { name: "Set password" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Log out" })).toBeNull();
  });

  it("offers no password change in Settings, which needs the current one", async () => {
    location.hash = "#/settings";
    renderApp(OPEN);
    await screen.findByRole("heading", { name: "Settings" });
    expect(screen.queryByRole("heading", { name: "Change the password" })).toBeNull();
  });

  it("sets the first password from the banner and logs in with it, so the same page carries on", async () => {
    location.hash = "#/settings";
    renderApp(OPEN);
    await screen.findByRole("heading", { name: "Settings" });
    await setPassword("correct horse");
    await vi.waitFor(() => expect(openBanner()).toBeNull());
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByRole("button", { name: "Log out" })).toBeTruthy();
    // The session works: Settings now offers the change, and its calls pass.
    expect(screen.getByRole("heading", { name: "Change the password" })).toBeTruthy();
    expect(await screen.findByText("backup-script")).toBeTruthy();
  });

  it("asks Status again when a password was set first elsewhere, rather than show an error", async () => {
    let passwordSet = false;
    renderApp(OPEN, {
      setup: {
        status: () => ({ needed: false, passwordSet }),
        complete: () => {
          passwordSet = true;
          throw new ConnectError("auth: an admin password is set already", Code.FailedPrecondition);
        },
      },
    });
    await screen.findByRole("banner");
    await setPassword("correct horse");
    await vi.waitFor(() => expect(openBanner()).toBeNull());
    expect(screen.queryByRole("alert")).toBeNull();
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
