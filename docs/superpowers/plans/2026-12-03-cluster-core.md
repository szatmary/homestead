# Homestead Cluster Core Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the Homestead daemon to the point where machines form a cluster, pick a leader without voting, share one replicated store, and are managed from a browser and a command-line tool.

**Architecture:** One Go binary. Each daemon keeps a bbolt store of versioned records that merge item by item, heartbeats every other member over mutual TLS, and independently picks the lowest-ranked eligible node as leader. One HTTPS port serves node-to-node calls, the public Connect API, and an embedded Svelte page; the TLS server name decides whether a client certificate is demanded.

**Tech Stack:** Go 1.26+, `connectrpc.com/connect`, `buf`, `go.etcd.io/bbolt`, `golang.org/x/crypto` (XChaCha20-Poly1305, Argon2id), HPKE (RFC 9180), `github.com/google/uuid`, `github.com/shirou/gopsutil/v4`, a pure-Go mDNS library, Svelte 5 + TypeScript + Vite + `@connectrpc/connect-web`.

**Spec:** `docs/superpowers/specs/2026-12-02-cluster-core-design.md` (parent: `docs/superpowers/specs/2026-12-02-homestead-architecture-design.md`). Section numbers below ("spec §7") refer to the cluster-core spec. Read both before starting.

## Global Constraints

- Module path: `github.com/szatmary/homestead`.
- cgo is allowed (owner, 2026-12-03). The core needs none, so `CGO_ENABLED=0 go build ./...` still passes for `linux/arm64`, `linux/amd64`, `darwin/arm64`. Adding a dependency that needs cgo changes how the binary is cross-built and tested on the Pi boards: raise it as a concern in your report, never add one silently.
- One binary, `homestead`. The daemon is `homestead daemon`.
- One listening TCP port, default `7443`. Node connections use TLS server name `node.homestead.internal`.
- Data directory: `/var/lib/homestead` (Linux), `/Library/Application Support/Homestead` (macOS), `--data-dir` overrides. Mode `0700`, key files `0600`, owner root. The daemon refuses to start if a key file is readable by anyone else, naming the file.
- Timings: heartbeat every `2s`; peer down after `10s`; probation `60s` (a cluster setting); clock-skew limit `10m`; leader hand-off timeout `30s`; pending join expires after `1h`; node certificate valid `30 days`, renewed at two thirds; CA valid `10 years`; session `30 days`; usage sampled every `5s`; history `720` samples per node.
- Keys (post-quantum required by the owner, 2026-12-03; spec §4, §9): ML-DSA-65 for the cluster CA and node certificates; ECDSA P-256 only for the web CA and the web certificates browsers see; TLS 1.3 with hybrid ML-KEM groups only, on every connection; HPKE with hybrid ML-KEM-768 + X25519 for unwrapping; data key 32 random bytes with XChaCha20-Poly1305.
- Only the leader writes to the store. A write is acknowledged once on the leader's disk.
- No fallbacks. A condition that should not happen is a hard error with a specific message. The clock, discovery, and dialer interfaces exist only as test seams; each has exactly one real implementation.
- No API call returns a secret value. No call lets a node assert who a caller is.
- Generated protobuf code is committed. The built web UI is not.
- Work on a branch named `cluster-core`. Commit at the end of every task.
- If any check in Task 0 fails, stop and report to the owner. Do not work around it.

## Review Focus

Failure modes the spec implies that are most likely to bite a user. Each has a test in the task named.

1. **A caller sets or deletes a secret whose name starts with `system/`** (the CA key, password hash). Expected: refused with a permission error; the system secret is untouched. → Task 17.
2. **`store.db` is truncated or corrupt at start.** Expected: the daemon exits with an error naming the file; it does not panic or start with an empty store. → Task 2 and Task 19.
3. **Port 7443 is already in use.** Expected: the daemon exits with an error naming the port. → Task 19.
4. **`homestead init` or `homestead join` on a node that is already a member or already joining.** Expected: refused with an error stating the current state; nothing is overwritten. → Task 19.
5. **The GPU tool exists but fails or prints unexpected output.** Expected: GPU usage is reported as unavailable, the error is logged once, and CPU, memory, and disk sampling continue. → Task 8.

---

## File Structure

```
cmd/homestead/main.go                 subcommand dispatch only
proto/homestead/v1/records.proto      values stored in records
proto/homestead/v1/peer.proto         node-only service
proto/homestead/v1/public.proto       public services
proto/homestead/v1/local.proto        local-socket service
gen/                                  generated Go (committed)
internal/clock/                       Clock interface, Real, Fake
internal/hlc/                         version stamps
internal/store/                       records on bbolt, merge rule, digest
internal/records/                     typed read helpers over the store
internal/nodefiles/                   identity, certificates, member cache on disk
internal/secrets/                     seal/open, wrap/unwrap, keyring, housekeeping
internal/ca/                          CA, node certificates, peer verification
internal/joincode/                    commit-then-reveal short code
internal/rank/                        priority, capability tier, rank
internal/nodeinfo/                    fixed facts, usage, GPU sources, history
internal/transport/                   TLS server config, node HTTP client
internal/membership/                  peer table, skew, eligibility, leader choice
internal/replication/                 merge on connect, live stream
internal/join/                        join exchange, renewal, member list for workers
internal/auth/                        password, setup code, sessions, tokens, limiter
internal/api/                         public service handlers, forwarding
internal/discovery/                   Discoverer interface (Task 12), mDNS implementation (Task 18)
internal/daemon/                      cluster engine (core.go), role changes and leaving (lifecycle.go), states, local socket
internal/service/                     systemd and launchd install
internal/cli/                         commands, client config, CA pinning
internal/clustertest/                 in-process multi-node harness and scenarios
web/                                  Svelte app; web/embed.go embeds web/dist
Makefile, buf.yaml, buf.gen.yaml
docs/real-machine-checklist.md
```

Every task follows the same five steps. They are written out in Task 1 and abbreviated afterwards as: **tests → fail → implement → pass → commit**.

---

### Task 0: Risk checks

Spec §18. Throwaway code in `spikes/`, deleted at the end of the task. No tests.

**Files:**
- Create: `spikes/mdns/main.go`, `spikes/tls/main.go`, `spikes/gpu/main.go`, `spikes/hostfacts/main.go`
- Create: `docs/superpowers/plans/2026-12-03-cluster-core-risk-results.md`

- [ ] **Step 1: Toolchain.** Run `go version` (need 1.26+), `buf --version`, `node --version` (need 20+). Run `go doc crypto/hpke`. Record in the results file whether `crypto/hpke` exists. If it does, Task 4 uses it; if not, Task 4 uses `github.com/cloudflare/circl/hpke`. Record which.
- [ ] **Step 2: mDNS (risk 1).** In `spikes/mdns`, with each candidate library (`github.com/libp2p/zeroconf/v2`, `github.com/brutella/dnssd`): announce service `_homestead._tcp` with TXT `cluster=abc`, `node=<uuid>`, port 7443; browse for it from a second process; announce an A record `homestead.local` → this machine's LAN address as a shared (non-unique) record. Pass: on macOS with the system responder running, the second process sees the service, and `dscacheutil -q host -a name homestead.local` returns the address. Record the library that passes.
- [ ] **Step 3: mDNS on other devices (needs the owner).** Ask the owner to run `ping homestead.local` from a Linux machine and open `http://homestead.local:7443` on a phone while the spike runs. Record results.
- [ ] **Step 4: TLS split (risk 2).** In `spikes/tls`, an `http.Server` whose `tls.Config.GetConfigForClient` returns a config with `ClientAuth: tls.RequireAndVerifyClientCert` when `ClientHelloInfo.ServerName == "node.homestead.internal"` and `tls.NoClientCert` otherwise. Mount one Connect unary handler and one server-streaming handler. Pass: a Go client with a client certificate and that server name completes both calls over HTTP/2; a Go client with the server name but no certificate fails the handshake; `curl -k https://localhost:7443/` gets a response.
- [ ] **Step 5: Browsers (needs the owner).** Ask the owner to open `https://localhost:7443/` in Safari, Chrome, and Firefox. Pass: after accepting the self-signed warning, no client-certificate prompt appears. Record results.
- [ ] **Step 6: Apple GPU (risk 3).** Run `ioreg -r -d 1 -w 0 -c IOAccelerator` without sudo. Pass: output contains `"Device Utilization %"`. Save the raw output as `internal/nodeinfo/testdata/ioreg_apple.txt` for Task 8.
- [ ] **Step 7: Battery and wired detection (risk 4).** In `spikes/hostfacts`, with `CGO_ENABLED=0`: detect battery (Linux: any `/sys/class/power_supply/*/type` equal to `Battery`; macOS: `pmset -g batt` output contains `InternalBattery`) and whether the default-route interface is wired (Linux: route via `/proc/net/route`, wireless if `/sys/class/net/<if>/wireless` exists; macOS: `route -n get default` for the interface, then `networksetup -listallhardwareports` for its type). Pass on this Mac; record that Linux is unverified until Task 22 unless a Linux machine is available.
- [ ] **Step 8: Decide.** If any pass condition failed, stop and report to the owner with the results file. Otherwise `git rm -r spikes`, keep the testdata file and the results file, and commit: `chore: record cluster core risk checks`.

---

### Task 1: Clock and version stamps

**Files:**
- Create: `go.mod`, `Makefile`, `cmd/homestead/main.go`
- Create: `internal/clock/clock.go`, `internal/clock/fake.go`, `internal/clock/fake_test.go`
- Create: `internal/hlc/hlc.go`, `internal/hlc/hlc_test.go`

