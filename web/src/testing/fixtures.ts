// A small made-up cluster, served through createRouterTransport, for the
// preview page and the tests. Nothing in the built page imports this file.
//
// The cluster: nuc-office leads; pi-garage is leader-eligible but missing the
// data key; pi-attic is a worker that went offline at 09:14; mac-studio is
// waiting for approval; and a node removed earlier, which NodesService names
// nowhere, has left only its ID.

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { EmptySchema, timestampFromDate, timestampFromMs, type Timestamp } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError, createRouterTransport, type ServiceImpl, type Transport } from "@connectrpc/connect";
import {
  AuthService,
  ClusterService,
  ClusterServiceInfoResponseSchema,
  ClusterSnapshotSchema,
  DiskMeasurementSchema,
  DoctorCheckSchema,
  GpuMeasurementSchema,
  GpuUsageSchema,
  ImagesService,
  ImagesServiceListOldResponseSchema,
  ImagesServiceListResponseSchema,
  JobSchema,
  JobsService,
  NodeDeviceSchema,
  NodeDiskSchema,
  NodeDiskUsageSchema,
  NodeFactsSchema,
  NodeSchema,
  NodesService,
  NodesServiceWatchResponseSchema,
  NodeUsageSchema,
  RecipeBuild_State,
  RecipeSchema,
  RecipesService,
  SecretsService,
  SetupService,
  ClusterCopyState,
  TokenSchema,
  TokenScope,
  TokenService,
  UpdateStatusSchema,
  UpdatesService,
  WorkloadsService,
  WorkloadsServiceWatchResponseSchema,
  WorkloadsViewSchema,
  type ClusterSnapshot,
  type DoctorCheck,
  type GpuUsage,
  type ImagesServiceListOldResponse,
  type ImagesServiceListResponse,
  type Job,
  type Node,
  type NodeDevice,
  type NodesServiceWatchResponse,
  type NodeUsage,
  type Recipe,
  type Token,
  type UpdateStatus,
  type WorkloadsView,
  type WorkloadsServiceWatchResponse,
} from "../gen/homestead/v1/public_pb";
import { DeviceKind, DiskEncryption, JobRun_Result, NodeState, Priority, UpdateState } from "../gen/homestead/v1/records_pb";

export const LEADER_ID = "3f2a8c1e-5b7d-4e9f-a1c3-6d8e0f2b4a71";
export const ELIGIBLE_ID = "8b4d2f6a-1c3e-4a5b-9d7f-2e4c6a8b0d13";
export const WORKER_ID = "c5e7a9b1-3d5f-4c7e-8a9b-1d3f5a7c9e25";
export const PENDING_ID = "e1a3c5e7-9b2d-4f6a-b8c0-3e5a7c9e1b37";
// The removed node, which a container's node list may still name (spec
// §5.5).
export const REMOVED_ID = "5e0c93d1-7a2b-4c8d-9e1f-3a5b7c9d1e2f";
// An ID that names no node of the fixture cluster, and that no container's
// leader found removed: one the page cannot name.
export const UNKNOWN_ID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d";

// The moment the fixtures describe, in local time, so that times print the
// same in every time zone.
const NOW = new Date(2026, 11, 4, 10, 30);
export const WORKER_LAST_HEARD = new Date(2026, 11, 4, 9, 14);

const SAMPLE_MS = 5_000;
const HISTORY_SAMPLES = 720;

const GB = 1_000_000_000n;

function unavailableGpu(): GpuUsage {
  return create(GpuUsageSchema, { reading: { case: "unavailable", value: create(EmptySchema) } });
}

function measuredGpu(percent: number, memUsedBytes: bigint): GpuUsage {
  return create(GpuUsageSchema, {
    reading: { case: "measured", value: create(GpuMeasurementSchema, { percent, memUsedBytes }) },
  });
}

interface Load {
  cpu(i: number): number;
  memUsedBytes: bigint;
  disk: { mount: string; usedBytes: bigint; totalBytes: bigint };
  gpu(i: number): GpuUsage;
}

function sample(load: Load, i: number, at: Timestamp): NodeUsage {
  const { mount, usedBytes, totalBytes } = load.disk;
  return create(NodeUsageSchema, {
    at,
    cpuPercent: load.cpu(i),
    memUsedBytes: load.memUsedBytes,
    disks: [
      create(NodeDiskUsageSchema, {
        mount,
        reading: { case: "measured", value: create(DiskMeasurementSchema, { usedBytes, totalBytes }) },
      }),
    ],
    gpu: load.gpu(i),
  });
}

