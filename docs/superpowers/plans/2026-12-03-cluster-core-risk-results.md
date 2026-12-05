# Cluster core risk checks: results

Task 0 of `2026-12-03-cluster-core.md`; the risks are spec §18. Run on
2026-12-03.

Machine: MacBook Air, Apple M4, macOS 27.2.1 (build 26B131), darwin/arm64, on
Wi-Fi (`en0`, 192.0.2.71/24). The system mDNS responder was running
(`pgrep -lf mDNSResponder` → `489 /usr/sbin/mDNSResponder`). The application
firewall is off (`socketfilterfw --getglobalstate` → `Firewall is disabled`).

The Mac's addresses and host name in this record are documentation stand-ins:
`192.0.2.71` for its LAN address, `2001:db8::` addresses for its IPv6
addresses, and `mac.local` for its host name.

## Summary

| Check | Result |
|---|---|
| Step 1, toolchain | go 1.27.3, node v26.13.0. `crypto/hpke` is in the standard library, so Task 4 uses it. `buf` is not installed. `go run github.com/bufbuild/buf/cmd/buf@v1.75.0` works. |
| Risk 1, mDNS | **FAIL, open for the owner.** Both libraries announce and browse `_homestead._tcp`. With `brutella/dnssd`, `homestead.local` resolves. With `libp2p/zeroconf`, it does not. **Neither library can publish `homestead.local` as a shared record.** Both always mark it unique (cache-flush bit set). Other devices: not run yet. Linux runs on the Pi boards at Task 18's checkpoint. A phone is not available to run it. |
| Risk 2, TLS split | **PASS** on every machine check. Browsers: Chromium (Chrome 158, and Chromium 150 in VS Code) and WebKit (Safari 26) loaded the public page from the production `ServerTLS` with no client-certificate request (see Risk check 5). |
| Risk 3, Apple GPU | **PASS.** |
| Risk 4, battery and wired | **PASS** on this Mac. Linux is unverified until Task 22. |
| Risk check 5, post-quantum TLS (Task PQ2) | **PASS** on every machine check. The certificate is chosen by server name. Homestead's own client (`tool.homestead.internal`) is shown the ML-DSA-65 certificate. Every other name gets the ECDSA web certificate, even from clients that offer ML-DSA (Go, OpenSSL 4.1, curl). A client limited to classical groups, or to TLS 1.2, is refused. Browsers: **PASS** for Chromium (Chrome 158 headless, Chromium 150) and WebKit (Safari 26 engine): `X25519MLKEM768` and the web certificate. Firefox: **NOT RUN**. Playwright's Firefox exits as it starts, before it connects, in the environment that runs the agents, also with a fresh `HOME`. See Risk check 5, "Firefox". |

**Step 8 decision:** a pass condition failed: spec §10 requires a shared
`homestead.local` record. The checks stopped at that point. `spikes/` is kept
as evidence and nothing is committed. Because the spikes are still there,
`go.mod` still lists their dependencies (connect, protobuf, both mDNS
libraries, miekg/dns, x/net).

The brief's literal pass sentence is met by `brutella/dnssd`: a second
process sees the service, and `dscacheutil` returns the address. The failure
is the "shared (non-unique) record" requirement. Spec §10 and §18 rely on it,
and step 2 asks for it.

The owner has to choose a direction (options under Risk 1). After that:
`rm -r spikes` (it was never committed, so `git rm` would not match it),
`go mod tidy`, then commit with `chore: record cluster core risk checks`.

## Step 1: Toolchain

```
$ go version
go version go1.27.3 darwin/arm64
$ node --version
v26.13.0
$ buf --version
/bin/bash: buf: command not found
$ go doc crypto/hpke
package hpke // import "crypto/hpke"
Package hpke implements Hybrid Public Key Encryption (HPKE) as defined in RFC 9180.
func Open(k PrivateKey, kdf KDF, aead AEAD, info, ciphertext []byte) ([]byte, error)
func Seal(pk PublicKey, kdf KDF, aead AEAD, info, plaintext []byte) ([]byte, error)
...
$ go run github.com/bufbuild/buf/cmd/buf@v1.75.0 --version
1.75.0
```

- `crypto/hpke` exists, so Task 4 uses `crypto/hpke`, not
  `github.com/cloudflare/circl/hpke`.
- Ruling: buf is invoked as
  `go run github.com/bufbuild/buf/cmd/buf@v1.75.0`. That version builds and
  runs with go 1.27.3. The first run downloads and compiles about 80 modules.
- The standard library also has a `uuid` package in go 1.27, with `uuid.New`,
  `NewV4` and `NewV7`. The spikes use it. Later tasks need no third-party UUID
  module.
- `go.mod` declares `module github.com/szatmary/homestead` and `go 1.27`.

## Risk 1: mDNS (steps 2 and 3)

### What ran

`spikes/mdns/main.go` has these subcommands:

- `zeroconf-announce` and `dnssd-announce` announce two things on the LAN
  interface (`en0`):
  - The node service `node-<uuid8>._homestead._tcp.local.`, port 7443, TXT
    `cluster=abc` and `node=<uuid>`, host `hs-<uuid8>.local`.
  - `homestead.local` → the LAN address.
- `zeroconf-browse` and `dnssd-browse` browse `_homestead._tcp` from a second
  process.
- `query NAME` is independent of both libraries. It uses `miekg/dns` on a
  socket bound to 5353. It sends one multicast A query and prints every mDNS
  response that mentions the name, with the sender and the cache-flush bit.
  This shows what each library actually puts on the wire.