**Interfaces:**
- Produces:
  ```go
  // internal/clock
  type Clock interface {
      Now() time.Time
      NewTicker(d time.Duration) Ticker
      After(d time.Duration) <-chan time.Time
  }
  type Ticker interface { C() <-chan time.Time; Stop() }
  func Real() Clock
  type Fake struct{ /* ... */ }
  func NewFake(start time.Time) *Fake
  func (f *Fake) Advance(d time.Duration)   // fires due tickers and timers
  func (f *Fake) Set(t time.Time)           // jumps, forwards or backwards

  // internal/hlc
  const MaxDrift = 10 * time.Minute
  var ErrFuture = errors.New("hlc: stamp too far in the future")
  type Stamp struct { Wall int64; Counter uint32; Node uuid.UUID } // Wall is Unix milliseconds
  func (a Stamp) Compare(b Stamp) int       // Wall, then Counter, then Node bytes
  func (s Stamp) IsZero() bool
  type Clock struct{ /* ... */ }
  func New(node uuid.UUID, c clock.Clock, latest Stamp) *Clock // latest restores state from disk
  func (c *Clock) Now() Stamp               // strictly later than every stamp issued or observed
  func (c *Clock) Observe(s Stamp) error    // ErrFuture if s.Wall > wall clock + MaxDrift
  func (c *Clock) Latest() Stamp
  func (c *Clock) AheadOfWall() bool        // Latest().Wall > wall clock + MaxDrift
  ```

- [ ] **Step 1: Write the failing tests**

```go
// internal/hlc/hlc_test.go
func TestNowIsMonotonicWhenWallClockStalls(t *testing.T)   // 3 calls at the same instant: each Compare > 0 vs the previous
func TestNowFollowsObservedStampWhenWallIsBehind(t *testing.T) {
    // wall = T; Observe(Stamp{Wall: T+5min}) == nil; Now().Wall == T+5min and Counter > 0
}
func TestObserveRefusesFuture(t *testing.T) {
    // Observe(Stamp{Wall: T+10min+1ms}) == ErrFuture; Latest() unchanged
    // Observe(Stamp{Wall: T+10min}) == nil
}
func TestAheadOfWall(t *testing.T) {
    // New(..., latest=Stamp{Wall: T+11min}).AheadOfWall() == true; after fake.Advance(2*time.Minute) == false
}
func TestCompareOrder(t *testing.T) // Wall beats Counter beats Node
```
`internal/clock/fake_test.go`: `TestAdvanceFiresTicker` (ticker of 2s, Advance(5s) delivers 2 ticks), `TestSetBackwards` (Now() returns the earlier time).

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/...` — Expected: FAIL, packages do not compile.

- [ ] **Step 3: Implement** the signatures above. `go.mod` declares the module path and Go version. `Makefile` targets: `gen` (`buf generate`), `web` (`cd web && npm ci && npm run build`), `build` (`gen`, `web`, `CGO_ENABLED=0 go build -o bin/homestead ./cmd/homestead`), `test` (`go test ./...`), `cross` (builds the three targets). `main.go` prints usage and exits 2.

- [ ] **Step 4: Run to verify pass**

Run: `go test ./internal/...` — Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add -A && git commit -m "feat: add clock seam and hybrid logical clock"
```

---

### Task 2: Store

**Files:**
- Create: `buf.yaml`, `buf.gen.yaml`, `proto/homestead/v1/records.proto`, `gen/…`
- Create: `internal/store/store.go`, `internal/store/merge.go`, `internal/store/store_test.go`, `internal/store/merge_test.go`
- Create: `internal/records/records.go`, `internal/records/records_test.go`

**Interfaces:**
- Consumes: `hlc.Stamp`, `hlc.Clock`.
- Produces:
  ```go
  // internal/store
  type Kind string
  const (KindNode Kind = "node"; KindSecret = "secret"; KindKeyWrap = "keywrap";
         KindToken = "token"; KindSession = "session"; KindSetting = "setting")
  type Key struct { Kind Kind; ID string }
  type Record struct { Key Key; Value []byte; Stamp hlc.Stamp; Deleted bool; Sticky bool }
  type DigestEntry struct { Key Key; Stamp hlc.Stamp; Sticky bool }

  func Wins(a, b Record) bool // true if a replaces b: Sticky beats non-sticky; otherwise later Stamp

  func Open(path string) (*Store, error)           // error names path if the file is not a valid store
  func (s *Store) Close() error
  func (s *Store) Get(k Key) (Record, bool, error) // false for absent or Deleted
  func (s *Store) List(kind Kind) ([]Record, error) // live records only
  func (s *Store) Put(c *hlc.Clock, k Key, value []byte, sticky bool) (Record, error)
  func (s *Store) Delete(c *hlc.Clock, k Key) (Record, error) // writes a Deleted marker
  func (s *Store) Apply(c *hlc.Clock, r Record) (bool, error) // c.Observe then Wins; false if not applied
  func (s *Store) Digest() ([]DigestEntry, error)   // every record including markers
  func (s *Store) NewerThan(remote []DigestEntry) ([]Record, error) // ours that win or that remote lacks
  func (s *Store) Latest() (hlc.Stamp, error)
  func (s *Store) Subscribe() (ch <-chan Record, cancel func()) // every record written or applied
  func (s *Store) Wipe() error                      // delete all records

  // internal/records — decode helpers; no writes
  func Nodes(s *store.Store) ([]*pb.NodeRecord, error)
  func Node(s *store.Store, id uuid.UUID) (*pb.NodeRecord, bool, error)
  func Setting(s *store.Store, name string) (string, bool, error)
  const SettingProbationSeconds = "probation-seconds" // default 60 when unset
  const SettingCurrentDataKey = "current-data-key"
  ```
  `records.proto` messages: `NodeRecord{id, name, cert_public_key, wrap_public_key, state (PENDING|APPROVED|REMOVED), priority (NEVER|PREFER|NORMAL|AVOID), facts, join_code, pending_since}`, `Facts{os, os_version, cpu_model, cores, arch, mem_bytes, disks, gpu_model, battery, wired}`, `SecretRecord{name, sealed, data_key_id, system}`, `KeyWrapRecord{data_key_id, node_id, wrapped}`, `TokenRecord{id, name, scope, sha256, created}`, `SessionRecord{sha256, expires}`, `SettingRecord{name, value}`.
  A node record is written with `Sticky: true` exactly when its state is `REMOVED`.

- [ ] **Step 1: tests**

```go
// merge_test.go — property tests with testing/quick over generated record sets
func TestMergeCommutative(t *testing.T)  // apply set in two random orders into two stores: Digest() equal
func TestMergeIdempotent(t *testing.T)   // apply every record twice: Digest() equal to once
func TestMergeAssociative(t *testing.T)  // (A∪B) then C vs A then (B∪C): Digest() equal
func TestStickyBeatsLaterStamp(t *testing.T) {
    // sticky@T beats non-sticky@T+1h in both apply orders
}
func TestDeletedMarkerBlocksOlderWrite(t *testing.T) {
    // Delete@T2, then Apply live@T1: Get → not found; Digest still has the marker
}
// store_test.go
func TestPutGetList(t *testing.T)
func TestApplyRefusesFutureStamp(t *testing.T)   // Apply with Wall = now+11min → hlc.ErrFuture, nothing stored
func TestNewerThan(t *testing.T)                 // returns exactly the records the remote lacks or loses
func TestSubscribeSeesPutAndApply(t *testing.T)
func TestReopenKeepsRecordsAndLatest(t *testing.T)
func TestOpenCorruptFile(t *testing.T) {
    // write 100 random bytes to path; Open returns an error whose message contains path
}
```
- [ ] **Step 2: fail** — `go test ./internal/store/ ./internal/records/`
- [ ] **Step 3: implement.** One bbolt bucket per `Kind`; key is `ID`; value is a fixed header (stamp, flags) followed by `Value`. `buf.gen.yaml` generates Go into `gen/` with `protoc-gen-go` and `protoc-gen-connect-go`, and TypeScript into `web/src/gen` with `@bufbuild/protoc-gen-es`.
- [ ] **Step 4: pass** — `make gen && go test ./internal/store/ ./internal/records/`
- [ ] **Step 5: commit** — `feat: add versioned record store with merge rule`

---

### Task 3: Node files

**Files:**
- Create: `internal/nodefiles/nodefiles.go`, `internal/nodefiles/nodefiles_test.go`

**Interfaces:**
- Produces:
  ```go
  type Identity struct { ID uuid.UUID; Name string; CertKey *ecdsa.PrivateKey; WrapKey *ecdh.PrivateKey }
  type Local struct { ID uuid.UUID; Name string; Priority pb.Priority } // node.json
  type Member struct { ID uuid.UUID; CertPublicKey []byte; Approved bool; Addr string }
  type ErrInsecure struct{ Path string }
  var ErrNoIdentity = errors.New("nodefiles: no identity")

  func DefaultDir() string
  func NewIdentity(name string) (*Identity, error)          // fresh UUID, P-256 key, X25519 key
  func SaveIdentity(dir string, id *Identity) error          // node.json, node.key (0600, both keys)
  func LoadIdentity(dir string) (*Identity, error)           // ErrNoIdentity; ErrInsecure if node.key mode != 0600
  func SaveLocal(dir string, l Local) error
  func LoadLocal(dir string) (Local, error)
  func SaveCerts(dir string, nodeCertPEM, caCertPEM []byte) error
  func LoadCerts(dir string) (nodeCertPEM, caCertPEM []byte, err error)
  func SaveMembers(dir string, m []Member) error
  func LoadMembers(dir string) ([]Member, error)
  func StorePath(dir string) string                          // dir/store.db
  func SocketPath(dir string) string                         // dir/homestead.sock
  func WipeCluster(dir string) error                         // certs, members, store.db, identity
  ```

