import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "./App.svelte";
import { NodesServiceWatchResponseSchema } from "./gen/homestead/v1/public_pb";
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

const PASSWORD_SET = "The password is set. Log in with it.";

const LOGGED_OUT_NOTE = "You are logged out.";
const PASSWORD_CHANGED = "The password was changed, which ended every session. Log in with the new password.";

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
    expect(screen.getByText(PASSWORD_SET)).toBeTruthy();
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

  // A Watch stream that ends Unauthenticated once ended resolves, as the
  // daemon ends a session's stream when the session ends: which can reach
  // the page before the answer of the call that ended it.
  function watchUntilSessionEnds(ended: Promise<void>): FixtureOverrides["nodes"] {
    return {
      async *watch() {
        yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } });
        await ended;
        throw new ConnectError("no valid session", Code.Unauthenticated);
      },
    };
  }

  async function changePassword(): Promise<void> {
    await fireEvent.input(await screen.findByLabelText("Current password"), { target: { value: "old password" } });
    await fireEvent.input(screen.getByLabelText("New password"), { target: { value: "new password" } });
    await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: "new password" } });
    await fireEvent.click(screen.getByRole("button", { name: "Change the password" }));
  }

  it("logs out to Login, saying so", async () => {
    renderApp(LOGGED_IN);
    await screen.findByRole("banner");
    await fireEvent.click(screen.getByRole("button", { name: "Log out" }));
    await loginHeading();
    expect(screen.getByText(LOGGED_OUT_NOTE)).toBeTruthy();
  });

  it("logs out to Login, saying so, when Watch ends Unauthenticated before Logout answers", async () => {
    const sessionEnded = held<void>();
    const logout = held<object>();
    renderApp(LOGGED_IN, {
      nodes: watchUntilSessionEnds(sessionEnded.promise),
      auth: {
        logout: () => {
          sessionEnded.resolve();
          return logout.promise;
        },
      },
    });
    await screen.findByRole("banner");
    await fireEvent.click(screen.getByRole("button", { name: "Log out" }));
    await loginHeading();
    expect(screen.getByText(LOGGED_OUT_NOTE)).toBeTruthy();
    logout.resolve({});
    await new Promise((resolve) => setTimeout(resolve, 0)); // the late answer lands
    expect(screen.getByText(LOGGED_OUT_NOTE)).toBeTruthy();
  });

  it("leads from a password change to Login, saying why, when Watch ends Unauthenticated before the change answers", async () => {
    location.hash = "#/settings";
    const sessionEnded = held<void>();
    const change = held<object>();
    renderApp(LOGGED_IN, {
      nodes: watchUntilSessionEnds(sessionEnded.promise),
      auth: {
        changePassword: () => {
          sessionEnded.resolve();
          return change.promise;
        },
      },
    });
    await changePassword();
    await loginHeading();
    expect(screen.getByText(PASSWORD_CHANGED)).toBeTruthy();
    change.resolve({});
    await new Promise((resolve) => setTimeout(resolve, 0)); // the late answer lands
    expect(screen.getByText(PASSWORD_CHANGED)).toBeTruthy();
  });

  it("says nothing of a logout that failed when the session ends later", async () => {
    const sessionEnded = held<void>();
    renderApp(LOGGED_IN, {
      nodes: watchUntilSessionEnds(sessionEnded.promise),
      auth: {
        logout: () => {
          throw new ConnectError("no leader is known", Code.Unavailable);
        },
      },
    });
    await screen.findByRole("banner");
    await fireEvent.click(screen.getByRole("button", { name: "Log out" }));
    expect((await screen.findByRole("alert")).textContent).toBe(
      "No leader is known, so the cluster cannot do this now. (no leader is known)",
    );
    sessionEnded.resolve();
    await loginHeading();
    expect(screen.queryByText(LOGGED_OUT_NOTE)).toBeNull();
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

  it("sets the first password from the banner, then asks to log in with it", async () => {
    renderApp(OPEN);
    await screen.findByRole("banner");
    await setPassword("correct horse");
    await loginHeading();
    expect(screen.getByText(PASSWORD_SET)).toBeTruthy();
    await fireEvent.input(screen.getByLabelText("Password"), { target: { value: "correct horse" } });
    await fireEvent.click(screen.getByRole("button", { name: "Log in" }));
    expect(await screen.findByRole("button", { name: "Log out" })).toBeTruthy();
    expect(openBanner()).toBeNull();
  });

  it("goes to Login, saying a password is set, when Watch ends Unauthenticated, even before the call that set it answers", async () => {
    renderApp(OPEN, {
      nodes: {
        async *watch() {
          yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } });
          throw new ConnectError("no valid session", Code.Unauthenticated);
        },
      },
    });
    await loginHeading();
    expect(screen.getByText(PASSWORD_SET)).toBeTruthy();
  });

  it("goes to Login, rather than show an error, when a password was set first elsewhere", async () => {
    renderApp(OPEN, {
      setup: {
        complete: () => {
          throw new ConnectError("auth: an admin password is set already", Code.FailedPrecondition);
        },
      },
    });
    await screen.findByRole("banner");
    await setPassword("correct horse");
    await loginHeading();
    expect(screen.getByText(PASSWORD_SET)).toBeTruthy();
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