**Neither library can publish an arbitrary host A record.** Both publish A
records only for the host that a service's SRV record points at. So
`homestead.local` has to ride on a carrier service,
`homestead._homestead-name._tcp.local.`, whose host is `homestead`. To publish
a chosen address:

- `zeroconf` uses `RegisterProxy(..., host, ips, ...)`.
- `dnssd` uses `Config.IPs`, a field the library documents as deprecated.

`spikes/mdns/run-library.sh <lib>` runs the sequence for one library:

1. Check the baseline with `dscacheutil`.
2. Start the announcer.
3. Browse with both libraries.
4. Run `dscacheutil` and a direct query.
5. Wait 135 s, longer than the 120 s A-record TTL, with no browsing.
6. Run `dscacheutil` and a direct query again.

The wait matters. A name cached from the start-up announcements must not pass
for a live answer.

`spikes/mdns/run-shared.sh <lib>` starts two announcers that both claim
`homestead.local`, with different addresses: the LAN address, and 192.0.2.10,
an RFC 5737 test address. A shared record would leave both answering and
caches holding both addresses.

Versions: `github.com/libp2p/zeroconf/v2` v2.2.0,
`github.com/brutella/dnssd` v1.2.14, `github.com/miekg/dns` v1.1.61. Both
libraries build with `CGO_ENABLED=0` for darwin/arm64 and linux/amd64.

Raw logs are in `spikes/mdns/evidence/`.

The first two logs come from an earlier copy of `run-library.sh`. It also ran
`dns-sd -G v4 homestead.local` with buffered output, and that captured
nothing, so the step was dropped.

Port sharing worked: both libraries bound 5353 next to `mDNSResponder` with
no error and no root. I could not see the screen. If macOS showed a Local
Network prompt, it did not block anything: multicast went out and came back,
the other process saw the service, and `mDNSResponder` resolved names that
the spikes published.

### Service announce and browse: PASS with both libraries

A second process found the service each time, and the libraries saw each
other's announcements too.

zeroconf announcing (evidence/1):

```
zeroconf-browse: found instance="node-57e53c2e" host=hs-57e53c2e.local. port=7443 ipv4=[192.0.2.71] txt=[cluster=abc node=57e53c2e-e064-4ab7-9c20-5d2425e0e76f]
dnssd-browse: found instance="node-57e53c2e" host=hs-57e53c2e port=7443 ips=[192.0.2.71] iface=en0 txt=map[cluster:abc node:57e53c2e-e064-4ab7-9c20-5d2425e0e76f]
```

dnssd announcing (evidence/2):

```
zeroconf-browse: found instance="node-aed0926f" host=hs-aed0926f.local. port=7443 ipv4=[192.0.2.71] txt=[cluster=abc node=aed0926f-b852-4711-a0e8-ccdfbdaef3b3]
dnssd-browse: found instance="node-aed0926f" host=hs-aed0926f port=7443 ips=[192.0.2.71 2001:db8::18e3 2001:db8:1::c423] iface=en0 txt=map[cluster:abc node:aed0926f-b852-4711-a0e8-ccdfbdaef3b3]
```

dnssd reported every address on `en0`: the LAN address, then the Mac's IPv6
link-local address (`2001:db8::18e3` here), then its IPv6 unique local
address (`2001:db8:1::c423` here).

### `homestead.local` through the system resolver: zeroconf FAIL, dnssd PASS

Baseline, before either spike ran: `dscacheutil -q host -a name homestead.local`
printed nothing.

**zeroconf** (evidence/1). The name resolves only from the two start-up
announcements, and only until they expire from the cache. zeroconf never
answers a query for the name. Its `handleQuestion` (server.go) answers only
service-type, service, instance and subtype names.

```
[08:34:57] dscacheutil right after start:
name: homestead.local
ip_address: 192.0.2.71                         <- cached from the start-up announcement
[08:35:02] direct query right after start:
query: 0 response(s) mentioning homestead.local. in 3s
announcement capture:
  answer: homestead.local. 120 CLASS32769 A 192.0.2.71 cache-flush=true   (08:34:44)
  answer: homestead.local. 120 CLASS32769 A 192.0.2.71 cache-flush=true   (08:34:45)
[08:37:20] dscacheutil after TTL:
                                               <- nothing
[08:37:31] direct query after TTL:
query: 0 response(s) mentioning homestead.local. in 3s
```

**dnssd** (evidence/2). The name resolves before and after the TTL, because
dnssd answers queries for the host name.

```
[08:38:29] dscacheutil right after start:
name: homestead.local
ip_address: 192.0.2.71
[08:40:49] dscacheutil after TTL:
name: homestead.local
ip_address: 192.0.2.71
[08:40:50] direct query after TTL:
query: response from 192.0.2.71:5353:
  additional: homestead.local. 450 IN NSEC homestead.local. A cache-flush=false
  answer: homestead.local. 120 CLASS32769 A 192.0.2.71 cache-flush=true
```

`ping` and `curl` on this Mac also reached the name, using a version of the
step 3 recipe below:

```
$ ping -c 2 homestead.local
PING homestead.local (192.0.2.71): 56 data bytes
64 bytes from 192.0.2.71: icmp_seq=0 ttl=64 time=0.106 ms
$ curl -sS http://homestead.local:7443/
homestead spike: you reached mac.local (192.0.2.71) as "homestead.local:7443"
```

### Shared (non-unique) record: FAIL with both libraries

Spec §10 says the leader announces `homestead.local` as a shared record, so
that two leaders during a split can both answer. Neither library can do this.

