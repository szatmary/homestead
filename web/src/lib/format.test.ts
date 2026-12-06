import { create } from "@bufbuild/protobuf";
import { EmptySchema, timestampFromDate } from "@bufbuild/protobuf/wkt";
import { describe, expect, it } from "vitest";
import {
  DiskMeasurementSchema,
  GpuMeasurementSchema,
  GpuUsageSchema,
  NodeDiskUsageSchema,
  NodeFactsSchema,
  NodeSchema,
  TokenScope,
} from "../gen/homestead/v1/public_pb";
import { Priority } from "../gen/homestead/v1/records_pb";
import {
  bytes,
  calendarDate,
  clockTime,
  dateTime,
  diskUsage,
  offline,
  fullestDisk,
  gpu,
  machine,
  percent,
  priorityChoices,
  priorityName,
  role,
  scopeName,
} from "./format";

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
      text: "offline, not heard from since the node serving this page started",
      title: undefined,
    });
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
  it("names the leader, a node eligible to lead now, one in probation, any other ranked node, and a worker, as homestead nodes does", () => {
    expect(role(create(NodeSchema, { leader: true, ranked: true, eligible: true, connected: true }))).toBe("leader");
    expect(role(create(NodeSchema, { ranked: true, eligible: true, connected: true }))).toBe("eligible");
    expect(role(create(NodeSchema, { ranked: true, inProbation: true, connected: true }))).toBe("probation");
    expect(role(create(NodeSchema, { ranked: true, connected: true, missingDataKey: true }))).toBe("ranked");
    expect(role(create(NodeSchema, { connected: true }))).toBe("worker");
  });

  it("never calls an offline node eligible", () => {
    expect(role(create(NodeSchema, { ranked: true, connected: false }))).toBe("ranked");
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
  it("offers the four priorities, best first, each with its name", () => {
    expect(priorityChoices.map((p) => priorityName(p))).toEqual(["prefer", "normal", "avoid", "never"]);
  });

  it("refuses UNSPECIFIED, which no node holds once approved", () => {
    expect(() => priorityName(Priority.UNSPECIFIED)).toThrow(/UNSPECIFIED/);
  });
});