- [ ] **tests:** `TestIdentityRoundTrip` (save, load, both keys equal); `TestLoadRefusesWorldReadableKey` (chmod 0644 → `ErrInsecure` with that path); `TestLoadNoIdentity`; `TestWipeClusterRemovesEverything` (dir contains no files afterwards); `TestNewIdentityIsUnique` (two calls, different UUIDs and keys).
- [ ] **fail → implement → pass** — `go test ./internal/nodefiles/`
- [ ] **commit** — `feat: add on-disk node identity and member cache`

---

### Task 4: Secret encryption and key wrapping

**Files:**
- Create: `internal/secrets/seal.go`, `internal/secrets/wrap.go`, `internal/secrets/keyring.go`, `internal/secrets/secrets_test.go`

**Interfaces:**
- Consumes: `store`, `records`, `nodefiles.Identity`.
- Produces:
  ```go
  type DataKey struct { ID string; Key [32]byte }
  type WrapContext struct { Cluster string; KeyID string; Node uuid.UUID }
  var ErrNoKey = errors.New("secrets: data key not held")

  func NewDataKey() (DataKey, error)                        // ID is 16 random bytes, hex
  func Seal(dk DataKey, name string, plaintext []byte) ([]byte, error) // nonce || ciphertext; AAD = name + "\x00" + dk.ID
  func Open(dk DataKey, name string, sealed []byte) ([]byte, error)
  func Wrap(dk DataKey, to *ecdh.PublicKey, wc WrapContext) ([]byte, error)  // HPKE base mode, X25519, info = wc fields
  func Unwrap(wrapped []byte, priv *ecdh.PrivateKey, wc WrapContext) (DataKey, error)

  type Keyring struct{ /* ... */ }
  func NewKeyring(id *nodefiles.Identity, cluster string) *Keyring
  func (k *Keyring) Refresh(s *store.Store) error           // unwrap every keywrap record addressed to this node
  func (k *Keyring) Get(keyID string) (DataKey, error)      // ErrNoKey
  func (k *Keyring) Current(s *store.Store) (DataKey, error)
  func (k *Keyring) OpenSecret(s *store.Store, name string) ([]byte, error)
  const (SecretCAKey = "system/ca-key"; SecretAdminPassword = "system/admin-password"; SecretSetupCode = "system/setup-code")
  const SystemPrefix = "system/"
  ```
  Use the HPKE implementation recorded in Task 0.

- [ ] **tests:** `TestSealOpenRoundTrip`; `TestOpenFailsUnderOtherName` (seal as `a`, open as `b` → error); `TestOpenFailsOnFlippedByte`; `TestSealUsesFreshNonce` (two seals of the same input differ); `TestWrapUnwrapRoundTrip`; `TestUnwrapFailsForOtherNode` / `…OtherKeyID` / `…OtherCluster` (each a changed `WrapContext` field → error); `TestKeyringRefreshFindsOwnWrapsOnly`; `TestKeyringGetUnknownKey` (→ `ErrNoKey`).
- [ ] **fail → implement → pass** — `go test ./internal/secrets/`
- [ ] **commit** — `feat: add secret sealing and per-node key wrapping`

---

### Task 5: CA and peer verification

**Files:**
- Create: `internal/ca/ca.go`, `internal/ca/verify.go`, `internal/ca/ca_test.go`

**Interfaces:**
- Produces:
  ```go
  const NodeCertLifetime = 30 * 24 * time.Hour
  func Create(now time.Time) (certPEM []byte, key *ecdsa.PrivateKey, err error)  // self-signed, 10 years
  func Fingerprint(certPEM []byte) (string, error)                               // hex SHA-256 of the DER
  func SignNode(caCertPEM []byte, caKey *ecdsa.PrivateKey, pub *ecdsa.PublicKey,
                id uuid.UUID, hostname string, now time.Time) ([]byte, error)
      // subject CN = id; DNS names: hostname, hostname+".local", "homestead.local"; server + client usage
  func NeedsRenewal(certPEM []byte, now time.Time) (bool, error)                 // two thirds of lifetime passed
  func PeerID(cert *x509.Certificate) (uuid.UUID, error)

  type MemberLookup func(id uuid.UUID) (certPublicKey []byte, approved bool)
  var ErrRemoved = errors.New("ca: node is not an approved member")
  func VerifyPeer(caCertPEM []byte, lookup MemberLookup, now func() time.Time, allowExpired bool) func(rawCerts [][]byte, _ [][]*x509.Certificate) error
      // spec §9 checks 1–4; hostnames are not checked
  ```