**zeroconf**
- No API for it.
- The A record goes out only in the two start-up announcements, with the
  cache-flush bit set, and as extra data in answers about the carrier
  service. Queries for the name are never answered (shown above).
- No conflict handling at all (`probe()` is marked
  `TODO: implement a proper probing & conflict resolution`).

**dnssd**
- No API for it. `responder.go` sets the cache-flush bit on every
  announcement and on every answer for the host name, with the comment
  "Set cache flush bit for non-shared records". No option turns it off.
- `Query` and `Response` have unexported fields, so callers cannot send
  their own records over its connection.
- Host names are treated as unique:
  - `probe.go` renames the host on a conflicting A record
    (`incrementHostname` → `homestead-2`).
  - The responder reprobes when it hears a conflicting answer at run time.

The two-announcer test with dnssd showed unique-record behaviour, not shared:

```
# run 1 (evidence/3)
query homestead.local:
  answer: homestead.local. 120 CLASS32769 A 192.0.2.10 cache-flush=true
  answer: homestead.local. 120 CLASS32769 A 192.0.2.71 cache-flush=true
  answer: homestead.local. 120 CLASS32769 A 192.0.2.10 cache-flush=true   <- B re-announces after reprobe
  answer: homestead.local. 120 CLASS32769 A 192.0.2.10 cache-flush=true
dscacheutil -q host -a name homestead.local:
name: homestead.local
ip_address: 192.0.2.10                       <- only the last announcer survives in the cache

# run 2 with announcer B in debug mode (evidence/4)
B: probe.go:244: Lexicographical later
B: responder.go:482: Received conflicting record ...
B: responder.go:260: Reprobe for &{homestead _homestead-name._tcp local homestead ... [192.0.2.10] ...}
B: responder.go:380: Reannouncing services ...
dscacheutil -q host -a name homestead.local:
name: homestead.local
ip_address: 192.0.2.71
ip_address: 192.0.2.10                       <- both, this time: the outcome depends on timing
```

What this shows:
- Every answer carries the cache-flush bit, so each answer tells caches to
  drop the other address. What a client ends up with depends on timing:
  - run 1: only the last address;
  - run 2: both addresses.
- B detected the conflict and reprobed. Its reprobe found no conflict and it
  kept the name.
- Probes ask for unicast replies to port 5353: the question class is
  `CLASS32769`, the unicast-response bit. On one host, several sockets share
  that port (`mDNSResponder`, both announcers and B's probe connection, the
  listener, the query tool), so A's unicast reply does not reliably reach B's
  probe socket.

Unverified: on two separate machines, the code path above should rename the
second leader to `homestead-2`. Checking that needs a second machine on the
LAN.

### Which library

If either library is used, use **`github.com/brutella/dnssd`**:
- It is the only candidate that answers queries for a published host name, so
  `homestead.local` keeps resolving after the start-up announcements expire.
- It browses correctly.
- It handles legacy unicast queries.
- It probes for name conflicts.

zeroconf cannot keep a host name resolvable at all.

Still, **neither library meets the spec**: `homestead.local` cannot be a
shared record. Other things the owner and Task 18 should know about dnssd:

- On macOS it logs `dnssd: unable to wait for link updates`
  (`netlink_others.go`): it does not notice address changes off Linux.
  Task 18 would have to re-register when the LAN address changes.
- Choosing the published address needs the deprecated `Config.IPs` field.
  Without it, dnssd publishes every address on the interface, including IPv6.
- Each published host name needs a carrier service.
- A node service's host should not be the machine's own `.local` name.
  `mDNSResponder` owns that name, and both libraries publish A records for the
  SRV target. The spike used `hs-<uuid8>.local` for this reason.

### Options for the owner (not tried; deciding is the owner's call)

1. **Accept a unique `homestead.local`.** Use dnssd as it is and drop "shared"
   from spec §10.
   - During a split, the leaders cannot hear each other, so each announces on
     its own side and the name works on both sides.
   - When the split heals, dnssd treats the second claim as a conflict. Across
     machines it should rename one to `homestead-2` (unverified). The leader
     that steps down must also withdraw the name.
2. **Publish the one shared record ourselves.** Use dnssd for services, plus
   a small responder on `miekg/dns` that:
   - answers A queries for `homestead.local` without the cache-flush bit;
   - announces at start;
   - sends goodbye packets on step-down.

   Not tried here. It is a deliberate departure from the brief's "pick a
   library".
3. **Fork or patch dnssd** to add a shared-host option (no cache-flush bit, no
   rename on conflict).

## Risk 2: Two TLS behaviours on one port (steps 4 and 5)

### What ran

`spikes/tls/main.go serve` starts an `http.Server` on `localhost:7443`. Its
`tls.Config.GetConfigForClient` returns:

- for `ServerName == "node.homestead.internal"`: a config with
  `ClientAuth: tls.RequireAndVerifyClientCert` and `ClientCAs` set to the
  spike CA;
- for any other name, including none: a config with
  `ClientAuth: tls.NoClientCert`.

The server mounts:

- a unary handler, `/homestead.spike.v1.SpikeService/Echo`, built with
  `connect.NewUnaryHandler` (`wrapperspb.StringValue`);
- a server-streaming handler, `/homestead.spike.v1.SpikeService/Count`, built
  with `connect.NewServerStreamHandler`;
- `/`.

Every handler reports what the server saw: protocol, SNI, ALPN, TLS version
and client certificate. Versions: `connectrpc.com/connect` v1.21.1,
`google.golang.org/protobuf` v1.36.12. No buf or codegen was needed.

