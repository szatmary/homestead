import { create } from "@bufbuild/protobuf";
import { EmptySchema, timestampFromDate } from "@bufbuild/protobuf/wkt";
import { describe, expect, it } from "vitest";
import {
  DiskMeasurementSchema,
  GpuMeasurementSchema,
  GpuUsageSchema,
  ZfsPoolSchema,
  NodeDiskUsageSchema,
  NodeFactsSchema,
  NodeSchema,
  ClusterCopyState,
  TokenScope,
  WorkloadPlatformSchema,
  WorkloadProblemSchema,
} from "../gen/homestead/v1/public_pb";
import { DeviceKind, DiskEncryption, NodeState, Priority, WorkloadState } from "../gen/homestead/v1/records_pb";
import { REMOVED_ID, UNKNOWN_ID } from "../testing/fixtures";
import {
  bytes,
  fileSize,
  calendarDate,
  caOnPlainDisk,
  clockTime,
  dateTime,
  deviceKindName,
  diskUsage,
  diskWords,
  encryption,
  offline,
  celsius,
  fullestDisk,
  gpu,
  machine,
  percent,
  poolUsage,
  platformText,
  priorityChoices,
  priorityName,
  problemText,
  removedNode,
  role,
  scopeName,
  secondsUntil,
  shortDigest,
  clusterCopyStateName,
  unknownNode,
  upFor,
  version,
  workloadStateName,
} from "./format";

describe("fileSize", () => {
  it("spells out the unit of a size", () => {
    expect([0, 999, 1200, 65536].map(fileSize)).toEqual(["0 B", "999 B", "1.2 KB", "66 KB"]);
  });
});

describe("bytes", () => {
  it("shows the brief's example as 6.1G", () => {
    expect(bytes(6_100_000_000n)).toBe("6.1G");
  });

  it("uses decimal units, with one decimal place below 10", () => {
    expect(bytes(0n)).toBe("0B");
    expect(bytes(999n)).toBe("999B");
    expect(bytes(1_500n)).toBe("1.5K");
    expect(bytes(16_000_000_000n)).toBe("16G");
    expect(bytes(41_200_000_000_000n)).toBe("41T");
  });

  it("drops a trailing .0", () => {
    expect(bytes(1_000n)).toBe("1K");
    expect(bytes(2_000_000n)).toBe("2M");
  });

  it("moves to the next unit when rounding reaches 1000", () => {
    expect(bytes(999_960n)).toBe("1M");
    expect(bytes(9_960_000_000n)).toBe("10G");
  });
});

describe("percent", () => {
  it("rounds to a whole percent", () => {
    expect(percent(34.4)).toBe("34%");
    expect(percent(34.5)).toBe("35%");
    expect(percent(0)).toBe("0%");
    expect(percent(100)).toBe("100%");
  });
});

const disk = (mount: string, usedBytes: bigint, totalBytes: bigint) =>
  create(NodeDiskUsageSchema, {
    mount,
    reading: { case: "measured", value: create(DiskMeasurementSchema, { usedBytes, totalBytes }) },
  });
const unavailableDisk = (mount: string) =>
  create(NodeDiskUsageSchema, { mount, reading: { case: "unavailable", value: create(EmptySchema) } });

describe("fullestDisk", () => {
  it("shows the fullest disk's percent", () => {
    expect(fullestDisk([disk("/", 41n, 100n)])).toBe("41%");
    expect(fullestDisk([disk("/", 10n, 100n), disk("/data", 670n, 1000n)])).toBe("67%");
  });

  it("shows a dash when the node reports no disk", () => {
    expect(fullestDisk([])).toBe("—");
  });

  it("passes over a filesystem of size zero, which has no fullness", () => {
    expect(fullestDisk([disk("/proc", 0n, 0n), disk("/", 5n, 10n)])).toBe("50%");
    expect(fullestDisk([disk("/proc", 0n, 0n)])).toBe("—");
  });

  it("passes over a disk the sample could not read", () => {
    expect(fullestDisk([unavailableDisk("/data"), disk("/", 5n, 10n)])).toBe("50%");
    expect(fullestDisk([unavailableDisk("/data")])).toBe("—");
  });
});

describe("diskUsage", () => {
  it("shows a measured disk as used of total", () => {
    expect(diskUsage(disk("/", 6_100_000_000n, 64_000_000_000n))).toBe("6.1G of 64G");
  });

  it("shows a disk the sample could not read as a dash", () => {
    expect(diskUsage(unavailableDisk("/data"))).toBe("—");
  });

  it("refuses a disk usage with no reading, which the API never sends", () => {
    expect(() => diskUsage(create(NodeDiskUsageSchema, { mount: "/" }))).toThrow(/disk usage with no reading/);
  });
});

