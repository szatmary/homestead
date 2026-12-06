import { describe, expect, it } from "vitest";
import { nodeHref, parseRoute } from "./route";

const ID = "6f1c2b9e-3d4a-4e5f-8a7b-0c1d2e3f4a5b";

describe("parseRoute", () => {
  it("opens the overview with no hash, an empty one, or #/", () => {
    expect(parseRoute("")).toEqual({ page: "overview" });
    expect(parseRoute("#")).toEqual({ page: "overview" });
    expect(parseRoute("#/")).toEqual({ page: "overview" });
  });

  it("opens the node list, a node, and the settings", () => {
    expect(parseRoute("#/nodes")).toEqual({ page: "nodes" });
    expect(parseRoute(`#/nodes/${ID}`)).toEqual({ page: "node", id: ID });
    expect(parseRoute("#/settings")).toEqual({ page: "settings" });
  });

  it("says when no page has the hash", () => {
    expect(parseRoute("#/workloads")).toEqual({ page: "missing", hash: "#/workloads" });
    expect(parseRoute(`#/nodes/${ID}/more`)).toEqual({ page: "missing", hash: `#/nodes/${ID}/more` });
  });

  it("says no page has a node hash whose escapes are malformed", () => {
    expect(parseRoute("#/nodes/%E0%A4%A")).toEqual({ page: "missing", hash: "#/nodes/%E0%A4%A" });
  });

  it("reads back the hash that nodeHref writes", () => {
    expect(parseRoute(nodeHref(ID))).toEqual({ page: "node", id: ID });
    expect(parseRoute(nodeHref("a/b c"))).toEqual({ page: "node", id: "a/b c" });
  });
});