// A wavy, repeatable CPU curve between low and high.
function wave(low: number, high: number, period: number): (i: number) => number {
  return (i) => {
    const t = (Math.sin(i / period) + Math.sin(i / (period * 0.37)) * 0.4 + 1.4) / 2.8;
    return low + (high - low) * t;
  };
}

const loads: Record<string, Load> = {
  [LEADER_ID]: {
    cpu: wave(18, 52, 40),
    memUsedBytes: 6_100_000_000n,
    disk: { mount: "/", usedBytes: 210n * GB, totalBytes: 512n * GB },
    gpu: (i) => measuredGpu(wave(4, 20, 25)(i), 900_000_000n),
  },
  [ELIGIBLE_ID]: {
    cpu: wave(3, 14, 30),
    memUsedBytes: 1_900_000_000n,
    disk: { mount: "/", usedBytes: 43n * GB, totalBytes: 64n * GB },
    gpu: unavailableGpu,
  },
  [WORKER_ID]: {
    cpu: wave(1, 9, 55),
    memUsedBytes: 210_000_000n,
    disk: { mount: "/", usedBytes: 9n * GB, totalBytes: 32n * GB },
    gpu: unavailableGpu,
  },
};

// The node's last hour of samples, oldest first, ending at end. The pending
// node has none: it reports no usage until approved.
function samplesUntil(id: string, end: Date): NodeUsage[] {
  const load = loads[id];
  if (load === undefined) return [];
  const samples: NodeUsage[] = [];
  for (let i = 0; i < HISTORY_SAMPLES; i++) {
    const ms = end.getTime() - (HISTORY_SAMPLES - 1 - i) * SAMPLE_MS;
    samples.push(sample(load, i, timestampFromMs(ms)));
  }
  return samples;
}

export function fixtureHistory(id: string): NodeUsage[] {
  return samplesUntil(id, id === WORKER_ID ? WORKER_LAST_HEARD : NOW);
}

function latest(id: string): NodeUsage {
  const last = fixtureHistory(id).at(-1);
  if (last === undefined) throw new Error(`fixtures: node ${id} has no usage`);
  return last;
}

function passingChecks(): DoctorCheck[] {
  return [
    create(DoctorCheckSchema, { name: "Podman", ok: true, found: "5.4.2" }),
    create(DoctorCheckSchema, { name: "systemd", ok: true, found: "257" }),
  ];
}

// The secrets' names SecretsService.ListNames gives: db's password, and one
// that immich-server's containers share.
const FIXTURE_SECRET_NAMES = ["db/POSTGRES_PASSWORD", "immich-server/DB_PASSWORD"];

export const LEADER_VERSION = "v0.0.0-20261205205953-1e615bf69afa";

export function leaderNode(): Node {
  return create(NodeSchema, {
    id: LEADER_ID,
    name: "nuc-office",
    hostname: "nuc-office",
    address: "https://nuc-office.local:7443",
    state: NodeState.APPROVED,
    priority: Priority.PREFER,
    diskEncryption: DiskEncryption.ENCRYPTED,
    facts: create(NodeFactsSchema, {
      os: "linux",
      osVersion: "Debian 13",
      cpuModel: "Intel Core i7-8559U",
      cores: 8,
      arch: "amd64",
      memTotalBytes: 16n * GB,
      disks: [create(NodeDiskSchema, { mount: "/", totalBytes: 512n * GB })],
      gpuModel: "Intel Iris Plus 655",
      battery: false,
      wired: true,
    }),
    usage: latest(LEADER_ID),
    reportedTime: timestampFromDate(NOW),
    connected: true,
    leader: true,
    ranked: true,
    eligible: true,
    checks: passingChecks(),
    version: LEADER_VERSION,
  });
}