describe("poolUsage", () => {
  const pool = (health: string) =>
    create(ZfsPoolSchema, { name: "pool1", sizeBytes: 160_000_000_000_000n, allocatedBytes: 124_000_000_000_000n, health });

  it("shows a healthy pool as allocated of its size", () => {
    expect(poolUsage(pool("ONLINE"))).toBe("124T of 160T");
  });

  it("puts the health of any other pool first", () => {
    expect(poolUsage(pool("DEGRADED"))).toBe("DEGRADED: 124T of 160T");
  });

  it("shows the health alone of a pool without figures", () => {
    expect(poolUsage(create(ZfsPoolSchema, { name: "pool1", health: "FAULTED" }))).toBe("FAULTED");
  });
});

describe("celsius", () => {
  it("rounds to whole degrees", () => {
    expect(celsius(47.6)).toBe("48 °C");
  });
});

describe("gpu", () => {
  it("shows an unavailable reading as a dash", () => {
    const unavailable = create(GpuUsageSchema, { reading: { case: "unavailable", value: create(EmptySchema) } });
    expect(gpu(unavailable)).toBe("—");
  });

  it("shows a measured reading as a percent", () => {
    const measured = create(GpuUsageSchema, {
      reading: { case: "measured", value: create(GpuMeasurementSchema, { percent: 12.3, memUsedBytes: 1n }) },
    });
    expect(gpu(measured)).toBe("12%");
  });

  it("refuses a usage with no reading, which the API never sends", () => {
    expect(() => gpu(create(GpuUsageSchema))).toThrow(/GPU usage with no reading/);
  });
});

describe("times", () => {
  const at = timestampFromDate(new Date(2026, 11, 4, 9, 4));

  it("shows the local time as HH:MM", () => {
    expect(clockTime(at)).toBe("09:04");
  });

  it("shows the local date", () => {
    expect(calendarDate(at)).toBe("2026-12-04");
  });

  it("shows the local date and time", () => {
    expect(dateTime(at)).toBe("2026-12-04 09:04");
  });
});

describe("offline", () => {
  it("says since when the node serving the page last heard from it, with the date in full", () => {
    expect(offline(timestampFromDate(new Date(2026, 11, 4, 9, 14)))).toEqual({
      text: "offline since 09:14",
      title: "last heard 2026-12-04 09:14",
    });
  });

  it("says when the node serving the page has not heard from it since that node started", () => {
    expect(offline(undefined)).toEqual({
      text: "offline, not heard from yet",
      title: "not heard from since the node serving this page started",
    });
  });
});

describe("version", () => {
  it("shortens a pseudo-version to the commit's first 7 characters, keeping +dirty, with the whole as the title", () => {
    const full = "v0.0.0-20261205205953-1e615bf69afa";
    expect(version(full)).toEqual({ text: "1e615bf", title: full });
    expect(version(`${full}+dirty`)).toEqual({ text: "1e615bf+dirty", title: `${full}+dirty` });
    const after = "v0.3.1-0.20261205205953-1e615bf69afa";
    expect(version(after)).toEqual({ text: "1e615bf", title: after });
  });

  it("shows any other version as it is", () => {
    expect(version("v0.3.0")).toEqual({ text: "v0.3.0", title: "v0.3.0" });
    expect(version("(devel)")).toEqual({ text: "(devel)", title: "(devel)" });
  });

  it("says a node with no version has an unknown one", () => {
    expect(version("")).toEqual({ text: "version unknown", title: undefined });
  });
});

describe("machine", () => {
  it("sums up a node's fixed facts in one line", () => {
    const facts = create(NodeFactsSchema, {
      os: "linux",
      osVersion: "Debian 13",
      arch: "arm64",
      cores: 4,
      memTotalBytes: 8_000_000_000n,
    });
    expect(machine(facts)).toBe("linux Debian 13, arm64, 4 cores, 8G memory");
  });

  it("leaves out a version the platform does not report, and counts one core", () => {
    const facts = create(NodeFactsSchema, { os: "linux", arch: "amd64", cores: 1, memTotalBytes: 512_000_000n });
    expect(machine(facts)).toBe("linux, amd64, 1 core, 512M memory");
  });
});

describe("role", () => {
  it("names the leader, a node that stores the CA (in probation or not, online or not), and a worker", () => {
    expect(role(create(NodeSchema, { leader: true, ranked: true, eligible: true, connected: true }))).toBe("leader");
    expect(role(create(NodeSchema, { ranked: true, eligible: true, connected: true }))).toBe("stores the CA");
    expect(role(create(NodeSchema, { ranked: true, inProbation: true, connected: true }))).toBe("stores the CA");
    expect(role(create(NodeSchema, { ranked: true, connected: false, missingDataKey: true }))).toBe("stores the CA");
    expect(role(create(NodeSchema, { connected: true }))).toBe("worker");
  });
});

