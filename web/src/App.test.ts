import { create } from "@bufbuild/protobuf";
import { Code, ConnectError, type Transport } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi, type Mock } from "vitest";
import App from "./App.svelte";
import { NodesServiceWatchResponseSchema } from "./gen/homestead/v1/public_pb";
import { createClients, UNARY_TIMEOUT_MS } from "./lib/api";
import { RECONNECT_DELAY_MS } from "./lib/watch";
import { held } from "./testing/dialog";
import {
  fixtureSnapshot,
  fixtureTransport,
  snapshotThenHold,
  TOKEN_REFUSED_WHILE_OPEN,
  type FixtureOverrides,
  type FixtureStart,
} from "./testing/fixtures";

// inner, which tells settled the name of each unary call's method once the
// call has its answer or its error, just before its caller has it.
function settling(inner: Transport, settled: (method: string) => void): Transport {
  return {
    async unary(method, signal, timeoutMs, header, input, contextValues) {
      try {
        return await inner.unary(method, signal, timeoutMs, header, input, contextValues);
      } finally {
        settled(method.name);
      }
    },
    stream: (method, signal, timeoutMs, header, input, contextValues) =>
      inner.stream(method, signal, timeoutMs, header, input, contextValues),
  };
}

function renderApp(start: FixtureStart, overrides: FixtureOverrides = {}, settled: (method: string) => void = () => {}) {
  return render(App, { props: { clients: createClients(settling(fixtureTransport(start, overrides), settled)) } });
}

// Resolves once a call of method has its answer, as settled heard, and all
// that the page does with it has run.
async function answered(settled: Mock, method: string): Promise<void> {
  await vi.waitFor(() => expect(settled).toHaveBeenCalledWith(method));
  await new Promise((resolve) => setTimeout(resolve, 0));
}

const LOGGED_IN: FixtureStart = { setupNeeded: false, passwordSet: true, loggedIn: true };
const LOGGED_OUT: FixtureStart = { setupNeeded: false, passwordSet: true, loggedIn: false };
const RESET: FixtureStart = { setupNeeded: true, passwordSet: true, loggedIn: false };
const OPEN: FixtureStart = { setupNeeded: false, passwordSet: false, loggedIn: false };

const PASSWORD_SET = "The password is set. Log in with it.";
const SET_ELSEWHERE =
  "A password was set elsewhere first. If it wasn't yours, run homestead reset-password on a node: it prints a setup code to set a new one.";

const LOGGED_OUT_NOTE = "You are logged out.";
const PASSWORD_CHANGED = "The password was changed, which ended every session. Log in with the new password.";

