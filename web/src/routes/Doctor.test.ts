import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromMs } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  ClusterSnapshotSchema,
  DoctorCheckSchema,
  FixOutcome,
  FixRunSchema,
  NodeSchema,
  type FixRun,
  type NodesServiceFixRunRequest,
  type NodesServiceRunFixRequest,
  type ClusterSnapshot,
  type DoctorCheck,
  type Node,
} from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import {
  eligibleNode,
  type FixtureOverrides,
  fixtureSnapshot,
  fixtureTransport,
  LEADER_VERSION,
  leaderNode,
  PODMAN_INSTALL,
  snapshotThenHold,
} from "../testing/fixtures";

function renderDoctor(snapshot: ClusterSnapshot = fixtureSnapshot(), nodes: FixtureOverrides["nodes"] = {}) {
  location.hash = "#/doctor";
  const transport = fixtureTransport(undefined, {
    nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal), ...nodes },
  });
  render(App, { props: { clients: createClients(transport) } });
}

function snapshotOf(...nodes: Node[]): ClusterSnapshot {
  return create(ClusterSnapshotSchema, { nodes, leaderId: leaderNode().id });
}

function withChecks(node: Node, checks: DoctorCheck[]): Node {
  return create(NodeSchema, { ...node, checks });
}

afterEach(() => {
  location.hash = "";
  vi.useRealTimers();
});

const GARAGE = eligibleNode();
const ACCOUNT = "pat";

const garage = () => screen.getByRole("region", { name: "pi-garage" });
const click = (name: string) => fireEvent.click(within(garage()).getByRole("button", { name }));

function run(fields: MessageInitShape<typeof FixRunSchema>): FixRun {
  return create(FixRunSchema, {
    check: "Podman",
    commands: PODMAN_INSTALL,
    started: timestampFromMs(1_000),
    ...fields,
  });
}

// A node that answers RunFix with each outcome in turn, and FixRun with each
// run in turn, then the last again: undefined is no run, and an error fails
// the call; and the requests it was sent.
function fixNode(outcomes: Array<FixOutcome | ConnectError>, runs: Array<FixRun | undefined | ConnectError> = []) {
  const runFixes: NodesServiceRunFixRequest[] = [];
  const polls: NodesServiceFixRunRequest[] = [];
  const nodes: FixtureOverrides["nodes"] = {
    runFix: (req) => {
      runFixes.push(req);
      const outcome = outcomes[Math.min(runFixes.length, outcomes.length) - 1]!;
      if (outcome instanceof ConnectError) throw outcome;
      const named = outcome === FixOutcome.PASSWORD_NEEDED || outcome === FixOutcome.PASSWORD_REFUSED;
      return { outcome, account: named ? ACCOUNT : "" };
    },
    fixRun: (req) => {
      polls.push(req);
      const answer = runs[Math.min(polls.length, runs.length) - 1];
      if (answer instanceof ConnectError) throw answer;
      return { run: answer };
    },
  };
  return { nodes, runFixes, polls };
}

// The text of the element that says exactly this, with its markup ignored.
const says = (text: string) => (_: string, el: Element | null) =>
  el !== null && el.children.length > 0 && el.textContent?.replace(/\s+/g, " ").trim() === text;

async function openConfirmation() {
  await screen.findByRole("heading", { name: "Doctor" });
  await click("Run on pi-garage");
}

async function confirm() {
  await openConfirmation();
  await click("Run");
}

