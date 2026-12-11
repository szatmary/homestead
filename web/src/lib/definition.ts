// A container's definition shows on two tabs (spec §6.8): the form's fields,
// and the file. The container's page shows them read-only, and the editor
// edits either. Both name the form's fields, and some of their values, in the
// words here.

export type Tab = "form" | "file";

// The labels of the form's fields, which the editor's Form tab and the
// container page's read-only one share.
export const FIELD = {
  image: "Image",
  command: "Command",
  ports: "Ports",
  environment: "Environment",
  devices: "Devices",
  runsOn: "Runs on",
  copies: "Copies",
  nodes: "Only on these nodes",
  failover: "If its node goes away",
  storage: "Storage",
  keptOn: "Kept on",
  paths: "Paths in the container",
} as const;

// What both tabs say for a container on every node, and for an empty node
// list.
export const EVERY_NODE = "every node";
export const ANY_NODE = "any node";