`spikes/tls/main.go check` runs the node-client checks against it.

Gotcha for Task 9: the `*tls.Config` returned from `GetConfigForClient`
replaces the base config entirely. It must carry its own `Certificates` and
`NextProtos: []string{"h2", "http/1.1"}`. Without `NextProtos`, ALPN does not
offer h2, and node calls fall back to HTTP/1.1. A separate `httptest` check
confirmed this:

```
returned config NextProtos set=false -> response proto HTTP/1.1
returned config NextProtos set=true -> response proto HTTP/2.0
```

### Machine checks: PASS

```
node-with-cert: unary ok: echo "hello" via connect [proto=HTTP/2.0 sni="node.homestead.internal" alpn="h2" tls=TLS 1.3 client-cert=verified CN=spike node client]
node-with-cert: stream msg: 1/3 via connect [proto=HTTP/2.0 sni="node.homestead.internal" alpn="h2" tls=TLS 1.3 client-cert=verified CN=spike node client]
node-with-cert: stream msg: 2/3 via connect [proto=HTTP/2.0 ...]
node-with-cert: stream msg: 3/3 via connect [proto=HTTP/2.0 ...]
node-with-cert: stream ok: 3 messages
CHECK PASS: node client with cert completes unary + server-stream (<nil>)
CHECK PASS: node server name without cert is rejected in handshake (read: remote error: tls: certificate required)
CHECK PASS: node server name without cert: RPC fails (unary: unavailable: http2: client conn could not be established)
CHECK PASS: node server name with foreign-CA cert is rejected in handshake (read: remote error: tls: unknown certificate authority)
CHECK PASS: CertificateRequest for sni="localhost" (requested=false want=false)
CHECK PASS: CertificateRequest for sni="homestead.local" (requested=false want=false)
CHECK PASS: CertificateRequest for sni="node.homestead.internal" (requested=true want=true)
RESULT: all checks passed
```

Server error log for the rejected handshakes:

```
http: TLS handshake error from 127.0.0.1:PORT: tls: client didn't provide a certificate
http: TLS handshake error from 127.0.0.1:PORT: tls: failed to verify certificate: x509: certificate signed by unknown authority
```

Notes for Task 9:

- **Where a TLS 1.3 rejection shows up.** Under TLS 1.3 the server rejects a
  missing client certificate after the client's side of the handshake has
  finished. The client's `Handshake()` returns nil, and the rejection arrives
  as an alert on the first read. Tests should assert on the read, or on the
  RPC error, not on `Dial`.
- **Connect error text varies.** Across runs, the error for a node without a
  certificate was either `remote error: tls: certificate required` or
  `http2: client conn could not be established`.
- **Testing a foreign certificate needs `GetClientCertificate`.** A Go client
  sends a certificate from `Certificates` only if the server's acceptable-CA
  list covers its issuer. A test of a certificate from a foreign CA must
  force it out with `GetClientCertificate`, or the test only proves "no
  certificate sent".

`curl -k https://localhost:7443/` gets a response, over HTTP/2 and over
HTTP/1.1:

```
$ curl -k -sS -i https://localhost:7443/
HTTP/2 200
content-type: text/plain; charset=utf-8
homestead TLS spike: proto=HTTP/2.0 sni="localhost" alpn="h2" tls=TLS 1.3 client-cert=none
$ curl -k -sS --http1.1 https://localhost:7443/
homestead TLS spike: proto=HTTP/1.1 sni="localhost" alpn="http/1.1" tls=TLS 1.3 client-cert=none
```

Machine stand-in for the browser check: the server sends **no**
CertificateRequest for a non-node server name, and **does** send one for
`node.homestead.internal`. Run with OpenSSL 4.1.0 (`/opt/homebrew/bin/openssl`).
`-msg` prints the decrypted TLS 1.3 handshake messages:

```
$ openssl s_client -connect localhost:7443 -servername localhost -msg </dev/null
>>> TLS 1.3, Handshake [length 061f], ClientHello
<<< TLS 1.3, Handshake [length 04ba], ServerHello
<<< TLS 1.3, Handshake [length 000a], EncryptedExtensions
<<< TLS 1.3, Handshake [length 01e3], Certificate
<<< TLS 1.3, Handshake [length 004f], CertificateVerify
<<< TLS 1.3, Handshake [length 0024], Finished
>>> TLS 1.3, Handshake [length 0024], Finished

$ openssl s_client -connect localhost:7443 -servername node.homestead.internal -msg </dev/null
>>> TLS 1.3, Handshake [length 062d], ClientHello
<<< TLS 1.3, Handshake [length 04ba], ServerHello
<<< TLS 1.3, Handshake [length 000a], EncryptedExtensions
<<< TLS 1.3, Handshake [length 0072], CertificateRequest
<<< TLS 1.3, Handshake [length 01e3], Certificate
<<< TLS 1.3, Handshake [length 004f], CertificateVerify
<<< TLS 1.3, Handshake [length 0024], Finished
>>> TLS 1.3, Handshake [length 0008], Certificate
>>> TLS 1.3, Handshake [length 0024], Finished
```

The same results hold:

- under `-tls1_2`: CertificateRequest for `node.homestead.internal` only;
- with no SNI (`-noservername`, as when a browser uses an IP address): no
  CertificateRequest.

The step 5 recipe below behaves the same, checked with `curl` and with
`openssl` for both server names.