// A node's device rows: a GPU shared as gpu and used by mediaserver, a radio
// that can be shared but stays on its port, a watchdog that can't be, and
// a share whose device is unplugged.
export function fixtureDevices(): NodeDevice[] {
  return [
    create(NodeDeviceSchema, {
      device: {
        kind: DeviceKind.GPU,
        name: "Intel",
        path: "pci0000:00/0000:00:02.0",
        vendor: "8086",
        product: "3e9b",
        driver: "i915",
        nodes: [
          { path: "/dev/dri/card0", subsystem: "drm" },
          { path: "/dev/dri/renderD128", subsystem: "drm" },
        ],
      },
      share: "gpu",
      usedBy: ["mediaserver", "tvserver"],
    }),
    create(NodeDeviceSchema, {
      device: {
        kind: DeviceKind.USB,
        name: "Zigbee radio",
        path: "pci0000:00/0000:00:14.0/usb1/1-2",
        vendor: "10c4",
        product: "ea60",
        serial: "0001",
        port: "1-2",
        driver: "cp210x",
        nodes: [{ path: "/dev/ttyUSB0", subsystem: "tty" }],
      },
      note: "stays on port 1-2: no serial number of its own",
    }),
    create(NodeDeviceSchema, {
      device: {
        kind: DeviceKind.OTHER,
        name: "watchdog0",
        path: "virtual/watchdog/watchdog0",
        refused: "it can restart this machine",
      },
      note: "can't be used in containers: it can restart this machine",
    }),
    create(NodeDeviceSchema, { share: "tuner", usedBy: ["tv"], note: "waiting for the device" }),
  ];
}

export function eligibleNode(): Node {
  return create(NodeSchema, {
    id: ELIGIBLE_ID,
    name: "pi-garage",
    hostname: "pi-garage",
    address: "https://pi-garage.local:7443",
    state: NodeState.APPROVED,
    priority: Priority.NORMAL,
    diskEncryption: DiskEncryption.NOT_ENCRYPTED,
    facts: create(NodeFactsSchema, {
      os: "linux",
      osVersion: "Debian 13",
      cores: 4,
      arch: "arm64",
      memTotalBytes: 8n * GB,
      disks: [create(NodeDiskSchema, { mount: "/", totalBytes: 64n * GB })],
      wired: true,
    }),
    usage: latest(ELIGIBLE_ID),
    reportedTime: timestampFromDate(NOW),
    connected: true,
    ranked: true,
    missingDataKey: true,
    checks: [
      create(DoctorCheckSchema, {
        name: "Podman",
        ok: false,
        found: "not installed",
        fix: "manually install Podman 4.9+",
      }),
      create(DoctorCheckSchema, { name: "systemd", ok: true, found: "257" }),
    ],
  });
}

export function offlineWorkerNode(): Node {
  return create(NodeSchema, {
    id: WORKER_ID,
    name: "pi-attic",
    hostname: "pi-attic",
    address: "https://pi-attic.local:7443",
    state: NodeState.APPROVED,
    priority: Priority.NEVER,
    diskEncryption: DiskEncryption.UNKNOWN,
    diskEncryptionReason: "its Homestead doesn't report it",
    facts: create(NodeFactsSchema, {
      os: "linux",
      osVersion: "Debian 13",
      cores: 4,
      arch: "arm64",
      memTotalBytes: 416_000_000n,
      disks: [create(NodeDiskSchema, { mount: "/", totalBytes: 32n * GB })],
    }),
    usage: latest(WORKER_ID),
    reportedTime: timestampFromDate(WORKER_LAST_HEARD),
    connected: false,
    lastHeard: timestampFromDate(WORKER_LAST_HEARD),
    // What it found before it went offline: the page does not show it.
    checks: [create(DoctorCheckSchema, { name: "Podman", ok: false, found: "not installed", fix: "manually install Podman 4.9+" })],
  });
}

export function pendingNode(): Node {
  return create(NodeSchema, {
    id: PENDING_ID,
    name: "mac-studio",
    hostname: "mac-studio",
    state: NodeState.PENDING,
    facts: create(NodeFactsSchema, {
      os: "darwin",
      osVersion: "15.2",
      cpuModel: "Apple M2 Max",
      cores: 12,
      arch: "arm64",
      memTotalBytes: 32n * GB,
      disks: [create(NodeDiskSchema, { mount: "/", totalBytes: 1000n * GB })],
      gpuModel: "Apple M2 Max",
      wired: true,
    }),
    joinCode: "482913",
    diskEncryption: DiskEncryption.ENCRYPTED,
    defaultPriority: Priority.NORMAL,
    // The Podman check it sent with its join: its Podman works.
    checks: [create(DoctorCheckSchema, { name: "Podman", ok: true, found: "5.8.9" })],
  });
}