describe("Doctor", () => {
  it("puts a node with a failing check first, and shows the fix of each failure", async () => {
    renderDoctor();
    await screen.findByRole("heading", { name: "Doctor" });
    const names = screen.getAllByRole("heading", { level: 2 }).map((h) => h.textContent);
    expect(names).toEqual(["pi-garage", "nuc-office", "pi-attic"]);
    const garage = screen.getByRole("region", { name: "pi-garage" });
    expect(within(garage).getByText("not installed")).toBeTruthy();
    expect(within(garage).getByText("sudo apt install podman").tagName).toBe("CODE");
    expect(within(garage).getByRole("img", { name: "failed" })).toBeTruthy();
    const leader = screen.getByRole("region", { name: "nuc-office" });
    expect(within(leader).getAllByRole("img", { name: "passed" })).toHaveLength(2);
    expect(within(leader).queryByRole("code")).toBeNull();
  });

  it("shows an offline node as offline, with none of its last results", async () => {
    renderDoctor();
    await screen.findByRole("heading", { name: "Doctor" });
    const attic = screen.getByRole("region", { name: "pi-attic" });
    expect(within(attic).getByText(/^offline since /)).toBeTruthy();
    expect(within(attic).queryByText("Podman")).toBeNull();
    expect(within(attic).queryByText("sudo apt install podman")).toBeNull();
  });

  it("shows a note as a note, with what it says as plain text, not as a pass or a failure", async () => {
    // As a node that is not Linux reports it (podman.engine.Checks).
    const note = create(DoctorCheckSchema, {
      name: "Linux",
      ok: false,
      found: "darwin",
      fix: "containers run on Linux nodes only, for now",
      note: true,
    });
    renderDoctor(snapshotOf(leaderNode(), withChecks(eligibleNode(), [note])));
    await screen.findByRole("heading", { name: "Doctor" });
    const garage = screen.getByRole("region", { name: "pi-garage" });
    expect(within(garage).getByRole("img", { name: "note" })).toBeTruthy();
    expect(within(garage).queryByRole("img", { name: "failed" })).toBeNull();
    expect(within(garage).queryByRole("img", { name: "passed" })).toBeNull();
    const says = within(garage).getByText("containers run on Linux nodes only, for now");
    expect(says.closest("code")).toBeNull();
    // A note is not a problem, so no node comes first for it.
    const names = screen.getAllByRole("heading", { level: 2 }).map((h) => h.textContent);
    expect(names).toEqual(["nuc-office", "pi-garage"]);
  });

  it("shows two checks of one name, as a node may send them", async () => {
    const podman = (found: string) => create(DoctorCheckSchema, { name: "Podman", ok: true, found });
    renderDoctor(snapshotOf(withChecks(leaderNode(), [podman("5.4.2"), podman("5.4.1")])));
    await screen.findByRole("heading", { name: "Doctor" });
    const leader = screen.getByRole("region", { name: "nuc-office" });
    expect(within(leader).getAllByText("Podman")).toHaveLength(2);
    expect(within(leader).getByText("5.4.2")).toBeTruthy();
    expect(within(leader).getByText("5.4.1")).toBeTruthy();
  });

  it("says when a connected node has reported no checks yet", async () => {
    renderDoctor(snapshotOf(withChecks(leaderNode(), [])));
    await screen.findByRole("heading", { name: "Doctor" });
    expect(screen.getByText("No results yet.")).toBeTruthy();
  });

  it("shows each node's short version in its heading, with the full version as its title, or that it is unknown", async () => {
    renderDoctor();
    await screen.findByRole("heading", { name: "Doctor" });
    const leader = screen.getByRole("region", { name: "nuc-office" });
    const shown = within(leader).getByText("1e615bf");
    expect(shown.getAttribute("title")).toBe(LEADER_VERSION);
    const unknown = within(garage()).getByText("version unknown");
    expect(unknown.getAttribute("title")).toBeNull();
    // The version is beside the name: the heading is still the name alone.
    expect(within(leader).getByRole("heading", { level: 2 }).textContent).toBe("nuc-office");
  });
});