Conclusion: the server tells the two kinds of client apart, and Connect unary
and server-streaming calls between nodes run over HTTP/2. Browsers can be
prompted for a certificate only if the server asks for one. The server asks
only when the server name is `node.homestead.internal`, which a browser never
sends. Real browsers were run under Risk check 5, against the production
`ServerTLS`.

## Risk 3: Apple GPU usage through ioreg (step 6): PASS

```
$ id -u
501
$ ioreg -r -d 1 -w 0 -c IOAccelerator > internal/nodeinfo/testdata/ioreg_apple.txt   # exit 0, no sudo
$ grep -o '"Device Utilization %"=[0-9]*' internal/nodeinfo/testdata/ioreg_apple.txt
"Device Utilization %"=16
$ CGO_ENABLED=0 go run ./spikes/gpu      # same command through exec.Command, as the daemon would run it
uid=501 ioreg-bytes=47537 device-utilization=46%
```

The raw output is saved as `internal/nodeinfo/testdata/ioreg_apple.txt`
(42 lines, 47,537 bytes) for Task 8. It describes class `AGXAcceleratorG16G`,
`"model" = "Apple M4"`. It holds no serial numbers or user data.

For Task 8's parser: `"Device Utilization %"` is not a top-level property. It
sits inside the one-line dictionary
`"PerformanceStatistics" = {..., "Device Utilization %"=16, ...}`, next to
`"Renderer Utilization %"` and `"Tiler Utilization %"`. The same file holds
`"gpu-core-count" = 10`.

## Risk 4: Battery and wired detection (step 7)

`spikes/hostfacts/main.go` follows the brief:

- **Linux:**
  - battery: any `/sys/class/power_supply/*/type` equal to `Battery`;
  - default route from `/proc/net/route` (Destination and Mask `00000000`);
  - wireless if `/sys/class/net/<if>/wireless` exists.
- **macOS:**
  - battery: `pmset -g batt` contains `InternalBattery`;
  - interface from `route -n get default`;
  - type from `networksetup -listallhardwareports`. Port `Wi-Fi` is wireless,
    anything else is wired.

### macOS: PASS

```
$ CGO_ENABLED=0 go run ./spikes/hostfacts
hardware-port(en0)="Wi-Fi"
goos=darwin battery=true default-iface=en0 wired=false
```

Both answers match the machine:

```
$ pmset -g batt
Now drawing from 'Battery Power'
 -InternalBattery-0 (id=23134307)	65%; discharging; 9:29 remaining present: true
$ route -n get default
  interface: en0
$ networksetup -listallhardwareports
Hardware Port: Wi-Fi
Device: en0
```

The built binary reports `build CGO_ENABLED=0`. The `wired=true` branch was
not exercised live, because the Mac has no Ethernet link. `networksetup` names
the idle adapters `Ethernet Adapter (en3)`, `Ethernet Adapter (en4)`,
`Thunderbolt Bridge` and `Thunderbolt 1/2`, all wired by the rule above.

### Linux: unverified until Task 22

No Linux machine was available. The spike cross-compiles statically with
`CGO_ENABLED=0` for linux/amd64 and linux/arm64
(`ELF 64-bit LSB executable, ... statically linked`), but it was not run.

## Checks that need other devices

These checks need other devices. They do not count as failures. The owner
asked (2026-12-03) not to be handed manual checks, so the controller runs
them itself:
- Linux runs on the Pi Zero 2 W boards over SSH, at Task 18's checkpoint.
- A phone is not available, so the phone check is not run.
Each recipe is self-contained, so it survives the removal of `spikes/`. Both
recipes were run on this Mac before being written down.

### Step 3: `homestead.local` from other devices (risk 1)

This uses `brutella/dnssd` as it is. Its record is unique, not shared, so this
check shows whether other devices resolve a name published by a pure-Go
responder. It does not settle the shared-record question. If the owner
chooses option 2 or 3 above, repeat this check with that responder.

On the Mac, on the same LAN as the other devices:

```sh
mkdir -p /tmp/homestead-mdns && cd /tmp/homestead-mdns
go mod init homestead-spike-mdns
cat > main.go <<'EOF'
// Homestead risk 1 other-devices check: announce homestead.local -> this
// machine's LAN address with github.com/brutella/dnssd, and serve a plain
// HTTP page on :7443 so a phone can open http://homestead.local:7443.
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/brutella/dnssd"
)

func main() {
	// The interface and address the default route uses (no packet is sent).
	c, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		log.Fatal(err)
	}
	ip := c.LocalAddr().(*net.UDPAddr).IP
	c.Close()
	ifaceName := ""
	ifaces, err := net.Interfaces()
	if err != nil {
		log.Fatal(err)
	}
	for _, ifc := range ifaces {
		addrs, err := ifc.Addrs()
		if err != nil {
			log.Fatal(err)
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				ifaceName = ifc.Name
			}
		}
	}
	if ifaceName == "" {
		log.Fatalf("no interface carries %s", ip)
	}

	// dnssd publishes A records only for a service's host, so homestead.local
	// rides on a carrier service.
	svc, err := dnssd.NewService(dnssd.Config{
		Name: "homestead", Type: "_homestead-name._tcp", Domain: "local", Host: "homestead",
		Port: 7443, Ifaces: []string{ifaceName}, IPs: []net.IP{ip},
	})
	if err != nil {
		log.Fatal(err)
	}
	rp, err := dnssd.NewResponder()
	if err != nil {
		log.Fatal(err)
	}
	h, err := rp.Add(svc)
	if err != nil {
		log.Fatal(err)
	}

	host, _ := os.Hostname()
	go func() {
		log.Fatal(http.ListenAndServe(":7443", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.Printf("http: %s %s from %s (Host: %s)", r.Method, r.URL.Path, r.RemoteAddr, r.Host)
			fmt.Fprintf(w, "homestead spike: you reached %s (%s) as %q\n", host, ip, r.Host)
		})))
	}()
	log.Printf("announcing homestead.local -> %s on %s; serving http://homestead.local:7443 ; Ctrl-C to stop", ip, ifaceName)
	// Probing renames the host on a conflict (homestead-2); show what is held.
	time.AfterFunc(5*time.Second, func() { log.Printf("holding host name %s", h.Service().Hostname()) })
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := rp.Respond(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
EOF
go get github.com/brutella/dnssd@v1.2.14
go run .
```