describe("diskWords", () => {
  it("names each state of a disk, and says can't tell for one it was not told", () => {
    expect(diskWords(DiskEncryption.ENCRYPTED)).toBe("encrypted");
    expect(diskWords(DiskEncryption.NOT_ENCRYPTED)).toBe("not encrypted");
    expect(diskWords(DiskEncryption.UNKNOWN)).toBe("can't tell");
    expect(diskWords(DiskEncryption.UNSPECIFIED)).toBe("can't tell");
  });

  it("throws for a value the page does not know, never giving undefined", () => {
    expect(() => diskWords(99 as DiskEncryption)).toThrow(/diskWords: 99/);
  });
});

describe("encryption", () => {
  it("says the disk encryption, with why it can't tell as the tooltip, and no tooltip without a reason", () => {
    expect(encryption(create(NodeSchema, { diskEncryption: DiskEncryption.ENCRYPTED }))).toEqual({
      text: "encrypted",
      title: undefined,
    });
    const unknown = create(NodeSchema, {
      diskEncryption: DiskEncryption.UNKNOWN,
      diskEncryptionReason: "its Homestead doesn't report it",
    });
    expect(encryption(unknown)).toEqual({ text: "can't tell", title: "its Homestead doesn't report it" });
  });
});

describe("caOnPlainDisk", () => {
  const node = (state: NodeState, priority: Priority, diskEncryption: DiskEncryption) =>
    create(NodeSchema, { state, priority, diskEncryption });

  it("is true for an approved node that stores the CA on a disk that is not encrypted, or that can't be told", () => {
    for (const priority of [Priority.PREFER, Priority.NORMAL, Priority.AVOID]) {
      expect(caOnPlainDisk(node(NodeState.APPROVED, priority, DiskEncryption.NOT_ENCRYPTED))).toBe(true);
      expect(caOnPlainDisk(node(NodeState.APPROVED, priority, DiskEncryption.UNKNOWN))).toBe(true);
      expect(caOnPlainDisk(node(NodeState.APPROVED, priority, DiskEncryption.ENCRYPTED))).toBe(false);
    }
  });

  it("is false for a worker, whatever its disk, and for a node not yet approved", () => {
    for (const enc of [DiskEncryption.ENCRYPTED, DiskEncryption.NOT_ENCRYPTED, DiskEncryption.UNKNOWN]) {
      expect(caOnPlainDisk(node(NodeState.APPROVED, Priority.NEVER, enc))).toBe(false);
    }
    expect(caOnPlainDisk(node(NodeState.PENDING, Priority.UNSPECIFIED, DiskEncryption.NOT_ENCRYPTED))).toBe(false);
  });
});

describe("scopeName", () => {
  it("names each scope a token can have", () => {
    expect([TokenScope.READ, TokenScope.WRITE, TokenScope.SHELL].map(scopeName)).toEqual(["read", "write", "shell"]);
  });

  it("refuses UNSPECIFIED, which no token has", () => {
    expect(() => scopeName(TokenScope.UNSPECIFIED)).toThrow(/UNSPECIFIED/);
  });
});

describe("priorities", () => {
  it("offers the three ranked priorities, best first, each with its name: never is the Store CA box off", () => {
    expect(priorityChoices.map((p) => priorityName(p))).toEqual(["prefer", "normal", "avoid"]);
  });

  it("refuses UNSPECIFIED, which no node holds once approved", () => {
    expect(() => priorityName(Priority.UNSPECIFIED)).toThrow(/UNSPECIFIED/);
  });
});

describe("upFor", () => {
  const now = new Date("2026-12-09T12:00:00Z");
  const since = (ms: number) => timestampFromDate(new Date(now.getTime() - ms));

  it("counts seconds below a minute, minutes below an hour, and hours with minutes after", () => {
    expect(upFor(since(40_000), now)).toBe("40 s");
    expect(upFor(since(12 * 60_000 + 59_000), now)).toBe("12 min");
    expect(upFor(since((3 * 60 + 12) * 60_000), now)).toBe("3 h 12 min");
  });

  it("drops the minutes of a whole number of hours", () => {
    expect(upFor(since(2 * 3_600_000), now)).toBe("2 h");
  });

  it("says 0 s for a start that the node's clock puts ahead of this one", () => {
    expect(upFor(since(-5_000), now)).toBe("0 s");
  });
});