// Every node, as Watch's snapshot lists them: by name, then id.
export function fixtureSnapshot(): ClusterSnapshot {
  return create(ClusterSnapshotSchema, {
    nodes: [pendingNode(), leaderNode(), offlineWorkerNode(), eligibleNode()],
    leaderId: LEADER_ID,
    missingDataKeyIds: [ELIGIBLE_ID],
  });
}

export function fixtureTokens(): Token[] {
  return [
    create(TokenSchema, {
      id: "tok_5d2e8a1f",
      name: "backup-script",
      scope: TokenScope.READ,
      created: timestampFromDate(new Date(2026, 10, 20, 18, 5)),
    }),
    create(TokenSchema, {
      id: "tok_9c4b7e3a",
      name: "deploy from laptop",
      scope: TokenScope.WRITE,
      created: timestampFromDate(new Date(2026, 11, 1, 8, 42)),
    }),
  ];
}

export const CREATED_TOKEN_PLAINTEXT = "hst_8Jq2vX0dLr5sNw3pYc7eTb9uKm4aHf6g";
// The cluster's refusal of TokenService.Create while it is open.
export const TOKEN_REFUSED_WHILE_OPEN =
  "api: no token is made while the cluster is open: while no admin password is set, every call is allowed with no credential, so set a password first";
export const CA_FINGERPRINT = "5e0c3a9f7d21b4e86a1f0c9d3b7e5a2f4c8d6b0e1a3f5c7e9d2b4a6c8e0f1a3b";
export const CLUSTER_CA_CERT_PEM =
  "-----BEGIN CERTIFICATE-----\nMIIBclusterCAfixtureclusterCAfixture\n-----END CERTIFICATE-----\n";
export const WEB_CA_CERT_PEM =
  "-----BEGIN CERTIFICATE-----\nMIIBwebCAfixturewebCAfixturewebCA\n-----END CERTIFICATE-----\n";

export interface FixtureStart {
  // SetupService.Status says the setup form is to be shown.
  setupNeeded: boolean;
  // An admin password is set. Until one is, the cluster is open: every call
  // is allowed with no session.
  passwordSet: boolean;
  // The browser holds a valid session.
  loggedIn: boolean;
}

// What UpdatesService answers of an update to v0.2.0: one there is to start;
// one under way, whose last node is done; one that stopped; one that is done
// everywhere; one done but for a node that is off, with v0.2.1 out; and a check
// that failed.
export type FixtureUpdate = "available" | "running" | "stopped" | "done" | "newer" | "failed-check";
export function fixtureUpdate(state: FixtureUpdate): UpdateStatus {
  switch (state) {
    case "available":
      return create(UpdateStatusSchema, {
        newest: "v0.2.0",
        available: true,
        summary: "v0.2.0 available",
        found: "v0.2.0 available",
        offer: "v0.2.0",
      });
    case "done":
      return create(UpdateStatusSchema, {
        standing: "v0.2.0 installed; no recent check for updates",
        update: { version: "v0.2.0", state: UpdateState.DONE, summary: "v0.2.0 installed" },
      });
    case "newer":
      return create(UpdateStatusSchema, {
        newest: "v0.2.1",
        available: true,
        summary: "v0.2.0 installed, but for pi-attic (off); v0.2.1 available",
        found: "v0.2.1 available",
        offer: "v0.2.1",
        update: { version: "v0.2.0", state: UpdateState.DONE },
      });
    case "failed-check": {
      const failed = "update check failed: can't reach the releases";
      return create(UpdateStatusSchema, { checkError: "can't reach the releases", summary: failed, found: failed });
    }
  }
  const node = (nodeId: string, name: string, version: string, summary: string) => ({ nodeId, name, version, summary });
  const done = node(ELIGIBLE_ID, "pi-garage", "v0.2.0", "done");
  if (state === "running") {
    return create(UpdateStatusSchema, {
      newest: "v0.2.0",
      summary: "v0.2.0 installing",
      canStop: true,
      update: {
        version: "v0.2.0",
        state: UpdateState.RUNNING,
        nodes: [node(LEADER_ID, "nuc-office", "v0.1.0", "waiting"), node(WORKER_ID, "pi-attic", "v0.1.0", "off"), done],
      },
    });
  }
  return create(UpdateStatusSchema, {
    newest: "v0.2.0",
    summary: "v0.2.0 stopped: nuc-office: disk full",
    offer: "v0.2.0",
    update: {
      version: "v0.2.0",
      state: UpdateState.STOPPED,
      detail: "nuc-office: disk full",
      nodes: [node(LEADER_ID, "nuc-office", "v0.1.0", "failed: disk full"), node(WORKER_ID, "pi-attic", "v0.1.0", "off"), done],
    },
  });
}

