import type { Share } from "../gen/homestead/v1/public_pb";

// shareNode names the node a share's folder is on, as the Storage tab and
// its dialog show it: by its name, or as removed, or as unknown when the
// cluster has no record of it.
export function shareNode(s: Share): string {
  if (s.nodeRemoved) return "Removed node";
  return s.nodeName === "" ? "Unknown node" : s.nodeName;
}