Leave it running. It should print `holding host name homestead.local.`. Then:

1. **Linux machine on the same LAN.** It needs `avahi-daemon` and
   `libnss-mdns`, the defaults on Ubuntu and Fedora desktops. Run:
   - `ping -c 3 homestead.local`
   - `getent hosts homestead.local`
   - if `avahi-utils` is installed: `avahi-resolve -n homestead.local`

   Pass: each prints the Mac's LAN address, which the recipe logs at start.
2. **Phone on the same Wi-Fi** (iPhone, and Android if available). Open
   `http://homestead.local:7443` in its default browser.

   Pass: the page says
   `homestead spike: you reached <mac> (<address>) as "homestead.local:7443"`,
   and the Mac logs an `http: GET / from <phone address>` line.
3. Record, for each device: OS and version, browser, and the result. On
   failure, also record whether `http://<mac LAN address>:7443` works from
   that device. That separates a name problem from a network problem.

Ctrl-C stops it.

Results: _pending_.

### Step 5: no client-certificate prompt in browsers (risk 2)

The machine stand-in passed: no CertificateRequest for any name except
`node.homestead.internal`. This step confirms it in real browsers. On the Mac:

```sh
mkdir -p /tmp/homestead-tls && cd /tmp/homestead-tls
go mod init homestead-spike-tls
cat > main.go <<'EOF'
// Homestead risk 2 browser check: one port, client certificate demanded only
// for the server name node.homestead.internal. Standard library only.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"time"
)

func main() {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "homestead spike"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		DNSNames:     []string{"localhost", "homestead.local", "node.homestead.internal"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		log.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	alpn := []string{"h2", "http/1.1"}
	node := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: alpn,
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: x509.NewCertPool()}
	public := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: alpn,
		ClientAuth: tls.NoClientCert}

	srv := &http.Server{
		Addr: "127.0.0.1:7443",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "homestead spike: %s, server name %q, client certificate requested: no\n", r.Proto, r.TLS.ServerName)
		}),
		TLSConfig: &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			log.Printf("handshake: server name %q", h.ServerName)
			if h.ServerName == "node.homestead.internal" {
				return node, nil
			}
			return public, nil
		}},
	}
	log.Printf("open https://localhost:7443/ in each browser; Ctrl-C to stop")
	log.Fatal(srv.ListenAndServeTLS("", ""))
}
EOF
go run .
```

Then, in each of Safari, Chrome and Firefox:

1. Open `https://localhost:7443/`.
2. Accept the self-signed certificate warning:
   - Safari: "Show Details" → "visit this website";
   - Chrome: "Advanced" → "Proceed";
   - Firefox: "Advanced" → "Accept the Risk and Continue".
3. Pass: no client-certificate prompt appears:
   - Safari and Chrome on macOS: a "Select a certificate" sheet or dialog;
   - Firefox: "User Identification Request".

   The page shows
   `homestead spike: HTTP/2.0, server name "localhost", client certificate requested: no`,
   and the terminal logs `handshake: server name "localhost"`.

   A prompt appears only if the server sends a CertificateRequest. The test is
   strongest on a Mac that has a client identity in its keychain or browser
   (for example an MDM or VPN certificate): there a wrongly requested
   certificate would show up as a prompt.
4. Record the browser and version, whether a prompt appeared, and the page
   text.

Results: _pending_.

## Owner decision, 2026-12-03

Risk 1's shared-record requirement is dropped. `homestead.local` is a unique
record announced with `github.com/brutella/dnssd`, owned by one leader at a
time. Spec section 10 is amended accordingly. The remaining checks passed or
are pending the owner as listed above, so the build proceeds.

## Risk check 5: post-quantum TLS with browsers (Task PQ2)

Spec §18, risk 5. Run on 2026-12-03 on the same Mac as the checks above.

The certificate is chosen by server name (spec §10, amended 2026-12-03). An
earlier run chose by the signature algorithms the client offered. That run
showed that OpenSSL 4.1, and the curl built on it, offers ML-DSA, so it would
have been shown a certificate from a CA its user never trusted. The rule was
changed, and every check below was run again against the new rule.

### What ran

`spikes/pqtls/main.go` is not committed: `spikes/` is gitignored, so it exists
only in this working tree. It makes a throwaway cluster CA (ML-DSA-65) and web
CA (ECDSA P-256) in memory. Each issues one certificate for a throwaway node
with hostname `localhost`, through `ca.SignNode` and `ca.SignWeb`. The names
are `localhost`, `localhost.local` and `homestead.local`.

It serves on `:7443` with the daemon's own TLS configuration,
`transport.ServerTLS`:

- TLS 1.3 only, with the hybrid ML-KEM groups X25519MLKEM768,
  SecP256r1MLKEM768 and SecP384r1MLKEM1024. Any other client is refused at
  the handshake.
