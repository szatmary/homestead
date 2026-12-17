import { create } from "@bufbuild/protobuf";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  ClusterSnapshotSchema,
  DoctorCheckSchema,
  NodeSchema,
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

const garage = () => screen.getByRole("region", { name: "pi-garage" });

describe("Doctor", () => {
  it("puts a node with a failing check first, and shows the fix of each failure", async () => {
    renderDoctor();
    await screen.findByRole("heading", { name: "Doctor" });
    const names = screen.getAllByRole("heading", { level: 2 }).map((h) => h.textContent);
    expect(names).toEqual(["pi-garage", "nuc-office", "pi-attic"]);
    const garage = screen.getByRole("region", { name: "pi-garage" });
    expect(within(garage).getByText("not installed")).toBeTruthy();
    expect(within(garage).getByText("install Podman 4.9 or later").closest("code")).toBeNull();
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
    expect(within(attic).queryByText("install Podman 4.9 or later")).toBeNull();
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

describe("Doctor, a fix to type at the node", () => {
  it("names the containers a check affects", async () => {
    const lowPorts = create(DoctorCheckSchema, {
      name: "Low ports",
      ok: false,
      found: "ports below 1024: web 80",
      fix: "sudo homestead fix",
      containers: ["web"],
    });
    const podman = create(DoctorCheckSchema, { name: "Podman", ok: true, found: "5.4.2" });
    renderDoctor(snapshotOf(leaderNode(), withChecks(GARAGE, [lowPorts, podman])));
    await screen.findByRole("heading", { name: "Doctor" });
    expect(within(garage()).getByText("Affects: web")).toBeTruthy();
    expect(within(garage()).getAllByText(/^Affects:/)).toHaveLength(1);
  });

  // The page copies its own text of the two commands, and only for a fix that
  // is exactly one of them: never other text a node sent.
  it("offers to copy a fix to type at the node, and says it copied", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const podman = create(DoctorCheckSchema, {
      name: "Podman",
      ok: false,
      found: "not installed",
      fix: "sudo homestead fix",
    });
    const boot = create(DoctorCheckSchema, { name: "Starts at boot", ok: false, found: "no", fix: "sudo homestead install" });
    renderDoctor(snapshotOf(leaderNode(), withChecks(GARAGE, [podman, boot])));
    await screen.findByRole("heading", { name: "Doctor" });
    expect(within(garage()).getByText("sudo homestead fix").tagName).toBe("CODE");
    const on = within(garage()).getAllByText((_, el) => el?.tagName === "SPAN" && el.textContent === "on pi-garage");
    expect(on).toHaveLength(2);
    expect(on[0]?.querySelector("bdi")?.textContent).toBe("pi-garage");
    expect(within(garage()).queryByRole("button", { name: /^Run on/ })).toBeNull();
    await fireEvent.click(within(garage()).getByRole("button", { name: "Copy the Podman fix for pi-garage" }));
    expect(writeText).toHaveBeenLastCalledWith("sudo homestead fix");
    expect((await within(garage()).findByRole("status")).textContent).toBe("Copied.");
    await fireEvent.click(within(garage()).getByRole("button", { name: "Copy the Starts at boot fix for pi-garage" }));
    expect(writeText).toHaveBeenLastCalledWith("sudo homestead install");
  });

  it("shows a node's Share folders check with the fix to type there, or, for Full Disk Access, where to give it", async () => {
    const folders = create(DoctorCheckSchema, {
      name: "Share folders",
      ok: false,
      found: "Homestead can't write /srv/media",
      fix: "sudo homestead fix",
      contained: true,
    });
    const privacy = create(DoctorCheckSchema, {
      name: "Share folders",
      ok: false,
      found: "macOS keeps Homestead from /Volumes/Media",
      fix: "System Settings › Privacy & Security › Full Disk Access: add homestead",
      contained: true,
    });
    renderDoctor(snapshotOf(withChecks(leaderNode(), [privacy]), withChecks(GARAGE, [folders])));
    await screen.findByRole("heading", { name: "Doctor" });
    expect(within(garage()).getByText("Homestead can't write /srv/media")).toBeTruthy();
    expect(within(garage()).getByText("sudo homestead fix").tagName).toBe("CODE");
    expect(within(garage()).getByRole("button", { name: "Copy the Share folders fix for pi-garage" })).toBeTruthy();
    const leader = screen.getByRole("region", { name: "nuc-office" });
    expect(within(leader).getByText("System Settings › Privacy & Security › Full Disk Access: add homestead").closest("code")).toBeNull();
    expect(within(leader).queryByRole("button")).toBeNull();
  });

  it("shows a note's fix to type at the node as a command to copy, still a note", async () => {
    // As a worker on a Mac reports Podman it needs only to store the CA.
    const podman = create(DoctorCheckSchema, {
      name: "Podman",
      ok: false,
      found: "not installed",
      fix: "sudo homestead fix",
      note: true,
      contained: true,
    });
    renderDoctor(snapshotOf(leaderNode(), withChecks(GARAGE, [podman])));
    await screen.findByRole("heading", { name: "Doctor" });
    expect(within(garage()).getByRole("img", { name: "note" })).toBeTruthy();
    expect(within(garage()).getByText("sudo homestead fix").tagName).toBe("CODE");
    expect(within(garage()).getByRole("button", { name: "Copy the Podman fix for pi-garage" })).toBeTruthy();
    const names = screen.getAllByRole("heading", { level: 2 }).map((h) => h.textContent);
    expect(names).toEqual(["nuc-office", "pi-garage"]);
  });

  it("says when it could not copy", async () => {
    const writeText = vi.fn().mockRejectedValue(new Error("not allowed"));
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const podman = create(DoctorCheckSchema, { name: "Podman", ok: false, found: "not installed", fix: "sudo homestead fix" });
    renderDoctor(snapshotOf(leaderNode(), withChecks(GARAGE, [podman])));
    await screen.findByRole("heading", { name: "Doctor" });
    await fireEvent.click(within(garage()).getByRole("button", { name: "Copy the Podman fix for pi-garage" }));
    expect((await within(garage()).findByRole("status")).textContent).toBe("Could not copy: not allowed");
  });

  it("offers no copy of a fix that is not exactly one of its two commands", async () => {
    const systemd = create(DoctorCheckSchema, {
      name: "systemd",
      ok: false,
      found: "no bus",
      fix: "sudo homestead install; Debian and Ubuntu also need dbus-user-session",
    });
    const account = create(DoctorCheckSchema, {
      name: "Account",
      ok: false,
      found: "no sub-IDs",
      fix: "add 4,194,304 to /etc/subuid and /etc/subgid",
    });
    renderDoctor(snapshotOf(leaderNode(), withChecks(GARAGE, [systemd, account])));
    await screen.findByRole("heading", { name: "Doctor" });
    expect(within(garage()).getByText("add 4,194,304 to /etc/subuid and /etc/subgid")).toBeTruthy();
    expect(within(garage()).queryByRole("button")).toBeNull();
  });
});