export interface FixtureOverrides {
  setup?: Partial<ServiceImpl<typeof SetupService>>;
  auth?: Partial<ServiceImpl<typeof AuthService>>;
  tokens?: Partial<ServiceImpl<typeof TokenService>>;
  cluster?: Partial<ServiceImpl<typeof ClusterService>>;
  nodes?: Partial<ServiceImpl<typeof NodesService>>;
  workloads?: Partial<ServiceImpl<typeof WorkloadsService>>;
  secrets?: Partial<ServiceImpl<typeof SecretsService>>;
  images?: Partial<ServiceImpl<typeof ImagesService>>;
  recipes?: Partial<ServiceImpl<typeof RecipesService>>;
  jobs?: Partial<ServiceImpl<typeof JobsService>>;
  updates?: Partial<ServiceImpl<typeof UpdatesService>>;
}

function untilAborted(signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.resolve();
  return new Promise((resolve) => signal.addEventListener("abort", () => resolve(), { once: true }));
}

// The scheduled jobs: the daily check, which found updates, and a paused
// restart that has not run.
export function fixtureJobs(): Job[] {
  const at = (hours: number) => timestampFromDate(new Date(NOW.getTime() + hours * 3_600_000));
  return [
    create(JobSchema, {
      name: "check-images",
      schedule: "0 4 * * *",
      zone: "Europe/Paris",
      procedure: "ImagesService/Check",
      nextRun: at(17),
      lastRun: { due: at(-6), started: at(-6), finished: at(-6), result: JobRun_Result.DONE, detail: "3 image updates" },
    }),
    create(JobSchema, {
      name: "nightly-restart",
      schedule: "30 1 * * 0",
      zone: "Europe/Paris",
      procedure: "WorkloadsService/Restart",
      request: '{"name":"db"}',
      paused: true,
    }),
  ];
}

// A Watch stream: the snapshot, then nothing until the caller ends it.
export async function* snapshotThenHold(
  snapshot: ClusterSnapshot,
  signal: AbortSignal,
): AsyncGenerator<NodesServiceWatchResponse> {
  yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: snapshot } });
  await untilAborted(signal);
}

// The images in the fixture cluster's registry, pushed to the leader: two
// tags of one repository, whose images share their base layers, and one of
// another; the copies of the registry's folder on the two store nodes are
// in sync.
export function fixtureImages(): ImagesServiceListResponse {
  return create(ImagesServiceListResponseSchema, {
    images: [
      {
        repository: "home/backup",
        tag: "latest",
        digest: "sha256:3b9f0c2e7d41a6851f0e9c3d7b2a5e8f4c1d6b0a9e3f7c2d5b8a1e4f0c6d9b37",
        sizeBytes: 12_700_000n,
        pushedAt: timestampFromDate(new Date(2026, 10, 28, 9, 12)),
        usedBy: ["backup"],
      },
      {
        repository: "home/dashboard",
        tag: "1.5",
        digest: "sha256:c4f7a0d3e6b9c2f5a8e1d4b7c0f3a6e9d2b5c8f1a4e7d0b3c6f9a2e5d8b1c4f7",
        sizeBytes: 49_100_000n,
        pushedAt: timestampFromDate(new Date(2026, 11, 3, 18, 5)),
        usedBy: ["dashboard"],
      },
      {
        repository: "home/dashboard",
        tag: "1.4",
        digest: "sha256:8e1d4a7c0f3b6e9d2a5c8f1b4e7a0d3c6f9b2e5a8d1c4f7b0e3a6d9c2f5b8e14",
        sizeBytes: 48_200_000n,
        pushedAt: timestampFromDate(new Date(2026, 10, 30, 17, 40)),
      },
    ],
    totalBytes: 71_600_000n,
    pushAddress: "nuc-office.local:7443",
    recipes: ["home/dashboard"],
    others: [{ name: "docker.io/library/nginx:1.29", usedBy: ["web"] }],
    clusterCopies: [
      { nodeId: LEADER_ID, nodeName: "nuc-office", folder: "/images", state: ClusterCopyState.IN_SYNC },
      { nodeId: ELIGIBLE_ID, nodeName: "pi-garage", folder: "/images", state: ClusterCopyState.IN_SYNC },
    ],
  });
}