- [ ] **tests:** `TestSignNodeNamesAndLifetime`; `TestNeedsRenewalAtTwoThirds` (false at day 19, true at day 21); `TestVerifyAcceptsApprovedMember`; `TestVerifyRejectsForeignCA`; `TestVerifyRejectsExpired` and `TestVerifyAllowsExpiredWhenAllowed`; `TestVerifyRejectsNotApproved` (→ `ErrRemoved`); `TestVerifyRejectsWrongPublicKey` (certificate signed by the real CA for a member's UUID but another key → error).
- [ ] **fail → implement → pass** — `go test ./internal/ca/`
- [ ] **commit** — `feat: add cluster CA and member-pinned peer verification`

---

### Task 6: Short-code exchange

**Files:**
- Create: `internal/joincode/joincode.go`, `internal/joincode/joincode_test.go`

**Interfaces:**
- Produces:
  ```go
  type Nonce [32]byte
  func NewNonce() (Nonce, error)
  func Commit(n Nonce) [32]byte                                  // SHA-256("homestead-join-commit" || n)
  func VerifyReveal(commit [32]byte, n Nonce) bool               // constant time
  func Code(nodeCertPub, nodeWrapPub []byte, caFingerprint string, nodeNonce, leaderNonce Nonce) string
      // SHA-256 over length-prefixed inputs; first 8 bytes as uint64, mod 1_000_000, zero-padded to 6 digits
  ```

- [ ] **tests:** `TestCodeIsSixDigits`; `TestCodeDeterministic`; `TestCodeChangesWithEachInput` (vary each of the five inputs in turn → different code in at least 99 of 100 random trials); `TestVerifyRevealRejectsOtherNonce`.
- [ ] **fail → implement → pass** — `go test ./internal/joincode/`
- [ ] **commit** — `feat: add commit-then-reveal join code`

---

### Task 7: Rank

**Files:**
- Create: `internal/rank/rank.go`, `internal/rank/rank_test.go`

**Interfaces:**
- Produces:
  ```go
  type TierInput struct { Cores int; MemBytes uint64; Battery bool; Wired bool }
  func Tier(in TierInput) int       // spec §12 table; thresholds are named constants in this file
  type Rank struct { Priority int; Tier int; ID uuid.UUID } // Priority: prefer=1, normal=2, avoid=3
  func (a Rank) Less(b Rank) bool
  func PriorityValue(p pb.Priority) (value int, ranked bool) // NEVER → (0, false)
  func DefaultPriority(battery bool) pb.Priority             // NEVER if battery, else NORMAL
  ```

- [ ] **tests:** `TestTierTable` with rows: battery → 4 regardless of the rest; no battery, 8 cores, 16 GiB, wired → 1; same but wireless → 2; 4 cores, 4 GiB → 2; 2 cores, 8 GiB → 3; 8 cores, 2 GiB → 3. `TestLessOrder` (priority beats tier beats UUID). `TestDefaultPriority`.
- [ ] **fail → implement → pass** — `go test ./internal/rank/`
- [ ] **commit** — `feat: add node rank and capability tier`

---

### Task 8: Node information

**Files:**
- Create: `internal/nodeinfo/facts.go`, `facts_linux.go`, `facts_darwin.go`, `usage.go`, `gpu.go`, `gpu_nvidia.go`, `gpu_amd.go`, `gpu_apple.go`, `history.go`, `nodeinfo_test.go`
- Create: `internal/nodeinfo/testdata/nvidia_smi.csv`, `nvidia_smi_garbage.txt` (the Apple file exists from Task 0)

**Interfaces:**
- Produces:
  ```go
  func ReadFacts() (*pb.Facts, error)
  type GPUUsage struct { Available bool; Percent float64; MemUsed uint64 }
  type Usage struct { At time.Time; CPUPercent float64; MemUsed uint64; Disks []DiskUsage; GPU GPUUsage }
  type DiskUsage struct { Mount string; Used, Total uint64 }
  type GPUSource interface { Read(ctx context.Context) (GPUUsage, error) }
  func DetectGPU() GPUSource            // nvidia if nvidia-smi is on PATH; AMD if gpu_busy_percent exists; Apple on darwin/arm64; otherwise a source that returns Available=false
  type Sampler struct{ /* ... */ }
  func NewSampler(gpu GPUSource, c clock.Clock, log *slog.Logger) *Sampler
  func (s *Sampler) Sample(ctx context.Context) (Usage, error)
  const SampleInterval = 5 * time.Second
  const HistoryLen = 720
  type History struct{ /* ... */ }
  func NewHistory() *History
  func (h *History) Add(node uuid.UUID, u Usage)   // drops samples with the same At as the last one
  func (h *History) Get(node uuid.UUID) []Usage    // oldest first, at most HistoryLen
  func parseNvidiaSMI(out []byte) (GPUUsage, error) // `nvidia-smi --query-gpu=utilization.gpu,memory.used --format=csv,noheader,nounits`, first GPU
  func parseIoreg(out []byte) (GPUUsage, error)     // "Device Utilization %" and "In use system memory"
  func parseAMD(busy, memUsed []byte) (GPUUsage, error)
  ```

- [ ] **tests:** `TestParseNvidiaSMI` (`"37, 2048\n"` → 37%, 2048 MiB in bytes); `TestParseNvidiaGarbage` (→ error); `TestParseIoreg` against the Task 0 file (percent within 0–100, Available true); `TestParseAMD`; `TestSamplerSurvivesFailingGPU` — a `GPUSource` that always errors: `Sample` returns no error, `GPU.Available == false`, CPU and memory are populated, and the logger received exactly one record after three calls (Review Focus 5); `TestHistoryCapsAt720`; `TestHistoryDropsDuplicateTimestamp`; `TestReadFactsOnThisMachine` (cores > 0, mem > 0, arch == `runtime.GOARCH`).
- [ ] **fail → implement → pass** — `go test ./internal/nodeinfo/`. Use gopsutil for CPU, memory, disks, host. Battery and wired detection as recorded in Task 0.
- [ ] **commit** — `feat: add node facts, usage sampling, and GPU sources`

---

### Task 9: Transport

**Files:**
- Create: `internal/transport/server.go`, `internal/transport/client.go`, `internal/transport/transport_test.go`

**Interfaces:**
- Consumes: `ca.VerifyPeer`, `ca.PeerID`.
- Produces:
  ```go
  const NodeServerName = "node.homestead.internal"
  const DefaultPort = 7443
  type CertSource func() (*tls.Certificate, error)   // current node certificate; changes on renewal
  type PeerVerifier func(allowExpired bool) func([][]byte, [][]*x509.Certificate) error

  func ServerTLS(cert CertSource, verify PeerVerifier) *tls.Config
      // GetConfigForClient: ServerName == NodeServerName → RequireAnyClientCert + verify(true) as VerifyPeerCertificate;
      // anything else → NoClientCert. Expiry is re-checked per call by RequireNode.
  func NodePeer(r *http.Request) (id uuid.UUID, expired bool, ok bool) // ok only on a node connection
  func RequireNode(now func() time.Time, allowExpired bool, next http.Handler) http.Handler // 403 otherwise

  type Dialer interface { DialContext(ctx context.Context, network, addr string) (net.Conn, error) }
  func NodeClient(d Dialer, cert CertSource, verify PeerVerifier) *http.Client // HTTP/2, ServerName = NodeServerName
  func PublicClient(d Dialer, caCertPEM []byte) *http.Client                   // verifies against the pinned CA, ServerName "homestead.local"
  func BootstrapClient(d Dialer) (*http.Client, func() []*x509.Certificate)    // no verification; exposes the presented chain. Join only.
  ```

- [ ] **tests** (server on loopback): `TestNodeClientReachesNodeHandler`; `TestNodeHandlerRefusesPublicConnection` (403); `TestNodeNameWithoutCertFailsHandshake`; `TestPublicConnectionSendsNoCertificateRequest` (client's `GetClientCertificate` callback is never invoked); `TestExpiredCertOnlyOnAllowExpiredHandler` (expired certificate reaches a handler wrapped with `allowExpired=true`, gets 403 from one wrapped with `false`); `TestPublicClientRejectsOtherCA`.
- [ ] **fail → implement → pass** — `go test ./internal/transport/`
- [ ] **commit** — `feat: add TLS server split by server name and node client`

---

### Task 10: Membership and leader choice

**Files:**
- Create: `proto/homestead/v1/peer.proto` (service `PeerService`, first RPC `Heartbeat`), `gen/…`
- Create: `internal/membership/table.go`, `eligibility.go`, `runner.go`, `membership_test.go`

**Interfaces:**
- Consumes: `clock.Clock`, `rank.Rank`, `nodeinfo.Usage`, generated `PeerServiceClient`.
- Produces:
  ```go
  const (Interval = 2 * time.Second; DownAfter = 10 * time.Second; SkewLimit = 10 * time.Minute)
  type Heartbeat struct {
      From uuid.UUID; Rank rank.Rank; Ranked bool; Eligible bool; Leader uuid.UUID
      Wall time.Time; Usage nodeinfo.Usage; Peers []PeerAddr
  }
  type PeerAddr struct { ID uuid.UUID; Addr string }
  type Peer struct { Heartbeat; LastSeen time.Time; Skewed bool }

  type Table struct{ /* ... */ }
  func NewTable(self uuid.UUID, c clock.Clock) *Table
  func (t *Table) Observe(hb Heartbeat)               // sets LastSeen = now; Skewed = |hb.Wall - now| > SkewLimit
  func (t *Table) Connected() []Peer                  // LastSeen within DownAfter
  func (t *Table) Peer(id uuid.UUID) (Peer, bool)
  func (t *Table) Forget(id uuid.UUID)
  func (t *Table) MarkSkewed(id uuid.UUID)            // backstop from hlc.ErrFuture
  func (t *Table) KnownAddrs() []PeerAddr
  func (t *Table) OnChange() <-chan struct{}

  type Self struct { Rank rank.Rank; Ranked bool; Eligible bool }
  func (t *Table) Leader(self Self) (uuid.UUID, bool) // lowest rank among self-if-eligible and connected, eligible, non-skewed peers

  type Eligibility struct{ /* ... */ }
  func NewEligibility(c clock.Clock) *Eligibility     // records daemon start
  func (e *Eligibility) ExemptInit()
  func (e *Eligibility) MarkMerged(peer uuid.UUID)
  func (e *Eligibility) ForgetMerged(peer uuid.UUID)  // on disconnect
  func (e *Eligibility) SetResyncPending(p bool)
  func (e *Eligibility) Restart()                     // restart probation
  func (e *Eligibility) Eligible(ranked bool, probation time.Duration, storePeers []uuid.UUID) bool
      // storePeers: connected, ranked, non-skewed peers; all must be merged

  type Runner struct{ /* ... */ }                     // one goroutine per known peer, calling Heartbeat every Interval
  func NewRunner(t *Table, c clock.Clock, clients func(addr string) pbconnect.PeerServiceClient, self func() Heartbeat) *Runner
  func (r *Runner) Run(ctx context.Context) error
  func (r *Runner) Handler() func(context.Context, Heartbeat) Heartbeat // serves the RPC: observe the caller, reply with our own
  ```
  `Heartbeat` is a unary RPC whose response is the responder's own heartbeat, so one successful call in either direction updates both tables.

- [ ] **tests** (Table and Eligibility with `clock.Fake`; no network):
  - `TestPeerDownAfterTenSeconds` (seen at T; `Connected` includes it at T+10s, not at T+10s+1ms)
  - `TestLeaderIsLowestRankedEligible`
  - `TestLeaderSkipsIneligibleAndUnranked`
  - `TestLeaderSkipsSkewedPeer`
  - `TestNoLeaderWhenNobodyEligible` (second return false)
  - `TestSelfLeadsWhenAlone`
  - `TestSkewDetectedFromHeartbeatWall` (Wall = now+10m+1s → Skewed; now+10m → not)
  - `TestEligibleNeedsProbation` (false at 59s, true at 60s with no store peers)
  - `TestEligibleNeedsMergeWithEveryStorePeer`
  - `TestInitExemption` (true at 0s)
  - `TestResyncPendingBlocksEligibility`
  - `TestRunnerLearnsPeersFromPeerList` (two in-process runners plus a third known only via `Peers`: the first table ends up containing the third)
- [ ] **fail → implement → pass** — `make gen && go test ./internal/membership/`
- [ ] **commit** — `feat: add heartbeats, clock-skew detection, and leader choice`

---

### Task 11: Replication

**Files:**
- Modify: `proto/homestead/v1/peer.proto` (add `Merge`, `PushRecords`, `Replicate`), `gen/…`
- Create: `internal/replication/merge.go`, `stream.go`, `replication_test.go`

**Interfaces:**
- Consumes: `store.Store`, `hlc.Clock`, `PeerServiceClient`.
- Produces:
  ```go
  // RPCs: Merge(MergeRequest{digest}) → MergeResponse{records the responder holds that win, responder's digest}
  //       PushRecords(PushRecordsRequest{records}) → PushRecordsResponse{}
  //       Replicate(ReplicateRequest{}) → stream of Record   (leader only; others return FailedPrecondition)
  func MergeWith(ctx context.Context, s *store.Store, c *hlc.Clock, peer pbconnect.PeerServiceClient) error
      // after success both stores hold identical digests; returns hlc.ErrFuture unchanged
  func Follow(ctx context.Context, s *store.Store, c *hlc.Clock, leader pbconnect.PeerServiceClient) error
      // applies the Replicate stream until it ends or ctx is done
  type Server struct{ /* ... */ }
  func NewServer(s *store.Store, c *hlc.Clock, isLeader func() bool) *Server
  func (sv *Server) Merge(...) ; func (sv *Server) PushRecords(...) ; func (sv *Server) Replicate(...)
  func ToProto(store.Record) *pb.Record; func FromProto(*pb.Record) (store.Record, error)
  ```

- [ ] **tests** (two stores, in-process Connect server): `TestMergeWithConverges` (disjoint and conflicting records on each side → equal digests, conflicts resolved by `store.Wins`); `TestMergeWithIsNoOpWhenEqual`; `TestMergeWithFutureStampFails` (peer holds a record 11 minutes ahead → `hlc.ErrFuture`, local store unchanged); `TestFollowAppliesLeaderWrites`; `TestReplicateRefusedWhenNotLeader`.
- [ ] **fail → implement → pass** — `make gen && go test ./internal/replication/`
- [ ] **commit** — `feat: add merge-on-connect and live replication`

---

### Task 12: Cluster harness and core scenarios

**Files:**
- Create: `internal/daemon/core.go` (the cluster engine, without CLI, mDNS, or public API)
- Create: `internal/discovery/discovery.go` (the `Discoverer` interface and `Announcement` type only; exact declarations are in Task 18's Interfaces block)
- Create: `internal/clustertest/harness.go`, `internal/clustertest/net.go`, `internal/clustertest/core_test.go`

**Interfaces:**
- Consumes: everything from Tasks 1–11.
- Produces:
  ```go
  // internal/daemon
  type Config struct {
      DataDir string; ListenAddr string; Hostname string
      Clock clock.Clock; Dialer transport.Dialer; Listen func(addr string) (net.Listener, error)
      Discoverer discovery.Discoverer   // the harness supplies a fake; Core ignores announcements until Task 18
      GPU nodeinfo.GPUSource; Log *slog.Logger
  }
  type Core struct{ /* ... */ }
  func NewCore(cfg Config) (*Core, error)            // loads identity, certificates, store if present
  func (c *Core) Run(ctx context.Context) error      // listener, heartbeats, merge on connect, follow leader, sampler
  func (c *Core) Bootstrap(name string) error        // what `init` does, minus the setup code (Task 19): identity, data key wrapped for self, CA stored as a secret, own APPROVED node record, certificate, exempt probation
  func (c *Core) IsLeader() bool
  func (c *Core) Leader() (uuid.UUID, bool)
  func (c *Core) Store() *store.Store                // nil on workers
  func (c *Core) Write(k store.Key, value []byte, sticky bool) error // error "no leader" / "not leader" unless leading
  func (c *Core) Delete(k store.Key) error           // same rule
  func (c *Core) Ranked() bool                       // this node's priority is not NEVER
  func (c *Core) LeaderClient() (client *http.Client, baseURL string, ok bool) // node client aimed at the current leader
  func (c *Core) Table() *membership.Table
  func (c *Core) ID() uuid.UUID

  // internal/clustertest
  type Cluster struct{ /* ... */ }
  func New(t *testing.T) *Cluster                    // fake clock, in-memory network
  func (c *Cluster) Init() *Node                     // first node, Bootstrap
  func (c *Cluster) AddMember(priority pb.Priority, tier int) *Node // writes an approved node record, keywrap, and certificate directly; the join flow replaces this in Task 14a. Ranked priorities only until Task 14b adds the member list that workers need.
  func (c *Cluster) Cut(a, b *Node); func (c *Cluster) Heal(a, b *Node)
  func (c *Cluster) Partition(groups ...[]*Node); func (c *Cluster) HealAll()
  func (c *Cluster) Stop(n *Node); func (c *Cluster) Start(n *Node)
  func (c *Cluster) Advance(d time.Duration)         // steps the fake clock in 1s increments
  func (c *Cluster) SetNodeClock(n *Node, offset time.Duration) // per-node clock offset
  func (c *Cluster) Eventually(cond func() bool, msg string)   // polls up to 5s real time, then t.Fatal(msg)
  func (c *Cluster) StoresEqual(nodes ...*Node) bool
  ```
  `net.go`: an in-memory network. Each node listens on a name; the cluster's `Dialer` refuses a dial with a connection error when the pair is cut, and closes existing connections for that pair.

- [ ] **Step 1: tests** (spec §17 scenario numbers in brackets)

```go
func TestThreeNodesLowestRankLeads(t *testing.T)            // [1]
func TestLeaderStopsAnotherTakesOverSameState(t *testing.T) // [2] write 10 settings; Stop(leader); Advance(11s);
                                                            //     new leader is next-lowest rank; StoresEqual(survivors); a new write succeeds
func TestBetterNodeTakesOverOnlyAfterProbation(t *testing.T)// [3] still old leader at 59s; new leader at 61s
func TestSplitTwoLeadersThenConverge(t *testing.T)          // [4] Partition; each side leads; write key "a" on both with different values
                                                            //     and distinct keys per side; HealAll; StoresEqual(all); "a" has the later stamp's value
func TestFutureStampRefusedAndPeerSkewed(t *testing.T)      // [8] inject a record stamped now+11m into one store; its peers mark it Skewed
                                                            //     and their stores do not contain the record
func TestSkewedNodeDoesNotBlockLeaderElection(t *testing.T) // [12] SetNodeClock(n, 20m); other two elect a leader within probation+11s;
                                                            //     after SetNodeClock(n, 0) all three StoresEqual
func TestWriteWithoutLeaderFails(t *testing.T)              // all nodes inside probation → Write error contains "no leader"
```
- [ ] **Step 2: fail** — `go test ./internal/clustertest/`
- [ ] **Step 3: implement** `Core` and the harness. On each change of `Table.Connected()`: for every newly connected ranked, non-skewed peer run `replication.MergeWith`, then `Eligibility.MarkMerged`; on `hlc.ErrFuture` call `Table.MarkSkewed`. While not leader and a leader is known, run `replication.Follow` against it. 
- [ ] **Step 4: pass** — `go test ./internal/clustertest/ -count=5` (five runs, to catch timing-dependent failures)
- [ ] **Step 5: commit** — `feat: add cluster engine and in-process cluster tests`

---

### Task 13: Wrap housekeeping

**Files:**
- Create: `internal/secrets/housekeeping.go`, `internal/secrets/housekeeping_test.go`
- Modify: `internal/daemon/` (run housekeeping while leading)
- Create: `internal/clustertest/keys_test.go`

**Interfaces:**
- Produces:
  ```go
  type Housekeeper struct {
      Store *store.Store; Keyring *Keyring; Cluster string
      Write func(k store.Key, value []byte, sticky bool) error
      Delete func(k store.Key) error
  }
  func (h *Housekeeper) Run(ctx context.Context) error // the two steps of spec §8 "Keeping wraps consistent", idempotent
  ```
  There is one data key per cluster, made by init and never rotated (owner, 2026-12-03). The leader runs `Run` after every store change that touches `node` or `keywrap`, and every 60s.

- [ ] **tests:**
  - unit: `TestRunWrapsForEveryEligibleNode`; `TestRunDeletesWrapsOfDemotedNode`; `TestRunDeletesWrapsOfRemovedNode`; `TestRunIsIdempotent` (a second run performs zero writes).
  - cluster: `TestAddedMemberGetsItsWrapFromHousekeeping`: `AddMember` writes no wrap of its own. Housekeeping writes it, and `OpenSecret(SecretCAKey)` then works on the new member.
- [ ] **fail → implement → pass** — `go test ./internal/secrets/ ./internal/clustertest/`
- [ ] **commit** — `feat: add wrap housekeeping`

---

### Task 14a: The join exchange

Task 14 of the original plan, split by the controller (2026-12-03) into 14a (joining) and 14b (renewal and workers), and corrected for the post-quantum keys (three node keys, two CAs) and for housekeeping as the only writer of wraps (spec §8).

**Files:**
- Create: `proto/homestead/v1/join.proto` (`JoinService`: `JoinStart`, `JoinReveal`, `JoinAwait`), `gen/…`
- Create: `internal/join/server.go`, `client.go`, `join_test.go`
- Modify: `internal/daemon/` (route by TLS server name: node connections to the node mux behind `RequireNode`, any other name to the public mux, which serves `JoinService`; the leader runs `ExpirePending`; a ranked joiner starts with a store seeded from `APPROVED`'s members), `internal/clustertest/harness.go` (`AddMember` now runs the real join and approves it)
- Create: `internal/clustertest/join_test.go`

**Interfaces:**
- Produces:
  ```go
  // JoinService is served on the public mux: the joining node has no certificate, and connects with
  // transport.BootstrapClient (server name tool.homestead.internal).
  // JoinStart{cert_public_key, wrap_public_key, web_public_key, name, hostname, facts, commit}
  //            → {ca_cert_pem, web_ca_cert_pem, leader_nonce, join_id}
  // JoinReveal{join_id, node_nonce} → {}   (leader verifies the commit, checks the keys with records.Check, writes the PENDING record with the code)
  // JoinAwait{join_id} → stream: PENDING … then APPROVED{node_cert_pem, web_cert_pem, members} or REJECTED
  //   `members` are the cluster's node records with their stamps: the new node verifies peers from them at once,
  //   and a ranked node applies them to its new store with store.ApplyBatch before its first merge.
  type Server struct{ /* ... */ }
  type Deps interface { /* the subset of *daemon.Core the server uses, declared here to avoid an import cycle:
                           IsLeader, LeaderClient, Store, Write, Delete, IssueCerts, Clock, and the two CA certificates */ }
  func NewServer(d Deps) *Server                               // a non-leader relays the three join calls to the leader
  func (s *Server) Approve(id uuid.UUID, p pb.Priority) error  // PENDING → APPROVED with priority p; housekeeping writes a ranked node's wrap
  func (s *Server) Reject(id uuid.UUID) error                  // deletes the PENDING record; the waiting node is told REJECTED
  func (s *Server) ExpirePending(now time.Time) error          // deletes PENDING records older than 1h

  type Progress struct { Code string; State pb.JoinState; Err error }
  func Join(ctx context.Context, dir string, name string, addr string, d transport.Dialer, facts *pb.Facts) (<-chan Progress, error)
      // new identity; BootstrapClient; exchange; afterwards trusts only the two CAs from JoinStart
      // (ca.ParseClusterCA for the cluster CA); on APPROVED saves the certificates and, for a ranked node, the seeded store
  ```
  Certificates are issued when `JoinAwait` delivers `APPROVED`, by `Core.IssueCerts`, which refuses a node that is not APPROVED. A leader change between approval and delivery then needs nothing carried over.

  Limits (controller's values; an unauthenticated caller must not be able to fill memory or the store): at most 16 exchanges between `JoinStart` and `JoinReveal` at once, each forgotten after 5 minutes; at most 16 PENDING records. A call over a limit fails with `ResourceExhausted`, naming the limit.

  Node-record deletion (controller's ruling, 2026-12-03): only a PENDING record may be deleted (rejection, expiry). The leader's write path refuses deleting any other node record. A node whose own node record is missing from its store keeps running as a non-member: it logs at Error once and reports it, and it is never fatal.

- [ ] **tests:**
  - `TestJoinApproveProducesMember` — codes on both sides match; the node holds a node certificate that `ca.VerifyPeer` accepts and a web certificate from the web CA.
  - `TestJoinRejected` — client receives REJECTED; no node record remains live.
  - `TestTamperedExchangeShowsDifferentCodes` [7] — a relay substitutes, in turn, each of the joiner's three public keys, the cluster CA, and the web CA: each time the code the joiner prints differs from the code in the PENDING record.
  - `TestFalseRevealRejected` — `JoinReveal` with a nonce not matching the commit → error, no record written.
  - `TestPendingExpiresAfterOneHour`.
  - `TestJoinLimits` — the 17th exchange in flight and the 17th PENDING record are refused with `ResourceExhausted`; an exchange not revealed within 5 minutes is forgotten.
  - `TestJoinViaNonLeaderIsRelayed`.
  - `TestRankedJoinerStartsWithSeededStore` — an approved NORMAL joiner's store holds every node record before its first merge; housekeeping then writes its wrap and `OpenSecret(SecretCAKey)` works on it.
  - `TestRemovedNodeRefused` [6] — record set to REMOVED (sticky): its heartbeat call fails with `ca.ErrRemoved`.
  - `TestForgedCertWithMemberUUIDRefused` [19] — certificate signed with the real CA key for an approved UUID but a new key pair → refused.
  - `TestDeletingANonPendingNodeRecordIsRefused` — the leader's `Delete` of an APPROVED or REMOVED node record fails and changes nothing.
  - `TestNodeWhoseRecordIsMissingKeepsRunning` — a deletion of B's own record reaches B: B logs once at Error, keeps running, and `NewCore` on B's directory starts.
- [ ] **fail → implement → pass** — `make gen && go test ./internal/join/ ./internal/clustertest/ -count=3`
- [ ] **commit** — `feat: add the join exchange`

---

### Task 14b: Certificate renewal and workers

**Files:**
- Modify: `proto/homestead/v1/peer.proto` (add `RenewCert`, `Members`), `gen/…`
- Create: `internal/join/renew.go`, `members.go`, and their tests
- Modify: `internal/daemon/` (renewal; worker mode: a NEVER member runs with no store and takes its member view from the `Members` stream, cached in `members.json`)
- Create: `internal/clustertest/worker_test.go`, `internal/clustertest/renew_test.go`

**Interfaces:**
- Produces:
  ```go
  // RenewCert{hostname} → {node_cert_pem, web_cert_pem}   node connection; the one call that accepts an expired
  //   certificate (RequireNode with allowExpired). Never relayed, since the caller's identity is the request:
  //   a non-leader refuses with the leader's id and address, and the caller retries there.
  // Members{} → stream of MemberList{members, own NodeRecord}   node connection; served by any leader-eligible
  //   node from its own store; for workers
  func Renew(ctx context.Context, leader pbconnect.PeerServiceClient, dir string, hostname string) error
  ```
  A node checks its certificates at start and every hour, and renews both when `ca.NeedsRenewal` says so (two thirds of 30 days) or when its hostname differs from the one its certificate names. The leader renews its own certificates through `Core.IssueCerts`, with no RPC. The node swaps the new certificates in without a restart.

- [ ] **tests:**
  - `TestExpiredCertRenews` [10] — advance 31 days with the node stopped; on start it renews and heartbeats; a REMOVED node's `RenewCert` is refused.
  - `TestRenewalAtTwoThirdsKeepsKeys` — after 21 days the node holds new certificates for the same certificate and web keys.
  - `TestHostnameChangeRenews` — new certificates name the new hostname.
  - `TestRenewCertOnNonLeaderNamesTheLeader`.
  - `TestWorkerReceivesMemberList` — a `NEVER` node has no store and verifies peers from the pushed list; `members.json` is written, and after a restart the worker verifies peers from it before the stream reconnects.
- [ ] **fail → implement → pass** — `make gen && go test ./internal/join/ ./internal/clustertest/ -count=3`
- [ ] **commit** — `feat: add certificate renewal and the worker member list`

---

### Task 15: Role changes, removal, leaving, and clock-ahead re-sync

**Files:**
- Create: `internal/daemon/lifecycle.go`, `internal/daemon/lifecycle_test.go`
- Modify: `internal/daemon/core.go`
- Create: `internal/clustertest/lifecycle_test.go`

**Interfaces:**
- Produces:
  ```go
  var ErrLastEligible = errors.New("the last leader-eligible node cannot be demoted or removed")
  var ErrHandoffTimeout = errors.New("no leader-eligible node confirmed the change within 30s")
  const HandoffTimeout = 30 * time.Second

  func (c *Core) SetPriority(id uuid.UUID, p pb.Priority) error // ranked→NEVER applies both rules of spec §12; housekeeping then deletes its wrap
  func (c *Core) RemoveNode(id uuid.UUID) error                 // REMOVED + sticky; both rules; housekeeping then deletes its wrap
  func (c *Core) Leave(ctx context.Context, force, destroyCluster bool) error
  func (c *Core) OnRemoved()                                    // called when a verified member answers with ca.ErrRemoved: WipeCluster, return to uninitialized
  func (c *Core) ResyncIfAhead() error                          // spec §12 "A clock that was ahead"
  ```
  Hand-off (spec §12, one 30s deadline): bring one connected eligible peer up to date with `replication.MergeWith` (failure → `ErrHandoffTimeout`, nothing written); write the change; `MergeWith` that peer again so it confirms the change; only then delete local files. An unconfirmed change keeps the files and keeps trying. Promotion: the node sees its own record become ranked (via `Members`), opens a store, merges, refreshes its keyring, restarts probation. Eligibility also requires holding the data key (spec §12): a promoted node is not eligible until housekeeping's wrap for it arrives and unwraps. Demotion: the node sees its record become `NEVER`, closes and deletes `store.db`.

- [ ] **tests:**
  - `TestPromotedNodeIsNotEligibleUntilItsWrapArrives` — housekeeping held back: the promoted node never reports eligible; once its wrap arrives it becomes eligible after probation.
  - `TestPromotedWorkerUnwrapsOwnKeyAndCanLead` [9][16] — no RPC carries a raw data key (assert with a recording dialer that no response body contains the key bytes); after probation and stopping the others it leads and `OpenSecret(SecretCAKey)` works.
  - `TestRemovingEligibleNodeDeletesItsWrap` [17] — after removal no keywrap for that node remains live, and it receives no further store records.
  - `TestRemovedOnOneSideStaysRemovedAfterHeal` [5] — remove on side A; on side B change that node's name later in time; after heal the record is REMOVED everywhere.
  - `TestDemoteLeaderHandsOffFirst` [14] — write a setting, demote the leader immediately: the new leader holds that setting and the demotion; the old leader has no `store.db`.
  - `TestDemoteLastEligibleRefused` and `TestRemoveLastEligibleRefused` [14] → `ErrLastEligible`, nothing changed.
  - `TestHandoffTimeoutChangesNothing` — leader cut off from all eligible peers: `SetPriority(self, NEVER)` → `ErrHandoffTimeout`; still leader, store intact.
  - `TestUnconfirmedHandoffKeepsFiles` — the link to the chosen peer is cut right after the write: the call reports the change as written but unconfirmed, the node keeps `store.db`, and deletes it once the peer confirms after the link returns.
  - `TestLeaveThenJoinIsNewNode` [15] — new UUID; the old record stays REMOVED.
  - `TestLeaveUnreachableNeedsForce`; `TestLeaveLastEligibleNeedsDestroyCluster`.
  - `TestRemovedNodeWipesItself` — after removal the node's data dir holds no cluster files and its state is uninitialized.
  - `TestClockAheadNodeDiscardsAndResyncs` [13] — node clock +1 day, it writes two records as an isolated leader; clock corrected: it wipes its store, copies a peer's, restarts probation; the two records are gone and their kind and id were logged.
  - `TestClockAheadNodeAloneKeepsStore` — same with no peers: store kept.
- [ ] **fail → implement → pass** — `go test ./internal/daemon/ ./internal/clustertest/ -count=3`
- [ ] **commit** — `feat: add role changes, removal, leaving, and clock-ahead re-sync`

---

### Task 16: Authentication

**Files:**
- Create: `internal/auth/password.go`, `setup.go`, `session.go`, `token.go`, `limiter.go`, `authenticator.go`, `auth_test.go`

**Interfaces:**
- Consumes: `store`, `secrets.Keyring`, `clock.Clock`.
- Produces:
  ```go
  type Scope int
  const (ScopeRead Scope = iota + 1; ScopeWrite; ScopeShell)
  func (s Scope) Allows(need Scope) bool     // Write allows Read; Shell allows only Shell; a session allows everything
  type Principal struct { Session bool; Scope Scope; TokenID string }
  var ErrUnauthenticated, ErrSetupNeeded, ErrSetupDone, ErrBadCode, ErrBadPassword, ErrRateLimited error

  func HashPassword(pw string) (string, error)       // Argon2id, encoded with its parameters
  func VerifyPassword(encoded, pw string) bool
  func NewSetupCode() (code string, hash []byte, err error) // 8 characters from A–Z and 2–9 without I, O, L
  func NewOpaque() (plain string, sum [32]byte, err error)  // 32 random bytes, base64url; SHA-256

  const SessionCookie = "homestead_session"
  const SessionLifetime = 30 * 24 * time.Hour
  type Service struct{ /* store, keyring, clock, write/delete funcs, limiter */ }
  func (s *Service) SetupNeeded() (bool, error)               // true while no admin password secret exists
  func (s *Service) IssueSetupCode() (string, error)          // replaces any existing code
  func (s *Service) CompleteSetup(code, password string) error// sets the password, deletes the code
  func (s *Service) Login(password, addr string) (cookie *http.Cookie, err error) // HttpOnly, Secure, SameSite=Strict
  func (s *Service) Logout(sessionPlain string) error
  func (s *Service) ChangePassword(old, new string) error
  func (s *Service) CreateToken(name string, scope Scope) (plain string, rec *pb.TokenRecord, err error)
  func (s *Service) RevokeToken(id string) error
  func (s *Service) Authenticate(h http.Header) (Principal, error) // cookie, or "Authorization: Bearer <token>"
  func (s *Service) SweepSessions() error                     // delete expired session records

  type Limiter struct{ /* ... */ }
  func NewLimiter(c clock.Clock) *Limiter
  func (l *Limiter) Allow(addr string) bool   // per-address delay doubling from 1s to a 5min cap after each failure; at most 5 attempts per second overall
  func (l *Limiter) Fail(addr string); func (l *Limiter) Succeed(addr string)
  ```
  Tune Argon2id so `HashPassword` takes under one second on a Raspberry Pi 4; start from memory 64 MiB, 3 passes, 2 lanes.

- [ ] **tests:** `TestSetupFlow` (needed → code → complete → not needed; reusing the code → `ErrSetupDone`); `TestSetupWrongCode`; `TestLoginSetsStrictCookie` (flags asserted); `TestLoginWrongPassword`; `TestSessionExpiresAfter30Days` (valid at 29d23h, `ErrUnauthenticated` at 30d+1s); `TestLogoutInvalidatesSession`; `TestTokenScopes` (read token: `Allows(ScopeWrite)` false; write token: `Allows(ScopeRead)` true); `TestRevokedTokenRejected`; `TestTokenPlainNeverStored` (no store value contains the plaintext); `TestLimiterBacksOffPerAddress` (after 3 failures from one address the next `Allow` is false until the delay passes; another address is unaffected); `TestLimiterGlobalCap`; `TestResetPasswordIssuesNewCode`.
- [ ] **fail → implement → pass** — `go test ./internal/auth/`
- [ ] **commit** — `feat: add setup code, password login, sessions, and scoped tokens`

---

### Task 17: Public API and forwarding

**Files:**
- Create: `proto/homestead/v1/public.proto`, `gen/…`
- Create: `internal/api/policy.go`, `interceptor.go`, `forward.go`, `setup.go`, `authsvc.go`, `tokens.go`, `cluster.go`, `nodes.go`, `secrets.go`, `api_test.go`
- Modify: `internal/daemon/core.go` (mount handlers)
- Create: `internal/clustertest/api_test.go`

**Interfaces:**
- Consumes: `auth.Service`, `join.Server`, `nodeinfo.History`, and `*daemon.Core` through interfaces declared in `internal/api`.
- Produces — services in `public.proto` (spec §15):

  | Service | RPC | Access |
  |---|---|---|
  | `SetupService` | `Status`, `Complete` | none |
  | `AuthService` | `Login`, `Logout`, `ChangePassword` | none / session / session |
  | `TokenService` | `Create`, `List`, `Revoke` | write / read / write |
  | `ClusterService` | `Info` (fingerprint, leader, CA certificate PEM) | none |
  | `NodesService` | `List`, `Get`, `Watch` (stream), `History` | read |
  | `NodesService` | `Approve`, `Reject`, `Remove`, `Update` (name, priority) | write |
  | `SecretsService` | `Set`, `Delete` | write |
  | `SecretsService` | `ListNames` | read |

  ```go
  type Access int // AccessNone, AccessRead, AccessWrite, AccessSession
  type Policy struct { Access Access; Mutates bool }
  var Policies map[string]Policy                  // keyed by Connect procedure name; a test asserts every RPC has an entry
  func NewInterceptor(a *auth.Service) connect.Interceptor // authenticates and checks Policies; the principal goes into the context
  const ForwardedForHeader = "X-Homestead-Forwarded-For"
  type Cluster interface {                        // implemented by *daemon.Core; declared here to avoid an import cycle
      Ranked() bool; IsLeader() bool; LeaderClient() (*http.Client, string, bool)
  }
  func Forwarder(c Cluster, next http.Handler) http.Handler
      // worker: forward every public call to the leader; ranked non-leader: forward calls whose Policy.Mutates is true.
      // Forwarding reverse-proxies the request unchanged (cookie and Authorization included) over transport.NodeClient
      // and sets ForwardedForHeader to the caller's address. The header is honoured only on a node connection
      // and stripped from any request that arrives on a public one.
  ```
  The API's `Node` message carries, for a pending node, `default_priority` computed with `rank.DefaultPriority(facts.battery)`; clients do not compute it.
  `Watch` sends a full snapshot first, then an event for each membership, leader, skew, missing-key, and usage change. GPU usage in API messages uses a oneof of `unavailable` or a value, never zero for unavailable.

- [ ] **tests:**
  - `TestEveryProcedureHasAPolicy` — reflect over the generated service descriptors.
  - `TestReadTokenCannotWrite` (PermissionDenied) and `TestNoCredentialIsUnauthenticated`.
  - `TestSystemSecretNamesRefused` (Review Focus 1) — `Set` and `Delete` with name `system/ca-key` → PermissionDenied; `OpenSecret(SecretCAKey)` returns the original key afterwards. `ListNames` omits `system/` names.
  - `TestNoRPCReturnsSecretValue` — set a secret with a unique marker value; call every read RPC and the Watch snapshot; no response contains the marker.
  - `TestForwardedWriteWithoutCredentialRefused` [11] — a member's node client calls `NodesService.Approve` on the leader with no cookie or token → Unauthenticated.
  - `TestForwardedWriteWithReadTokenRefused` [11] — same with a read token → PermissionDenied.
  - `TestPublicCallerCannotSetForwardedFor` — the header on a public connection does not change which address the limiter charges.
  - `TestWriteViaWorkerReachesLeader` — session cookie obtained from the leader works through a worker; the node becomes approved.
  - `TestSessionSurvivesLeaderChange` — log in, stop the leader, call `NodesService.List` on the new leader with the same cookie → OK.
  - `TestWatchReportsUnavailableGPUDistinctly`.
  - `TestLoginRateLimitedThroughForwarder` — failures via a worker are charged to the original caller's address.
- [ ] **fail → implement → pass** — `make gen && go test ./internal/api/ ./internal/clustertest/ -count=3`
- [ ] **commit** — `feat: add public API with scoped access and credential-preserving forwarding`

---

### Task 18: Discovery and the cluster name

**Files:**
- Create: `internal/discovery/mdns.go`, `discovery_test.go` (`discovery.go` exists from Task 12)
- Modify: `internal/daemon/core.go`, `internal/clustertest/harness.go` (fake `Discoverer`)

**Interfaces:**
- Produces:
  ```go
  const Service = "_homestead._tcp"
  const ClusterName = "homestead.local"
  type Announcement struct { Cluster string; Node uuid.UUID; Addr string } // Addr is host:port
  type Discoverer interface {
      Announce(ctx context.Context, a Announcement) error            // until ctx is done
      Browse(ctx context.Context) (<-chan Announcement, error)
      AnnounceClusterName(ctx context.Context, ip net.IP) error      // unique address record via a carrier service, until ctx is done; re-registers when ip changes
  }
  func NewMDNS(log *slog.Logger) (Discoverer, error)                 // github.com/brutella/dnssd (Task 0 result)
  ```
  `Core`: every member announces itself and browses; an announcement with a matching cluster fingerprint becomes a dial candidate, and trust is still decided by `ca.VerifyPeer`. The leader, and only the leader, runs `AnnounceClusterName`; it stops within one heartbeat interval of ceasing to lead.

- [ ] **tests:** `TestMDNSAnnounceBrowseRoundTrip` (real multicast on loopback or the default interface; skipped with `t.Skip` and a stated reason only when the interface has no multicast flag); `TestOtherClusterIgnored` (fake discoverer announces another fingerprint → no dial attempted); `TestOnlyLeaderAnnouncesClusterName` and `TestBothLeadersAnnounceDuringSplit` (fake discoverer records calls; with the real library one of the two is renamed by mDNS, which spec §10 accepts); `TestClusterNameReRegistersOnAddressChange`; `TestNodeJoinedByAddressLearnsPeersWithoutDiscovery` — a node whose fake discoverer delivers nothing still connects to every member through heartbeat peer lists.
- [ ] **fail → implement → pass** — `go test ./internal/discovery/ ./internal/clustertest/`
- [ ] **commit** — `feat: add LAN discovery and the homestead.local name`

---

### Task 19: Daemon, local socket, and service install

**Files:**
- Create: `proto/homestead/v1/local.proto`, `gen/…`
- Create: `internal/daemon/daemon.go`, `local.go`, `daemon_test.go`
- Create: `internal/service/service.go`, `service_linux.go`, `service_darwin.go`, `service_test.go`
- Create: `web/embed.go`, `web/dist/.gitkeep`
- Modify: `cmd/homestead/main.go` (`daemon`, `install`, `uninstall`)

**Interfaces:**
- Produces:
  ```go
  // LocalService on a Unix socket at nodefiles.SocketPath(dir), mode 0600, plain HTTP:
  //   Init{name} → {setup_code}                                 // Core.Bootstrap, then auth.Service.IssueSetupCode
  //   Join{address} → stream {clusters_found | code | state}     // more than one cluster and no address → the list, then end
  //   Leave{force, destroy_cluster} → {}
  //   Status{} → {state, node_id, name, role, leader, ca_fingerprint, peers[{id, name, connected, skewed, reported_time}], cert_error}
  //   ResetPassword{} → {setup_code}                             // FailedPrecondition on a worker
  type State int // Uninitialized, Joining, Member
  type Daemon struct{ /* ... */ }
  func New(cfg Config) (*Daemon, error)
  func (d *Daemon) Run(ctx context.Context) error
  func (d *Daemon) State() State

  // internal/service
  func Install(binaryPath, dataDir string) error    // writes and starts the unit; creates dataDir 0700
  func Uninstall() error                            // stops and removes the unit; leaves dataDir
  func unitFile(binaryPath, dataDir string) string  // systemd unit text (linux) or launchd plist (darwin)
  ```
  Unit: `Restart=always`, runs `homestead daemon --data-dir <dir>` as root, after `network-online.target`. Plist: `RunAtLoad` and `KeepAlive` true, label `org.homestead.daemon`. The public mux serves `web.FS` at `/` and the Connect handlers under their procedure paths.

- [ ] **tests:**
  - `TestStartsUninitialized` — only the socket is served; nothing listens on the TCP port.
  - `TestInitMakesMemberAndReturnsCode`.
  - `TestInitWhenMemberRefused` and `TestJoinWhenMemberRefused` and `TestJoinWhenJoiningRefused` (Review Focus 4) — error text contains the current state; files unchanged (compare directory hashes).
  - `TestCorruptStoreRefusesToStart` (Review Focus 2) — `Run` returns an error containing `store.db`; no panic.
  - `TestPortInUseRefusesToStart` (Review Focus 3) — error contains the port number.
  - `TestInsecureKeyFileRefusesToStart` — error contains `node.key`.
  - `TestSocketMode0600`.
  - `TestStatusReportsCertificateTimeError` — clock set before the certificate's start: `cert_error` is non-empty and the daemon keeps running.
  - `TestJoinWithTwoClustersListsThem`.
  - `TestUnitFileContents` (per OS, golden text).
- [ ] **fail → implement → pass** — `make gen && go test ./internal/daemon/ ./internal/service/`
- [ ] **commit** — `feat: add daemon states, local socket, and service install`

---

### Task 20: Command-line tool

**Files:**
- Create: `internal/cli/cli.go`, `local.go`, `remote.go`, `config.go`, `cli_test.go`
- Modify: `cmd/homestead/main.go`

**Interfaces:**
- Consumes: `LocalService`, public services, `transport.PublicClient`, `ca.Fingerprint`.
- Produces:
  ```go
  func Run(args []string, stdin io.Reader, stdout, stderr io.Writer, env Env) int // exit code
  type Env struct { DataDir string; ConfigDir string; Dialer transport.Dialer; IsTerminal bool }
  type ClientConfig struct { URL string; Token string; CACertPEM string }         // <ConfigDir>/homestead/client.json, 0600
  ```
  Commands and flags exactly as spec §5. `login <url>`: fetch `ClusterService.Info` without verification, print the CA fingerprint, require the user to type `yes` (or match `--ca-fingerprint`); only then prompt for the password, log in, create a write token named after the hostname, log out the session, and save the config. Every later remote command uses `transport.PublicClient` with the saved CA.

- [ ] **tests** (against an in-process cluster): `TestLoginRequiresFingerprintConfirmation` (answering `no` → exit 1; the server saw no login attempt); `TestLoginWithMatchingFingerprintFlag`; `TestLoginWithWrongFingerprintFlag` (exit 1, no password prompt written to stdout); `TestRemoteCommandRejectsDifferentCA` (server restarted with another CA → TLS error, token not sent); `TestConfigFileMode0600`; `TestNodesListsUsage`; `TestSecretSetReadsStdin` (the value does not appear in stdout or stderr); `TestLeaveFlagsReachDaemon`; `TestJoinPrintsCodeAndWaits`; `TestUnknownCommandExits2`.
- [ ] **fail → implement → pass** — `go test ./internal/cli/`
- [ ] **commit** — `feat: add command-line tool with CA pinning`

---

### Task 21: Web page

**Files:**
- Create: `web/package.json`, `vite.config.ts`, `tsconfig.json`, `index.html`
- Create: `web/src/main.ts`, `App.svelte`, `lib/api.ts`, `lib/state.svelte.ts`, `lib/format.ts`, `lib/format.test.ts`
- Create: `web/src/routes/Setup.svelte`, `Login.svelte`, `Overview.svelte`, `NodeDetail.svelte`, `Settings.svelte`
- Create: `web/src/components/Frame.svelte`, `NodeRow.svelte`, `Sparkline.svelte`, `PendingBanner.svelte`, `ApproveDialog.svelte`, `RemoveDialog.svelte`
- Create: `web/e2e/core.spec.ts`, `web/playwright.config.ts`

**Interfaces:**
- Consumes: generated TypeScript in `web/src/gen`, the public API.
- Produces: `web/dist/` at build time, embedded by `web/embed.go`.
  - `lib/api.ts`: one Connect transport with `credentials: "same-origin"`; exports a client per service.
  - `lib/state.svelte.ts`: one store fed by `NodesService.Watch`; reconnects with a 2s delay when the stream ends.
  - `lib/format.ts`: `bytes(n: bigint): string`, `percent(n: number): string`, `gpu(u: GpuUsage): string` (returns `"—"` when unavailable).
  - Routing: `SetupService.Status` says setup is needed → Setup; an Unauthenticated error from any call → Login; otherwise the Frame.
  - Frame: header with one cluster status (`all healthy` unless: no leader, a skewed pair, a missing data key, or a node offline), sidebar with Overview, Nodes, Settings only.
  - ApproveDialog: shows the six-digit code, a priority selector defaulting to the server-supplied default, Approve and Reject.
  - RemoveDialog: when the node is ranked, shows the two warnings from spec §12 ("What removal does and does not do").

- [ ] **tests:**
  - unit (Vitest): `format.test.ts` — `bytes(6_100_000_000n) === "6.1G"`, `percent(34.4) === "34%"`, `gpu` of unavailable `=== "—"`.
  - end to end (Playwright, against `bin/homestead daemon` started on a temp data dir by the config's `webServer`): `setup → login → overview` shows this node as leader with CPU, memory, and disk values; a second daemon run with `homestead join` appears as a pending banner whose code equals the CLI's printed code, and Approve turns it into a node row; Settings creates a token and shows it once; Settings shows the CA fingerprint equal to `homestead status`.
- [ ] **fail → implement → pass** — `cd web && npm run test && npm run build && cd .. && make build && cd web && npx playwright test`
- [ ] **commit** — `feat: add embedded web page for setup, nodes, and settings`

---

### Task 22: Cross-build and real-machine checklist

**Files:**
- Create: `docs/real-machine-checklist.md`
- Modify: `Makefile` (if `cross` needs fixing)

- [ ] **Step 1:** Run `make cross`. Expected: three binaries in `bin/` for `linux/arm64`, `linux/amd64`, `darwin/arm64`, built with `CGO_ENABLED=0`.
- [ ] **Step 2:** Run `go vet ./... && go test ./... -count=1`. Expected: PASS.
- [ ] **Step 3:** Write `docs/real-machine-checklist.md`: numbered steps, each with the command and the expected observation, covering spec §17 "On real machines" — install on three machines (at least one Linux, one Mac); `init`; setup in the browser at `https://homestead.local:7443`; join one node by discovery and one by address; compare codes and approve; usage visible for all three including GPU or "—"; unplug the leader and confirm another leads within about 70 seconds with the same nodes listed; plug it back in and confirm it rejoins; remove a node and confirm `homestead status` on it reports uninitialized. Include the Linux half of Task 0 steps 3 and 7.
- [ ] **Step 4:** Commit — `docs: add real-machine checklist for the cluster core`
- [ ] **Step 5:** Hand the checklist to the owner. The project's "done when" (spec §1) is met only when the owner has run it.

---

## Spec coverage

| Spec section | Tasks |
|---|---|
| §5 binary and commands | 19, 20 |
| §6 files on disk | 3, 19 |
| §7 store, stamps, merge | 1, 2 |
| §8 secrets, wrapping, housekeeping (no rotation) | 4, 13, 15 |
| §9 identity, certificates, peer checks | 3, 5, 14 |
| §10 one port, TLS split, discovery, cluster name | 9, 18 |
| §11 joining, short code, default priority | 6, 7, 14 |
| §12 heartbeats, rank, eligibility, leader, skew, roles, leaving | 7, 10, 12, 15 (`internal/daemon/lifecycle.go`) |
| §13 replication | 11, 12 |
| §14 node information | 8, 10 (usage in heartbeats), 17 (history) |
| §15 API, forwarding, setup and login | 16, 17 |
| §16 web page | 21 |
| §17 tests: scenarios 1–19 | 12 (1–4, 8, 12), 13 (18), 14 (6, 7, 10, 19), 15 (5, 9, 13–17), 17 (11) |
| §17 real machines | 22 |
| §18 risks | 0 |