- The certificate depends on the server name alone:
  - `tool.homestead.internal` (`transport.ToolServerName`), which
    Homestead's own programs send: the ML-DSA-65 node certificate;
  - `node.homestead.internal`: the node certificate, with a client
    certificate required;
  - any other name, or none: the ECDSA web certificate, whatever signature
    algorithms the client offers.

The spike wraps the configuration's per-client `GetCertificate` only to
record which certificate it returned. `/` is a page and `/status` the same
as text. Each reports:

- the key exchange, TLS version, HTTP protocol and server name;
- the certificate shown;
- whether the client offered ML-DSA signatures, and the signature schemes it
  offered;
- the user agent.

It writes `spikes/pqtls/ca.crt` and `spikes/pqtls/web-ca.crt` and prints:

```
Serving https://localhost:7443/ (and /status as text)
Trust the web CA certificate in each browser: spikes/pqtls/web-ca.crt
The cluster CA certificate, for clients that send tool.homestead.internal: spikes/pqtls/ca.crt
```

`spikes/pqtls/check/main.go`, also uncommitted, runs the Go-client checks
against it. The OpenSSL and curl checks below were run by hand. The spike
was stopped after the checks.

### Automated checks: PASS

Spec §18's three checks:

| Check | Result |
|---|---|
| Homestead's own client, using `tool.homestead.internal`, is shown the ML-DSA certificate | **PASS** |
| A client limited to classical groups is refused | **PASS** (Go and OpenSSL) |
| Browsers complete a handshake and are shown the ECDSA certificate | Machine stand-ins **PASS**: Go, OpenSSL 4.1 and curl, all of which offer ML-DSA, are shown the web certificate at `localhost` or `homestead.local`, and verify it against the web CA alone. Browsers: PENDING-OWNER, below. |

Go clients, `go run ./spikes/pqtls/check`:

```
PASS  transport.PublicClient (the command-line tool), server name tool.homestead.internal, pinning the cluster CA
      TLS 1.3, X25519MLKEM768, HTTP/2.0, shown the node certificate (ML-DSA-65), and the page agrees; the client offered ML-DSA
PASS  Go client with default settings (offers ML-DSA), server name localhost, trusting only the web CA
      TLS 1.3, X25519MLKEM768, HTTP/2.0, shown the web certificate (ECDSA-SHA256), and the page agrees; the client offered ML-DSA
PASS  Go client with default settings (offers ML-DSA), server name homestead.local, trusting only the web CA
      TLS 1.3, X25519MLKEM768, HTTP/2.0, shown the web certificate (ECDSA-SHA256), and the page agrees; the client offered ML-DSA
PASS  Go client offering only classical key exchanges (X25519, P-256)
      refused at the handshake: remote error: tls: internal error
PASS  Go client offering at most TLS 1.2
      refused at the handshake: remote error: tls: internal error
```

OpenSSL 4.1.0 (`/opt/homebrew/bin/openssl`) with its default signature
schemes, which begin with ML-DSA. At `localhost`, trusting only the web CA,
it is shown the web certificate and verifies it:

```
$ printf 'GET /status HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n' |
    openssl s_client -connect localhost:7443 -servername localhost -groups X25519MLKEM768 \
      -CAfile spikes/pqtls/web-ca.crt -verify_return_error -brief -ign_eof
Protocol version: TLSv1.3
Signature type: ecdsa_secp256r1_sha256
Verification: OK
Negotiated TLS1.3 group: X25519MLKEM768
key exchange: X25519MLKEM768
certificate shown: web certificate (ECDSA P-256, from the web CA)
ML-DSA signatures offered: true
```

With `-servername tool.homestead.internal`, trusting only the cluster CA
(`-CAfile spikes/pqtls/ca.crt`), it is shown the node certificate and
verifies it:

```
Signature type: mldsa65
Verification: OK
Negotiated TLS1.3 group: X25519MLKEM768
certificate shown: node certificate (ML-DSA-65, from the cluster CA)
```

With classical groups only (`-groups X25519:P-256`), it is refused:

```
...:tlsv1 alert internal error:ssl/record/rec_layer_s3.c:910:SSL alert number 80
```

All the refused clients connected from `::1`. The server logged one Warn for
them, as designed: at most once per address per hour.

```
WARN refused a client at the TLS handshake client=::1 reason="transport: the client offered no post-quantum key exchange (hybrid ML-KEM); see the supported browsers"
```

A refused client sees the alert `internal_error` (80). That is what
`crypto/tls` sends when `GetConfigForClient` returns an error.

### curl

This Mac's system curl does **not** support `--curves X25519MLKEM768`:

```
$ /usr/bin/curl --version
curl 8.7.1 (x86_64-apple-darwin26.0) libcurl/8.7.1 (SecureTransport) LibreSSL/3.3.6 zlib/1.2.12 nghttp2/1.69.0
$ /usr/bin/curl -sS --curves X25519MLKEM768 --cacert spikes/pqtls/web-ca.crt https://localhost:7443/status
curl: (59) failed setting curves list: 'X25519MLKEM768'
```

Without `--curves` it offers no hybrid group, so the server refuses it:

```
curl: (35) LibreSSL/3.3.6: error:1404B438:SSL routines:ST_CONNECT:tlsv1 alert internal error
```

Homebrew's curl (`/opt/homebrew/opt/curl/bin/curl`, keg-only) does support
it. It sends `localhost` and offers ML-DSA. It is shown the web certificate,
and verifies it against the web CA alone:

