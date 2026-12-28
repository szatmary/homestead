import { describe, expect, it } from "vitest";
import { imageHref, nodeHref, parseRoute, workloadHref } from "./route";

const ID = "6f1c2b9e-3d4a-4e5f-8a7b-0c1d2e3f4a5b";

describe("parseRoute", () => {
  it("opens the overview with no hash, an empty one, or #/", () => {
    expect(parseRoute("")).toEqual({ page: "overview" });
    expect(parseRoute("#")).toEqual({ page: "overview" });
    expect(parseRoute("#/")).toEqual({ page: "overview" });
  });

  it("opens the node list, a node, the images, the storage, the Doctor, and the settings", () => {
    expect(parseRoute("#/nodes")).toEqual({ page: "nodes" });
    expect(parseRoute("#/images")).toEqual({ page: "images" });
    expect(parseRoute("#/storage")).toEqual({ page: "storage" });
    expect(parseRoute(`#/nodes/${ID}`)).toEqual({ page: "node", id: ID });
    expect(parseRoute("#/doctor")).toEqual({ page: "doctor" });
    expect(parseRoute("#/settings")).toEqual({ page: "settings" });
  });

  it("opens the container list, the page for a new one, and a container", () => {
    expect(parseRoute("#/containers")).toEqual({ page: "workloads" });
    expect(parseRoute("#/containers/new")).toEqual({ page: "workload-new" });
    expect(parseRoute("#/containers/hello")).toEqual({ page: "workload", name: "hello" });
  });

  it("opens an image, whose name holds a slash", () => {
    expect(imageHref("team/app")).toBe("#/images/team%2Fapp");
    expect(parseRoute(imageHref("team/app"))).toEqual({ page: "image", repository: "team/app" });
  });

  it("says when no page has the hash", () => {
    expect(parseRoute("#/containers/hello/more")).toEqual({ page: "missing", hash: "#/containers/hello/more" });
    expect(parseRoute("#/containers/hello/edit")).toEqual({ page: "missing", hash: "#/containers/hello/edit" });
    expect(parseRoute(`#/nodes/${ID}/more`)).toEqual({ page: "missing", hash: `#/nodes/${ID}/more` });
  });

  it("says no page has a node hash whose escapes are malformed", () => {
    expect(parseRoute("#/nodes/%E0%A4%A")).toEqual({ page: "missing", hash: "#/nodes/%E0%A4%A" });
  });

  it("says no page has a container hash whose escapes are malformed", () => {
    expect(parseRoute("#/containers/%E0%A4%A")).toEqual({ page: "missing", hash: "#/containers/%E0%A4%A" });
  });

  it("reads back the hash that workloadHref writes", () => {
    expect(workloadHref("hello")).toBe("#/containers/hello");
    expect(parseRoute(workloadHref("a/b c"))).toEqual({ page: "workload", name: "a/b c" });
  });

  it("reads back the hash that nodeHref writes", () => {
    expect(parseRoute(nodeHref(ID))).toEqual({ page: "node", id: ID });
    expect(parseRoute(nodeHref("a/b c"))).toEqual({ page: "node", id: "a/b c" });
  });
});