// The old images: two on the leader, one of them with no name left, a node
// whose Podman doesn't answer, and the registry's.
export function fixtureOldImages(): ImagesServiceListOldResponse {
  return create(ImagesServiceListOldResponseSchema, {
    nodes: [
      {
        nodeId: LEADER_ID,
        nodeName: "nuc-office",
        images: [
          {
            id: "5d2f8b1e4a7c0d3f6b9e2c5a8f1d4b7e0a3c6d9f2b5e8a1c4d7f0b3e6a9c2d5f",
            names: ["docker.io/library/postgres:16"],
            sizeBytes: 451_000_000n,
            createdAt: timestampFromDate(new Date(2026, 8, 14, 3, 20)),
          },
          {
            id: "9a1c3e5f7b2d4f6a8c0e1b3d5f7a9c2e4b6d8f0a1c3e5b7d9f2a4c6e8b0d1f3a",
            sizeBytes: 49_000_000n,
            createdAt: timestampFromDate(new Date(2026, 10, 2, 12, 0)),
          },
        ],
      },
      { nodeId: ELIGIBLE_ID, nodeName: "pi-garage", error: "Podman didn't answer" },
    ],
    registry: fixtureImages().images.filter((i) => i.tag === "1.4"),
  });
}

const FIXTURE_COMMIT = "3f9c2a1b7d0e4c8a9b1f2e3d4c5b6a7980716253";

// The recipe of the fixture's home/dashboard image, hosted by the cluster.
export function fixtureRecipe(): Recipe {
  return create(RecipeSchema, {
    name: "home/dashboard",
    url: "ssh://git@nuc-office.local:7422/home/dashboard",
    lastBuild: { commit: FIXTURE_COMMIT, ref: "refs/heads/main", tag: "1.5", state: RecipeBuild_State.BUILT },
  });
}

// The containers of the fixture cluster: none yet.
function fixtureWorkloads(): WorkloadsView {
  return create(WorkloadsViewSchema, { workloads: [] });
}

// A workloads Watch stream: the view, then nothing until the caller ends it.
export async function* viewThenHold(
  view: WorkloadsView,
  signal: AbortSignal,
): AsyncGenerator<WorkloadsServiceWatchResponse> {
  yield create(WorkloadsServiceWatchResponseSchema, { view });
  await untilAborted(signal);
}

