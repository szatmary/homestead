import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { WorkloadFieldsSchema, WorkloadPortSchema } from "../gen/homestead/v1/public_pb";
import { Failover } from "../gen/homestead/v1/records_pb";
import { container, copiesOf } from "../testing/workloads";
import { copiesText, nodeGoesAwayText, portText, secretsOf, secretUsers } from "./definition";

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

  it("says what a copy does when its node goes away, but not for one on every node", () => {
    expect(nodeGoesAwayText(copiesOf("app", 1, Failover.MOVE))).toBe("If its node goes away: move to another node");
    expect(nodeGoesAwayText(copiesOf("app", 1, Failover.STAY))).toBe("If its node goes away: wait for it");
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
