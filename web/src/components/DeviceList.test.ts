import { create } from "@bufbuild/protobuf";
import { render, screen, within } from "@testing-library/svelte";
import { describe, expect, it } from "vitest";
import { NodeDeviceSchema, type NodeDevice } from "../gen/homestead/v1/public_pb";
import { DeviceKind } from "../gen/homestead/v1/records_pb";
import { checkedNode } from "../lib/state.svelte";
import { fixtureDevices, leaderNode } from "../testing/fixtures";
import DeviceList from "./DeviceList.svelte";

function renderDevices(devices: NodeDevice[] = fixtureDevices()): void {
  const node = leaderNode();
  node.devices = devices;
  render(DeviceList, { props: { node: checkedNode(node) } });
}

// The row of the device or share called name.
function row(name: string): HTMLElement {
  const item = screen.getByText(name, { selector: "strong bdi" }).closest("li");
  if (item === null) throw new Error(`no row for ${name}`);
  return item;
}

// The fold of the devices that can't be used, if there is one.
function fold(): HTMLDetailsElement | null {
  return document.querySelector("details");
}

// The names of the devices listed, those under the fold or those above it.
function names(folded: boolean): (string | null)[] {
  return [...document.querySelectorAll("li")]
    .filter((li) => (li.closest("details") !== null) === folded)
    .map((li) => li.querySelector("strong")?.textContent ?? null);
}

// The text of each part of a row's status line.
function status(name: string): (string | undefined)[] {
  return [...(row(name).querySelector(".status")?.children ?? [])].map((c) => c.textContent?.trim());
}

describe("DeviceList", () => {
  it("describes each device: kind, ids, serial, driver and its nodes", () => {
    renderDevices();
    const gpu = within(row("Intel"));
    expect(gpu.getByText("GPU, 8086:3e9b, i915")).toBeTruthy();
    expect(gpu.getByText("→ card0, renderD128")).toBeTruthy();
    expect(within(row("Zigbee radio")).getByText("USB, 10c4:ea60, serial 0001, cp210x")).toBeTruthy();
  });

  it("lists first the devices in containers and those that can be, in the API's order", () => {
    renderDevices();
    expect(names(false)).toEqual(["Intel", "Zigbee radio", "tuner"]);
    expect(status("Intel")).toEqual(["in containers as gpu", "used by mediaserver, tvserver"]);
    expect(row("Zigbee radio").querySelector(".status")).toBeNull();
    expect(within(row("Zigbee radio")).getByText("stays on port 1-2: no serial number of its own")).toBeTruthy();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("keeps a share whose device is unplugged in the first list", () => {
    renderDevices();
    expect(within(row("tuner")).getByText("waiting for the device")).toBeTruthy();
    expect(status("tuner")).toEqual(["in containers as tuner", "used by tv"]);
  });

  it("folds, closed, those that can't be used, each with why", () => {
    renderDevices();
    expect(fold()?.open).toBe(false);
    expect(fold()?.querySelector("summary")?.textContent).toBe("1 can't be used in containers");
    expect(names(true)).toEqual(["watchdog0"]);
    expect(within(row("watchdog0")).getByText("it can restart this machine")).toBeTruthy();
  });

  it("shows the fold alone for a node whose devices can't be used", () => {
    renderDevices(fixtureDevices().filter((d) => d.device?.refused));
    expect(fold()).not.toBeNull();
    expect(document.querySelectorAll("ul")).toHaveLength(1);
    expect(names(false)).toEqual([]);
  });

  it("has no fold when every device can be used", () => {
    renderDevices(fixtureDevices().filter((d) => !d.device?.refused));
    expect(fold()).toBeNull();
  });

  it("keeps a shared device that is refused in the first list, saying why", () => {
    renderDevices([
      create(NodeDeviceSchema, {
        device: { name: "disk1", path: "virtual/block/disk1", kind: DeviceKind.GPU, refused: "a disk" },
        share: "scratch",
        note: "can't be used in containers: a disk",
      }),
    ]);
    expect(names(false)).toEqual(["disk1"]);
    expect(fold()).toBeNull();
    expect(within(row("disk1")).getByText("can't be used in containers: a disk")).toBeTruthy();
  });
});