// The public API, answering from the fixtures. It keeps three facts: whether
// setup is needed, whether an admin password is set, and whether the browser
// is logged in, so the preview can walk from Setup to Login to the Frame, and
// from the open Frame to one with a password. Any password logs in. Changes
// to nodes, tokens and images succeed and change nothing, but for a token
// made while the cluster is open, which is refused, as the cluster refuses
// it.
// overrides replace single methods, for the tests.
export function fixtureTransport(
  start: FixtureStart = { setupNeeded: false, passwordSet: true, loggedIn: true },
  overrides: FixtureOverrides = {},
): Transport {
  let setupNeeded = start.setupNeeded;
  let passwordSet = start.passwordSet;
  let loggedIn = start.loggedIn;
  const session = (): void => {
    if (passwordSet && !loggedIn) throw new ConnectError("no valid session", Code.Unauthenticated);
  };

  return createRouterTransport(({ service }) => {
    service(SetupService, {
      status: () => ({ needed: setupNeeded, passwordSet }),
      complete: (req) => {
        if (req.code === "") {
          if (passwordSet) throw new ConnectError("auth: an admin password is set already", Code.FailedPrecondition);
          passwordSet = true;
          return {};
        }
        if (!setupNeeded) throw new ConnectError("no setup code is waiting to be used", Code.FailedPrecondition);
        setupNeeded = false;
        passwordSet = true;
        loggedIn = false;
        return {};
      },
      ...overrides.setup,
    });
    service(AuthService, {
      login: () => {
        if (!passwordSet) throw new ConnectError("auth: no admin password is set", Code.FailedPrecondition);
        loggedIn = true;
        return {};
      },
      logout: () => {
        session();
        loggedIn = false;
        return {};
      },
      changePassword: () => {
        session();
        loggedIn = false;
        return {};
      },
      ...overrides.auth,
    });
    service(TokenService, {
      list: () => {
        session();
        return { tokens: fixtureTokens() };
      },
      create: (req) => {
        session();
        if (!passwordSet) throw new ConnectError(TOKEN_REFUSED_WHILE_OPEN, Code.FailedPrecondition);
        const token = create(TokenSchema, {
          id: "tok_1a2b3c4d",
          name: req.name,
          scope: req.scope,
          created: timestampFromDate(NOW),
        });
        return { token, plaintext: CREATED_TOKEN_PLAINTEXT };
      },
      revoke: () => {
        session();
        return {};
      },
      ...overrides.tokens,
    });
    service(ClusterService, {
      info: () =>
        create(ClusterServiceInfoResponseSchema, {
          caFingerprint: CA_FINGERPRINT,
          caCertPem: CLUSTER_CA_CERT_PEM,
          webCaCertPem: WEB_CA_CERT_PEM,
        }),
      ...overrides.cluster,
    });
    service(NodesService, {
      async *watch(_req, ctx) {
        session();
        yield* snapshotThenHold(fixtureSnapshot(), ctx.signal);
      },
      history: (req) => {
        session();
        return { samples: fixtureHistory(req.id) };
      },
      approve: () => {
        session();
        return {};
      },
      reject: () => {
        session();
        return {};
      },
      remove: () => {
        session();
        return { confirmed: true };
      },
      update: () => {
        session();
        return { confirmed: true };
      },
      ...overrides.nodes,
    });
    service(WorkloadsService, {
      async *watch(_req, ctx) {
        session();
        yield* viewThenHold(fixtureWorkloads(), ctx.signal);
      },
      ...overrides.workloads,
    });
    service(SecretsService, {
      listNames: () => {
        session();
        return { names: FIXTURE_SECRET_NAMES };
      },
      set: () => {
        session();
        return {};
      },
      ...overrides.secrets,
    });
    service(ImagesService, {
      list: () => {
        session();
        return fixtureImages();
      },
      check: () => {
        session();
        return { checks: [] };
      },
      listOld: () => {
        session();
        return fixtureOldImages();
      },
      removeOld: () => {
        session();
        return {};
      },
      removeOldTags: () => {
        session();
        return {};
      },
      remove: () => {
        session();
        return {};
      },
      ...overrides.images,
    });
    service(UpdatesService, {
      status: () => {
        session();
        return { status: {} };
      },
      ...overrides.updates,
    });
    service(JobsService, {
      list: () => {
        session();
        return { jobs: fixtureJobs() };
      },
      pause: () => {
        session();
        return {};
      },
      resume: () => {
        session();
        return {};
      },
      remove: () => {
        session();
        return {};
      },
      run: () => {
        session();
        return {};
      },
      ...overrides.jobs,
    });
    service(RecipesService, {
      list: () => {
        session();
        return { recipes: [fixtureRecipe()] };
      },
      commits: () => {
        session();
        return {
          commits: [
            {
              hash: FIXTURE_COMMIT,
              subject: "Add the chart page",
              author: "Sam",
              time: timestampFromDate(new Date(2026, 11, 3, 18, 5)),
            },
          ],
        };
      },
      files: () => {
        session();
        return {
          commit: FIXTURE_COMMIT,
          files: [
            { path: "Containerfile", size: 54n },
            { path: "logo.png", size: 4200n },
          ],
        };
      },
      file: (req) => {
        session();
        return req.path === "logo.png"
          ? { content: { case: "notShown" as const, value: true } }
          : { content: { case: "text" as const, value: "FROM docker.io/library/nginx:1.29\nCOPY . /srv\n" } };
      },
      async *log() {
        session();
        yield { event: { case: "output" as const, value: new TextEncoder().encode("STEP 1/2: FROM nginx\n") } };
        yield { event: { case: "build" as const, value: fixtureRecipe().lastBuild! } };
      },
      async *build() {
        session();
        yield { event: { case: "build" as const, value: fixtureRecipe().lastBuild! } };
      },
      deploy: () => {
        session();
        return { containers: [] };
      },
      ...overrides.recipes,
    });
  });
}