const loginHeading = () => screen.findByRole("heading", { name: "Log in to Homestead" });
const logOutButton = () => screen.getByRole("button", { name: "Log out" });
const passwordSection = () => screen.getByRole("region", { name: "Change the password" });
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
      "1 node offline · 1 node missing the data key · 1 Doctor problem",
    );
    expect(screen.getByRole("navigation").textContent?.replace(/\s+/g, " ").trim()).toBe("Overview Nodes Containers Images Storage Doctor Settings");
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

  // A Watch override whose nth stream ends Unauthenticated once ends[n]
  // resolves, as the daemon ends a session's stream when the session ends:
  // which can reach the page before the answer of the call that ended it. A
  // stream past ends holds until the page ends it.
  function watchUntilSessionsEnd(...ends: Promise<void>[]): FixtureOverrides["nodes"] {
    let streams = 0;
    return {
      async *watch(_req, ctx) {
        const ended = ends[streams++];
        if (ended === undefined) {
          yield* snapshotThenHold(fixtureSnapshot(), ctx.signal);
          return;
        }
        yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } });
        await ended;
        throw new ConnectError("no valid session", Code.Unauthenticated);
      },
    };
  }

  async function fillPasswordChange(current = "old password"): Promise<void> {
    await fireEvent.input(await screen.findByLabelText("Current password"), { target: { value: current } });
    await fireEvent.input(screen.getByLabelText("New password"), { target: { value: "new password" } });
    await fireEvent.input(screen.getByLabelText("New password, again"), { target: { value: "new password" } });
  }

  async function changePassword(current?: string): Promise<void> {
    await fillPasswordChange(current);
    await fireEvent.click(screen.getByRole("button", { name: "Change the password" }));
  }

  async function logIn(): Promise<void> {
    await loginHeading();
    await fireEvent.input(screen.getByLabelText("Password"), { target: { value: "correct horse" } });
    await fireEvent.click(screen.getByRole("button", { name: "Log in" }));
    await screen.findByRole("banner");
  }

  it("logs out to Login, saying so", async () => {
    renderApp(LOGGED_IN);
    await screen.findByRole("banner");
    await fireEvent.click(logOutButton());
    await loginHeading();
    expect(screen.getByText(LOGGED_OUT_NOTE)).toBeTruthy();
  });

  it("logs out to Login, saying so, when Watch ends Unauthenticated before Logout answers", async () => {
    const sessionEnded = held<void>();
    const logout = held<object>();
    const settled = vi.fn();
    renderApp(
      LOGGED_IN,
      {
        nodes: watchUntilSessionsEnd(sessionEnded.promise),
        auth: {
          logout: () => {
            sessionEnded.resolve();
            return logout.promise;
          },
        },
      },
      settled,
    );
    await screen.findByRole("banner");
    await fireEvent.click(logOutButton());
    await loginHeading();
    expect(screen.getByText(LOGGED_OUT_NOTE)).toBeTruthy();
    logout.resolve({});
    await answered(settled, "Logout");
    expect(screen.getByText(LOGGED_OUT_NOTE)).toBeTruthy();
  });

  it("leads from a password change to Login, saying why", async () => {
    location.hash = "#/settings";
    renderApp(LOGGED_IN);
    await changePassword();
    await loginHeading();
    expect(screen.getByText(PASSWORD_CHANGED)).toBeTruthy();
  });

  it("leads from a password change to Login, saying why, when Watch ends Unauthenticated before the change answers", async () => {
    location.hash = "#/settings";
    const sessionEnded = held<void>();
    const change = held<object>();
    const settled = vi.fn();
    renderApp(
      LOGGED_IN,
      {
        nodes: watchUntilSessionsEnd(sessionEnded.promise),
        auth: {
          changePassword: () => {
            sessionEnded.resolve();
            return change.promise;
          },
        },
      },
      settled,
    );
    await changePassword();
    await loginHeading();
    expect(screen.getByText(PASSWORD_CHANGED)).toBeTruthy();
    change.resolve({});
    await answered(settled, "ChangePassword");
    expect(screen.getByText(PASSWORD_CHANGED)).toBeTruthy();
  });

  it("stays on Settings, saying why, when the current password is wrong", async () => {
    location.hash = "#/settings";
    renderApp(LOGGED_IN, {
      auth: {
        changePassword: () => {
          throw new ConnectError("auth: wrong password", Code.PermissionDenied);
        },
      },
    });
    await changePassword("not it at all");
    expect((await within(passwordSection()).findByRole("alert")).textContent).toBe(
      "The current password is wrong. (auth: wrong password)",
    );
    expect(screen.getByRole("heading", { name: "Settings" })).toBeTruthy();
    expect(logOutButton()).toHaveProperty("disabled", false);
  });

  it("says nothing of a logout that failed when the session ends later", async () => {
    const sessionEnded = held<void>();
    renderApp(LOGGED_IN, {
      nodes: watchUntilSessionsEnd(sessionEnded.promise),
      auth: {
        logout: () => {
          throw new ConnectError("no leader is known", Code.Unavailable);
        },
      },
    });
    await screen.findByRole("banner");
    await fireEvent.click(logOutButton());
    expect((await screen.findByRole("alert")).textContent).toBe(
      "No leader is known, so the cluster cannot do this now. (no leader is known)",
    );
    sessionEnded.resolve();
    await loginHeading();
    expect(screen.queryByText(LOGGED_OUT_NOTE)).toBeNull();
  });

  it("disables Log out while a password change is in flight", async () => {
    location.hash = "#/settings";
    const change = held<object>();
    renderApp(LOGGED_IN, { auth: { changePassword: () => change.promise } });
    await changePassword();
    expect(logOutButton()).toHaveProperty("disabled", true);
    change.resolve({});
    await loginHeading();
    expect(screen.getByText(PASSWORD_CHANGED)).toBeTruthy();
  });

  it("disables the password change while Log out is in flight, and refuses one sent anyway", async () => {
    location.hash = "#/settings";
    const logout = held<object>();
    const changePasswordCalls = vi.fn(() => ({}));
    renderApp(LOGGED_IN, { auth: { logout: () => logout.promise, changePassword: changePasswordCalls } });
    await fillPasswordChange();
    await fireEvent.click(logOutButton());
    const submit = within(passwordSection()).getByRole("button", { name: "Change the password" });
    expect(submit).toHaveProperty("disabled", true);
    // A submit that gets past the disabled button, as no user's can.
    const form = submit.closest("form");
    if (form === null) throw new Error("the password change has no form");
    await fireEvent.submit(form);
    expect((await within(passwordSection()).findByRole("alert")).textContent).toContain(
      "a call that ends the session is in flight already",
    );
    expect(changePasswordCalls).not.toHaveBeenCalled();
    logout.resolve({});
    await loginHeading();
    expect(screen.getByText(LOGGED_OUT_NOTE)).toBeTruthy();
  });

  it("leaves the next session's Frame alone when the call that ended the last one answers late", async () => {
    const sessionEnded = held<void>();
    const logout = held<object>();
    const settled = vi.fn();
    renderApp(
      LOGGED_IN,
      {
        nodes: watchUntilSessionsEnd(sessionEnded.promise),
        auth: {
          logout: () => {
            sessionEnded.resolve();
            return logout.promise;
          },
        },
      },
      settled,
    );
    await screen.findByRole("banner");
    await fireEvent.click(logOutButton());
    await logIn();
    logout.resolve({});
    await answered(settled, "Logout");
    expect(screen.queryByRole("heading", { name: "Log in to Homestead" })).toBeNull();
    expect(logOutButton()).toHaveProperty("disabled", false);
  });

  it("frees the next session's Log out and password change once a Logout that never answers runs out of time", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    location.hash = "#/settings";
    const sessionEnded = held<void>();
    renderApp(LOGGED_IN, {
      nodes: watchUntilSessionsEnd(sessionEnded.promise),
      auth: {
        logout: () => {
          sessionEnded.resolve();
          return held<object>().promise; // never answers
        },
      },
    });
    await screen.findByRole("banner");
    await fireEvent.click(logOutButton());
    await logIn();
    const submit = () => within(passwordSection()).getByRole("button", { name: "Change the password" });
    expect(logOutButton()).toHaveProperty("disabled", true);
    expect(submit()).toHaveProperty("disabled", true);
    await vi.advanceTimersByTimeAsync(UNARY_TIMEOUT_MS);
    expect(logOutButton()).toHaveProperty("disabled", false);
    expect(submit()).toHaveProperty("disabled", false);
  });

  it("says nothing of the last session's logout when the next session ends on its own", async () => {
    const firstEnded = held<void>();
    const secondEnded = held<void>();
    renderApp(LOGGED_IN, {
      nodes: watchUntilSessionsEnd(firstEnded.promise, secondEnded.promise),
      auth: {
        logout: () => {
          firstEnded.resolve();
          return held<object>().promise; // never answers
        },
      },
    });
    await screen.findByRole("banner");
    await fireEvent.click(logOutButton());
    await logIn();
    secondEnded.resolve();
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

  it("goes to Login, saying a password is set, once the call that set it answers, though Watch ends Unauthenticated first", async () => {
    const complete = held<object>();
    const passwordSet = held<void>();
    renderApp(OPEN, {
      setup: {
        complete: () => {
          passwordSet.resolve();
          return complete.promise;
        },
      },
      nodes: {
        async *watch() {
          yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } });
          await passwordSet.promise;
          throw new ConnectError("no valid session", Code.Unauthenticated);
        },
      },
    });
    await screen.findByRole("banner");
    await setPassword("correct horse");
    await vi.waitFor(() => expect(screen.getByText("Live updates stopped", { exact: false })).toBeTruthy());
    expect(screen.queryByRole("heading", { name: "Log in to Homestead" })).toBeNull();
    complete.resolve({});
    await loginHeading();
    expect(screen.getByText(PASSWORD_SET)).toBeTruthy();
  });

  it("goes to Login, saying a password was set elsewhere first, when Watch ends Unauthenticated with no call of the page's setting one", async () => {
    renderApp(OPEN, {
      nodes: {
        async *watch() {
          yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } });
          throw new ConnectError("no valid session", Code.Unauthenticated);
        },
      },
    });
    await loginHeading();
    expect(screen.getByText(SET_ELSEWHERE)).toBeTruthy();
    expect(screen.queryByText(PASSWORD_SET)).toBeNull();
  });

  it("goes to Login, saying a password was set elsewhere first, when Complete finds one set", async () => {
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
    expect(screen.getByText(SET_ELSEWHERE)).toBeTruthy();
    expect(screen.queryByText(PASSWORD_SET)).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("goes to Login, saying a password was set elsewhere first, when Watch ends Unauthenticated and the page's own call then fails", async () => {
    const passwordSet = held<void>();
    renderApp(OPEN, {
      setup: {
        complete: async () => {
          passwordSet.resolve();
          await new Promise((resolve) => setTimeout(resolve, 10));
          throw new ConnectError("no leader is known", Code.Unavailable);
        },
      },
      nodes: {
        async *watch() {
          yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } });
          await passwordSet.promise;
          throw new ConnectError("no valid session", Code.Unauthenticated);
        },
      },
    });
    await screen.findByRole("banner");
    await setPassword("correct horse");
    await loginHeading();
    expect(screen.getByText(SET_ELSEWHERE)).toBeTruthy();
  });

  it("shows the cluster's refusal to make a token, which needs a password first", async () => {
    location.hash = "#/settings";
    renderApp(OPEN);
    await screen.findByRole("heading", { name: "Settings" });
    await fireEvent.input(screen.getByLabelText("Token name"), { target: { value: "laptop" } });
    await fireEvent.click(screen.getByRole("button", { name: "Create the token" }));
    expect((await screen.findByRole("alert")).textContent).toBe(TOKEN_REFUSED_WHILE_OPEN);
    expect(screen.queryByRole("dialog")).toBeNull();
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