describe("secondsUntil", () => {
  const now = new Date("2026-12-09T12:00:00Z");

  it("rounds up to whole seconds and never goes below 0", () => {
    expect(secondsUntil(timestampFromDate(new Date(now.getTime() + 11_200)), now)).toBe(12);
    expect(secondsUntil(timestampFromDate(new Date(now.getTime() - 3_000)), now)).toBe(0);
  });
});

describe("workloadStateName", () => {
  it("names each state in plain words", () => {
    const states = [
      WorkloadState.RUNNING,
      WorkloadState.STARTING,
      WorkloadState.STOPPED,
      WorkloadState.FAILED,
      WorkloadState.BLOCKED,
      WorkloadState.NO_REPORT,
      WorkloadState.OFFLINE,
    ];
    expect(states.map(workloadStateName)).toEqual([
      "running",
      "starting",
      "stopped",
      "failed",
      "blocked",
      "no report",
      "offline",
    ]);
  });

  it("refuses UNSPECIFIED, which the API never sends", () => {
    expect(() => workloadStateName(WorkloadState.UNSPECIFIED)).toThrow(/UNSPECIFIED/);
  });
});

describe("clusterCopyStateName", () => {
  it("names each state of a copy in a few words", () => {
    const states = [
      ClusterCopyState.IN_SYNC,
      ClusterCopyState.BEHIND,
      ClusterCopyState.CATCHING_UP,
      ClusterCopyState.DOWN,
      ClusterCopyState.NOT_SYNCED,
    ];
    expect(states.map(clusterCopyStateName)).toEqual(["in sync", "behind", "catching up", "down", "not synced"]);
  });

  it("refuses UNSPECIFIED, which the API never sends", () => {
    expect(() => clusterCopyStateName(ClusterCopyState.UNSPECIFIED)).toThrow(/UNSPECIFIED/);
  });
});

describe("deviceKindName", () => {
  it("gives every kind its label", () => {
    expect(
      [
        DeviceKind.USB,
        DeviceKind.SERIAL,
        DeviceKind.GPIO,
        DeviceKind.I2C,
        DeviceKind.SPI,
        DeviceKind.VIDEO,
        DeviceKind.SOUND,
        DeviceKind.GPU,
        DeviceKind.ACCELERATOR,
        DeviceKind.TV_TUNER,
        DeviceKind.OPTICAL,
        DeviceKind.KVM,
        DeviceKind.DMA_HEAP,
        DeviceKind.OTHER,
      ].map(deviceKindName),
    ).toEqual([
      "USB",
      "serial port",
      "GPIO",
      "I2C bus",
      "SPI",
      "video",
      "sound",
      "GPU",
      "accelerator",
      "TV tuner",
      "optical drive",
      "KVM",
      "DMA heap",
      "other",
    ]);
  });

  it("refuses UNSPECIFIED, which the API never sends", () => {
    expect(() => deviceKindName(DeviceKind.UNSPECIFIED)).toThrow(/UNSPECIFIED/);
  });
});

describe("platformText", () => {
  it("writes a platform as os/arch, with its variant if it has one", () => {
    expect(platformText(create(WorkloadPlatformSchema, { os: "linux", arch: "amd64" }))).toBe("linux/amd64");
    expect(platformText(create(WorkloadPlatformSchema, { os: "linux", arch: "arm64", variant: "v8" }))).toBe(
      "linux/arm64/v8",
    );
  });
});

describe("removedNode", () => {
  it("names a removed node by the first 8 hex digits of its ID, as it has no name", () => {
    expect(removedNode(REMOVED_ID)).toBe("removed node 5e0c93d1…");
  });
});

describe("unknownNode", () => {
  it("names a node the page has no name for by the first 8 hex digits of its ID, and no more", () => {
    expect(unknownNode(UNKNOWN_ID)).toBe("node 0a1b2c3d…");
  });
});

describe("problemText", () => {
  it("names the line of a problem with one, as the API's messages do", () => {
    expect(problemText(create(WorkloadProblemSchema, { line: 7, message: "Image= is empty" }))).toBe(
      "line 7: Image= is empty",
    );
  });

  it("gives a problem of the whole definition as it is", () => {
    expect(problemText(create(WorkloadProblemSchema, { line: 0, message: "a container needs an image" }))).toBe(
      "a container needs an image",
    );
  });
});

describe("shortDigest", () => {
  it("is the digest's first 12 hex digits", () => {
    expect(shortDigest(`registry.example.com:5000/team/app@sha256:${"0123456789abcdef".repeat(4)}`)).toBe("0123456789ab");
  });

  it("refuses an image that names no digest", () => {
    expect(() => shortDigest("registry.example.com/team/app:1.2")).toThrow("names no digest");
  });
});