describe("Doctor, running a fix", () => {
  it("gives a failed check with commands a button, and none else", async () => {
    const noCommands = create(DoctorCheckSchema, { name: "systemd", ok: false, found: "none", fix: "install it" });
    renderDoctor(snapshotOf(leaderNode(), withChecks(GARAGE, [GARAGE.checks[0]!, noCommands])));
    await screen.findByRole("heading", { name: "Doctor" });
    expect(within(garage()).getAllByRole("button")).toHaveLength(1);
    expect(within(garage()).getByRole("button", { name: "Run on pi-garage" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Run on nuc-office" })).toBeNull();
  });

  it("lists the commands for confirmation, and calls nothing when declined", async () => {
    const { nodes, runFixes } = fixNode([FixOutcome.STARTED]);
    renderDoctor(fixtureSnapshot(), nodes);
    await openConfirmation();
    expect(within(garage()).getByText(says("Run these commands on pi-garage?"))).toBeTruthy();
    for (const command of PODMAN_INSTALL) expect(within(garage()).getByText(command)).toBeTruthy();
    await click("Cancel");
    expect(runFixes).toEqual([]);
    expect(within(garage()).getByRole("button", { name: "Run on pi-garage" })).toBeTruthy();
  });

  it("calls RunFix with the node's id and the check's name once confirmed", async () => {
    const { nodes, runFixes } = fixNode([FixOutcome.STARTED], [run({})]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText("running");
    expect(runFixes).toHaveLength(1);
    expect(runFixes[0]).toMatchObject({ nodeId: GARAGE.id, check: "Podman", password: "" });
  });

  it("asks for the account's password when sudo needs it, and sends it with the next RunFix", async () => {
    const { nodes, runFixes } = fixNode([FixOutcome.PASSWORD_NEEDED, FixOutcome.STARTED], [run({})]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText(says("pi-garage's Homestead runs as pat, and sudo needs its password."));
    await fireEvent.input(within(garage()).getByLabelText(/sudo needs its password/), { target: { value: "hunter2" } });
    await click("Run");
    await within(garage()).findByText("running");
    expect(runFixes.map((r) => r.password)).toEqual(["", "hunter2"]);
  });

  it("says sudo refused a password, and keeps the field to ask again", async () => {
    const { nodes } = fixNode([FixOutcome.PASSWORD_NEEDED, FixOutcome.PASSWORD_REFUSED]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await fireEvent.input(await within(garage()).findByLabelText(/sudo needs its password/), {
      target: { value: "wrong" },
    });
    await click("Run");
    await within(garage()).findByText("sudo refused that password.");
    expect(within(garage()).getByLabelText(/sudo needs its password/)).toBeTruthy();
  });

  it("shows sudo's own words as an error, and does not ask for a password again", async () => {
    const words = "pat is not in the sudoers file.";
    const { nodes } = fixNode([FixOutcome.PASSWORD_NEEDED, new ConnectError(words, Code.Internal)]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await fireEvent.input(await within(garage()).findByLabelText(/sudo needs its password/), {
      target: { value: "secret" },
    });
    await click("Run");
    expect((await within(garage()).findByRole("alert")).textContent).toContain(words);
    expect(within(garage()).queryByLabelText(/sudo needs its password/)).toBeNull();
  });

  it("does not send a password again after the call that carried it failed", async () => {
    const { nodes, runFixes } = fixNode([
      FixOutcome.PASSWORD_NEEDED,
      new ConnectError("pat is not in the sudoers file.", Code.Internal),
      FixOutcome.STARTED,
    ], [run({})]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await fireEvent.input(await within(garage()).findByLabelText(/sudo needs its password/), {
      target: { value: "secret" },
    });
    await click("Run");
    await within(garage()).findByRole("alert");
    await click("Run on pi-garage");
    await click("Run");
    await within(garage()).findByText("running");
    expect(runFixes.map((r) => r.password)).toEqual(["", "secret", ""]);
  });

  it("shows an offline node's own error", async () => {
    const { nodes } = fixNode([new ConnectError("pi-garage is offline", Code.Unavailable)]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    expect((await within(garage()).findByRole("alert")).textContent).toBe(
      "The node or the cluster's leader cannot be reached now. (pi-garage is offline)",
    );
  });

  it("polls FixRun every second, shows the output, then finished, and stops polling", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { nodes, polls } = fixNode(
      [FixOutcome.STARTED],
      [
        run({ output: "$ apt-get update\n" }),
        run({ output: "$ apt-get update\nHit:1\n" }),
        run({ output: "$ apt-get update\nHit:1\ndone\n", ended: timestampFromMs(5_000) }),
      ],
    );
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText("running");
    expect(within(garage()).getByText(/\$ apt-get update/)).toBeTruthy();
    await vi.advanceTimersByTimeAsync(1000);
    await within(garage()).findByText(/Hit:1/);
    await vi.advanceTimersByTimeAsync(1000);
    await within(garage()).findByText("finished");
    expect(within(garage()).getByText(/done/)).toBeTruthy();
    const calls = polls.length;
    expect(polls[0]).toMatchObject({ nodeId: GARAGE.id });
    await vi.advanceTimersByTimeAsync(5000);
    expect(polls).toHaveLength(calls);
  });

  it("shows a failed run's exit code", async () => {
    const { nodes } = fixNode([FixOutcome.STARTED], [run({ exitCode: 100, ended: timestampFromMs(5_000) })]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText("failed with exit code 100");
  });

  it("shows a run's error, when it ended with no exit code", async () => {
    const { nodes } = fixNode(
      [FixOutcome.STARTED],
      [run({ exitCode: -1, error: "stopped at its 30-minute limit", ended: timestampFromMs(5_000) })],
    );
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText("stopped at its 30-minute limit");
    expect(within(garage()).queryByText(/exit code/)).toBeNull();
  });

  it("shows the run already going when the node is busy", async () => {
    const { nodes } = fixNode([FixOutcome.BUSY], [run({ check: "Podman", output: "$ apt-get update\n" })]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText(says("A run is going on pi-garage already."));
    await within(garage()).findByText("running");
    expect(within(garage()).getByText(/\$ apt-get update/)).toBeTruthy();
  });

  it("says a run is going already only while it goes on, then shows its end as any run's", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { nodes } = fixNode(
      [FixOutcome.BUSY],
      [run({ output: "$ apt-get update\n" }), run({ output: "$ apt-get update\ndone\n", ended: timestampFromMs(5_000) })],
    );
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText(says("A run is going on pi-garage already."));
    await vi.advanceTimersByTimeAsync(1000);
    await within(garage()).findByText("finished");
    expect(within(garage()).queryByText(says("A run is going on pi-garage already."))).toBeNull();
  });

  it("stops following when the node has no run now, says so, and offers the fix again", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { nodes, polls } = fixNode([FixOutcome.STARTED], [run({ output: "$ apt-get update\n" }), undefined]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText("running");
    await vi.advanceTimersByTimeAsync(1000);
    await within(garage()).findByText(says("pi-garage has no run now; its Homestead may have restarted"));
    expect(within(garage()).queryByText("running")).toBeNull();
    // What was read of the run stays shown.
    expect(within(garage()).getByText(/\$ apt-get update/)).toBeTruthy();
    expect(within(garage()).getByRole("button", { name: "Run on pi-garage" }).hasAttribute("disabled")).toBe(false);
    const calls = polls.length;
    await vi.advanceTimersByTimeAsync(5000);
    expect(polls).toHaveLength(calls);
  });

  it("says it can't tell how the run is going once asking fails, and no longer says running", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { nodes, polls } = fixNode(
      [FixOutcome.STARTED],
      [run({ output: "$ apt-get update\n" }), new ConnectError("pi-garage is offline", Code.Unavailable)],
    );
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText("running");
    await vi.advanceTimersByTimeAsync(1000);
    expect((await within(garage()).findByRole("alert")).textContent).toBe(
      "can't tell how the run is going: The node or the cluster's leader cannot be reached now. (pi-garage is offline)",
    );
    expect(within(garage()).queryByText("running")).toBeNull();
    expect(within(garage()).getByText(/\$ apt-get update/)).toBeTruthy();
    expect(within(garage()).getByRole("button", { name: "Run on pi-garage" }).hasAttribute("disabled")).toBe(false);
    const calls = polls.length;
    await vi.advanceTimersByTimeAsync(5000);
    expect(polls).toHaveLength(calls);
  });

  it("stops polling when the page leaves the Doctor", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { nodes, polls } = fixNode([FixOutcome.STARTED], [run({})]);
    renderDoctor(fixtureSnapshot(), nodes);
    await confirm();
    await within(garage()).findByText("running");
    location.hash = "#/";
    await screen.findByRole("heading", { name: "Overview" });
    const calls = polls.length;
    await vi.advanceTimersByTimeAsync(5000);
    expect(polls).toHaveLength(calls);
  });
});
