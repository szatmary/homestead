import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import type { NodesServiceShareDeviceRequest, NodesServiceUnshareDeviceRequest } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { checkedNode } from "../lib/state.svelte";
import { fixtureDevices, fixtureTransport, LEADER_ID, leaderNode, type FixtureOverrides } from "../testing/fixtures";
import DeviceList from "./DeviceList.svelte";

function props(overrides: FixtureOverrides["nodes"] = {}) {
  const { nodes } = createClients(fixtureTransport(undefined, { nodes: overrides }));
  const node = leaderNode();
  node.devices = fixtureDevices();
  return { node: checkedNode(node), nodes };
}

// The row of the device or share called name.
function row(name: string): HTMLElement {
  const item = screen.getByText(name).closest("li");
  if (item === null) throw new Error(`no row for ${name}`);
  return item;
}

describe("DeviceList", () => {
  it("describes each device: kind, ids, serial, driver and its nodes", () => {
    render(DeviceList, { props: props() });
    const gpu = within(row("Intel"));
    expect(gpu.getByText("GPU, 8086:3e9b, i915")).toBeTruthy();
    expect(gpu.getByText("→ card0, renderD128")).toBeTruthy();
    expect(within(row("Zigbee radio")).getByText("USB, 10c4:ea60, serial 0001, cp210x")).toBeTruthy();
  });

  it("shows a device in containers by its name, with Stop… and the containers that use it", () => {
    render(DeviceList, { props: props() });
    const gpu = within(row("Intel"));
    expect(gpu.getByText("in containers as gpu")).toBeTruthy();
    expect(gpu.getByRole("button", { name: "Stop… gpu" })).toBeTruthy();
    expect(gpu.getByText("used by mediaserver, tvserver")).toBeTruthy();
    expect(gpu.queryByRole("button", { name: /^Use in containers…/ })).toBeNull();
  });

  it("offers Use in containers… for a device that can be, with its note", () => {
    render(DeviceList, { props: props() });
    const radio = within(row("Zigbee radio"));
    expect(radio.getByRole("button", { name: "Use in containers… Zigbee radio" })).toBeTruthy();
    expect(radio.getByText("stays on port 1-2: no serial number of its own")).toBeTruthy();
  });

  it("offers nothing for a refused device, and says why", () => {
    render(DeviceList, { props: props() });
    const watchdog = within(row("watchdog0"));
    expect(watchdog.queryByRole("button")).toBeNull();
    expect(watchdog.getByText("can't be used in containers: it can restart this machine")).toBeTruthy();
  });

  it("shows a name with no device, with Stop…", () => {
    render(DeviceList, { props: props() });
    const tuner = within(row("tuner"));
    expect(tuner.getByText("waiting for the device")).toBeTruthy();
    expect(tuner.getByText("used by tv")).toBeTruthy();
    expect(tuner.getByRole("button", { name: "Stop… tuner" })).toBeTruthy();
  });

  it("suggests the device's kind as its name", async () => {
    render(DeviceList, { props: props() });
    await fireEvent.click(within(row("Zigbee radio")).getByRole("button", { name: "Use in containers… Zigbee radio" }));
    const dialog = screen.getByRole("dialog", { name: "Use Zigbee radio in containers" });
    expect((within(dialog).getByLabelText("Name") as HTMLInputElement).value).toBe("usb");
  });

  it("lets containers use a device under the name the user gives, by its path", async () => {
    const shareDevice = vi.fn((_req: NodesServiceShareDeviceRequest) => ({}));
    render(DeviceList, { props: props({ shareDevice }) });
    await fireEvent.click(within(row("Zigbee radio")).getByRole("button", { name: "Use in containers… Zigbee radio" }));
    const dialog = screen.getByRole("dialog", { name: "Use Zigbee radio in containers" });
    expect(within(dialog).getByText("containers pick it by this name")).toBeTruthy();
    await fireEvent.input(within(dialog).getByLabelText("Name"), { target: { value: "zigbee" } });
    await fireEvent.click(within(dialog).getByRole("button", { name: "Use" }));
    await vi.waitFor(() => expect(shareDevice).toHaveBeenCalledTimes(1));
    expect(shareDevice.mock.calls[0]?.[0]).toMatchObject({
      nodeId: LEADER_ID,
      path: "pci0000:00/0000:00:14.0/usb1/1-2",
      name: "zigbee",
    });
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("shows the server's refusal of a name in use", async () => {
    const shareDevice = () => {
      throw new ConnectError("the name gpu is taken", Code.AlreadyExists);
    };
    render(DeviceList, { props: props({ shareDevice }) });
    await fireEvent.click(within(row("Zigbee radio")).getByRole("button", { name: "Use in containers… Zigbee radio" }));
    const dialog = screen.getByRole("dialog");
    await fireEvent.input(within(dialog).getByLabelText("Name"), { target: { value: "gpu" } });
    await fireEvent.click(within(dialog).getByRole("button", { name: "Use" }));
    expect(await within(dialog).findByText("the name gpu is taken")).toBeTruthy();
    expect(screen.getByRole("dialog")).toBeTruthy();
  });

  it("asks before containers stop using a device, naming those that stop, then calls UnshareDevice", async () => {
    const unshareDevice = vi.fn((_req: NodesServiceUnshareDeviceRequest) => ({}));
    render(DeviceList, { props: props({ unshareDevice }) });
    await fireEvent.click(within(row("Intel")).getByRole("button", { name: "Stop… gpu" }));
    const dialog = screen.getByRole("dialog", { name: "Stop containers using gpu?" });
    expect(within(dialog).getByText("Containers that use it stop: mediaserver, tvserver.")).toBeTruthy();
    expect(unshareDevice).not.toHaveBeenCalled();
    await fireEvent.click(within(dialog).getByRole("button", { name: "Stop" }));
    await vi.waitFor(() => expect(unshareDevice).toHaveBeenCalledTimes(1));
    expect(unshareDevice.mock.calls[0]?.[0]).toMatchObject({ name: "gpu" });
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("says nothing of containers when none use the device", async () => {
    const p = props();
    const [gpu] = p.node.devices;
    if (gpu === undefined) throw new Error("fixtureDevices: no rows");
    gpu.usedBy = [];
    render(DeviceList, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Stop… gpu" }));
    expect(screen.queryByText(/Containers that use it stop/)).toBeNull();
  });
});
