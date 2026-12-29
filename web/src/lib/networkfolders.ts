import type { NetworkFolder } from "../gen/homestead/v1/public_pb";

// networkFolderNode names the node a network folder is on, as the page shows it:
// by its name, or as removed, or as unknown when the
// cluster has no record of it.
export function networkFolderNode(s: NetworkFolder): string {
  if (s.nodeRemoved) return "Removed node";
  return s.nodeName === "" ? "Unknown node" : s.nodeName;
}
