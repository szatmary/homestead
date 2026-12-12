// A container's definition shows on two tabs (spec §6.8), which the editor
// edits: the form's fields, and the file.

export type Tab = "form" | "file";

// The labels of the form's fields on the editor's Form tab.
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

// What the Form tab says an empty node list means.
export const ANY_NODE = "any node";