```
$ curl --version
curl 8.23.0 (aarch64-apple-darwin27.0.0) libcurl/8.23.0 OpenSSL/4.1.0 ...
$ curl -v --curves X25519MLKEM768 --cacert spikes/pqtls/web-ca.crt https://localhost:7443/status
* ALPN: curl offers h2,http/1.1
* SSL connection using TLSv1.3 / TLS_AES_128_GCM_SHA256 / X25519MLKEM768 / id-ecPublicKey
* ALPN: server accepted h2
* Server certificate:
*   issuer: CN=Homestead cluster web CA
*   Certificate level 0: Public key type EC/prime256v1 (256/128 Bits/secBits), signed using ecdsa-with-SHA256
*   Certificate level 1: Public key type EC/prime256v1 (256/128 Bits/secBits), signed using ecdsa-with-SHA256
*   subjectAltName: "localhost" matches cert's "localhost"
< HTTP/2 200
key exchange: X25519MLKEM768
TLS version: TLS 1.3
HTTP protocol: HTTP/2.0
server name sent: localhost
certificate shown: web certificate (ECDSA P-256, from the web CA)
ML-DSA signatures offered: true
user agent: curl/8.23.0
```

**Resolved.** The earlier run recorded a note for the owner: a client that
offers ML-DSA but trusts only the web CA would be shown the node certificate
and would fail. The server-name rule resolves it. Only a client that sends
`tool.homestead.internal` is shown the node certificate, and Homestead's own
client, which sends that name, pins the cluster CA.

### Browsers

Run 2026-12-03 by the controller, against `go run ./spikes/pqtls`, which
serves the production `transport.ServerTLS`.
- No trust store was changed. Each browser skipped certificate verification
  for this throwaway CA: Chrome with `--ignore-certificate-errors` in a
  throwaway profile, WebKit with Playwright's `ignoreHTTPSErrors`.
- That does not affect what is checked here: the key exchange, and which
  certificate is shown.

| Browser | Version | Key exchange | Certificate shown | ML-DSA offered | Result |
|---|---|---|---|---|---|
| Chrome (headless, installed app) | 158.0.8127.88 | X25519MLKEM768, TLS 1.3, HTTP/2 | web certificate (ECDSA P-256) | yes (MLDSA44/65/87) | **PASS** |
| Chromium (VS Code's built-in browser) | Chrome 150 / Electron 43 | X25519MLKEM768, TLS 1.3, HTTP/2 | web certificate (ECDSA P-256) | yes (MLDSA44/65/87) | **PASS** |
| WebKit (Playwright build, using macOS's WebKit networking process; Safari 26 user agent) | Safari 26.0 engine | X25519MLKEM768, TLS 1.3, HTTP/2 | web certificate (ECDSA P-256) | no | **PASS** |
| Firefox (Playwright build v1572) | 159.0 | not reached | not reached | not reached | **NOT RUN** (2026-12-04, and again 2026-12-05 with a fresh `HOME`): the browser exits as it starts, before it connects, so neither pass nor fail. See "Firefox" below. |

Chrome already offers ML-DSA signatures. Under the earlier rule, choosing
the certificate by the signature algorithms a client offers, Chrome would
have been shown the ML-DSA node certificate from a CA it does not trust.
Choosing by server name is what makes today's Chrome work, not only some
future browser.

### Firefox

Tried on 2026-12-04 in Task 21b, which installed Playwright 1.65.2 and its
Firefox 159.0 (build v1572) on this Mac (macOS 27.2.1). It was tried twice:
- against a daemon at `https://127.0.0.1:17491/`;
- as a Firefox project of the end-to-end test (`web/e2e`).

Both times Firefox exited with status 1 before it opened any connection,
printing only:

```
*** You are running in headless mode.
Could not find profile folder.
```

Started by hand, it does the same with a fresh `-profile` directory, with
another `HOME`, and outside the agent's sandbox.

What was seen:
- Creating `~/Library/Application Support/Firefox` is refused with
  "Operation not permitted", from a sandboxed and an unsandboxed shell alike.
  Creating a file elsewhere in `~/Library/Application Support` succeeds.
- Reading `~/Library/Application Support/Google/Chrome` is refused the same
  way.

So the environment that runs the agents withholds browsers' profile folders.
The likely cause of the failure is that environment, not Homestead and not
the key exchange. This is inferred, not traced: Firefox prints that line when
its profile service cannot start, and that service keeps its files in
`~/Library/Application Support/Firefox`, whatever profile directory it is
given.

Chromium and WebKit ran the end-to-end test in the same run. Playwright
starts both with a profile in a temporary directory. No trust store or folder
was changed to get past this. Firefox stays out of the supported browsers
until a run from an ordinary login session passes.

**Retried once on 2026-12-05** (Task 21b, round 2), with the same Firefox
159.0 (build v1572) and Playwright 1.65.2. Playwright launched it with `HOME`
set, through its `env` launch option, to a new, empty directory under the
agent's temporary directory, as a Firefox project of the end-to-end test. It
failed as before, in under half a second, before any connection:

```
<launching> …/firefox-1572/firefox/Nightly.app/Contents/MacOS/firefox -no-remote -headless -profile …/playwright_firefoxdev_profile-eYnVE7 -juggler-pipe -silent
[pid=26726][err] *** You are running in headless mode.
[pid=26726][err] Could not find profile folder.
[pid=26726] <process did exit: exitCode=1, signal=null>
```

The new `HOME` stayed empty: Firefox wrote nothing under it. So the key
exchange group and the certificate shown are still not reached, and the result
is still **NOT RUN**. Nothing under `~/Library` was changed, and nothing more
was tried.
