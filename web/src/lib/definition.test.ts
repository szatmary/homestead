import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { WorkloadFieldsSchema, WorkloadPortSchema } from "../gen/homestead/v1/public_pb";
import { Failover } from "../gen/homestead/v1/records_pb";
import { container, copiesOf } from "../testing/workloads";
import type { HeldWorkload } from "./workloads.svelte";
import { copiesText, nodeGoesAwayText, portText, secretsOf, secretUsers, startedWith } from "./definition";

const EVERY_NODE = create(WorkloadFieldsSchema, { image: "app", allNodes: true, failover: Failover.MOVE });
const WITH_SECRETS = create(WorkloadFieldsSchema, {
  image: "app",
  copies: 1,
  failover: Failover.MOVE,
  environment: [{ key: "TZ", value: "UTC" }, { key: "TOKEN", secret: "app1/TOKEN" }],
  secretFiles: [{ path: "/etc/key", secret: "shared/key", mode: 0o400 }],
});

describe("a container's settings in words", () => {
  it("writes a port from the node's to the container's, and says which are UDP", () => {
    expect(portText(create(WorkloadPortSchema, { host: 8080, container: 80, protocol: "tcp" }))).toBe("8080 → 80");
    expect(portText(create(WorkloadPortSchema, { host: 53, container: 5353, protocol: "udp" }))).toBe("53 → 5353/udp");
  });

  it("counts the copies", () => {
    expect([copiesText(EVERY_NODE), copiesText(copiesOf("app", 1)), copiesText(copiesOf("app", 2))]).toEqual([
      "every node",
      "1 copy",
      "2 copies",
    ]);
  });

  it("says when a copy waits for its node, and nothing of one that moves", () => {
    expect(nodeGoesAwayText(copiesOf("app", 1, Failover.MOVE))).toBe("");
    expect(nodeGoesAwayText(copiesOf("app", 1, Failover.STAY))).toBe("waits for its node");
    expect(nodeGoesAwayText(EVERY_NODE)).toBe("");
  });
});

describe("a container's secrets", () => {
  it("are those of its variables, then its files, and no plain variable", () => {
    expect(secretsOf(WITH_SECRETS)).toEqual(["app1/TOKEN", "shared/key"]);
  });

  it("are used by each container that names them", () => {
    const app1 = { ...container("app1", "app", []), fields: WITH_SECRETS };
    const app2 = { ...container("app2", "app", []), fields: copiesOf("app", 1) };
    expect(secretUsers([app1, app2], "shared/key").map((w) => w.name)).toEqual(["app1"]);
    expect(secretUsers([app1, app2], "other")).toEqual([]);
  });
});

describe("startedWith", () => {
  // A container, on the network of another if of names one.
  function on(name: string, of?: string, stopped = false): HeldWorkload {
    const fileOnly = of === undefined ? [] : [{ line: 5, section: "Container", key: "Network", value: of }];
    return { ...container(name, "app", [], { fileOnly, stopped }), fields: copiesOf("app", 1) };
  }

  // The names of those started with the one called user.
  function started(user: string, ...all: HeldWorkload[]): string[] {
    return startedWith(all, all.filter((w) => w.name === user)).map((w) => w.name);
  }

  it("is the container and those on its network, in the order given", () => {
    expect(started("vpn1", on("app1", "vpn1.container"), on("app2"), on("app3", "host"), on("vpn1"))).toEqual([
      "app1",
      "vpn1",
    ]);
  });

  it("is not the container whose network it uses", () => {
    expect(started("app1", on("app1", "vpn1.container"), on("vpn1"))).toEqual(["app1"]);
  });

  it("leaves out the stopped, and what is on a stopped one's network", () => {
    expect(started("vpn1", on("app1", "vpn1.container", true), on("vpn1"))).toEqual(["vpn1"]);
    expect(started("vpn1", on("app1", "vpn1.container"), on("vpn1", undefined, true))).toEqual([]);
  });

  it("leaves out one whose network's container uses another's, which no node starts", () => {
    expect(started("vpn1", on("app1", "vpn1.container"), on("app2", "app1.container"), on("vpn1"))).toEqual([
      "app1",
      "vpn1",
    ]);
  });

  it("leaves out one that is not in the group of its network's container, which no node starts", () => {
    const vpn1 = on("vpn1");
    vpn1.fields.group = "apps";
    expect(started("vpn1", on("app1", "vpn1.container"), vpn1)).toEqual(["vpn1"]);
  });

  it("ends for two that name each other's network", () => {
    expect(started("app1", on("app1", "app2.container"), on("app2", "app1.container"))).toEqual(["app1"]);
  });
});
