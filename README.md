# UniCompute (Go 1.27)

A zero-trust P2P compute and storage grid separating a lightweight WSS control plane (`unicompute-coordinator`) from symmetric DTLS 1.2 WebRTC peers (`unicompute-node`, `unicompute-gui`).

---

## 1. Executive Summary & 5-Objective Architecture

UniCompute is organized around five architectural objectives. The table below distinguishes **what is live in this repository** from **planned / next-phase work** (Semester VIII / future milestones).

| Objective | Subsystem Packages | Live in This Repo | Planned / Next |
|---|---|---|---|
| **O1: P2P Transport & NAT Traversal** | `pkg/signaling`, `pkg/nat`, `pkg/transport`, `pkg/relay`, `internal/{iceurl,pingtracker}` | Outbound WSS signaling (`:443` / local `:8080`), Ed25519 TOFU registration with optional persistent `-pinned-keys`, virtual NIC pruning (`SetInterfaceFilter`), dual-stack IPv4/IPv6 STUN, RFC 6598 CGNAT detection, early trickle-ICE candidate buffering, `pion/webrtc/v4` + `pion/dtls/v3` dual DataChannels (`stream`, `chunk`), 16 MiB SCTP receive buffer, embedded TURN (`pkg/relay/turn.go` on `pion/turn/v5` with configurable `-turn-min-port`/`-turn-max-port`). | Blind TCP relay wiring (`cmd/unicompute-relay` removed; `pkg/relay` is not auto-invoked by `transport.Manager.ConnectPeer`). |
| **O2: Multi-Tier CPU Sandboxing** | `pkg/codeexec`, `pkg/remoteshell`, `internal/capbuf` | **Tier 2 Live**: hardened Docker OCI execution (`gcc:14` with `512m` for C/C++, `python:3.13-slim` with `256m` for Python, `--pull=never`, `--network none`, `--ipc=none`, `--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges:true`, `--pids-limit 64`, `--ulimit fsize=16777216:16777216`, `--user 65534:65534`, `OwnerID`-scoped orphan reaping) + allowlist-gated remote shell with OS process-tree teardown. | Tier 1a Wasmtime/WASI, optional isolated Deno/Pyodide, Linux-only gVisor `runsc` (not Docker Desktop on Windows), Win32 AppContainer. |
| **O3: Cross-Vendor GPU Acceleration & Watchdog Governance** | `pkg/gpu`, `pkg/gpu/hipify`, `pkg/gpu/onnx`, `pkg/gpu/sandbox`, `pkg/gpu/watchdog`, `internal/winjob` | **Partial / Simulated**: pure-Go DXGI COM vtable probe on Windows (WMI fallback) + `nvidia-smi` / `rocm-smi` / `/sys/class/drm` probing, static CUDA-to-HIP analyzer & translator (`hipify-clang` + builtin fallback), Win32 JobObject (`internal/winjob`) and Unix `nice 19` + `systemd-run` cgroups v2 arg builder, 50 ms battery & user-activity watchdog. `pkg/gpu/onnx` is **pure-Go simulated (`Simulated: true`)**. | Native out-of-process ONNX Runtime worker, P2P GPU RPC. |
| **O4: Client-Encrypted `RS(6,3)` Storage** | `pkg/blobstore`, `pkg/node` | **Local Live**: content-addressed disk vault (`pkg/blobstore`) with SHA-256 verification and bit-rot scrub, `reservedBytes` quota enforcement, startup `tmp/` sweep, and fail-closed unsolicited chunk pushes (`-allow-unsolicited-chunks` defaults to `false`, capped at 64 MiB/peer). | FastCDC chunking + client-side AES-256-GCM (**cross-user convergent MLE explicitly disabled** to prevent confirmation-of-a-file attacks), `RS(6,3)` Reed-Solomon dispersal, Startup Safemode, key-free lazy repair, read-only `/inputs` & tmpfs. |
| **O5: Locality-Aware Delay Scheduling, Verification & DAGs** | `cmd/unicompute-gui`, `pkg/instrumentation` | **UI / Telemetry Live**: offline light-mode Desktop Workstation GUI (zero external CDNs), per-peer `PathMetrics` and fleet NAT telemetry, manual dispatch and live WebSocket event stream. | Delay Scheduling (`NODE_LOCAL` → `LAB_LOCAL` → `ANY`), Pending Queue, LATE speculation, Ed25519 + 5–10% Sarmenta spot-checks, P2P ObjectRef DAGs. |

**Invariant CP-1 (Data Plane Independence):** Established WebRTC P2P connections, chunk transfers, and stream messages continue uninterrupted if the central signaling coordinator disconnects or terminates.

---

## 2. Package Architecture

```text
UniComputeOBJ1/
├── cmd/
│   ├── unicompute-node/          # Contributor peer storage & compute node CLI
│   ├── unicompute-coordinator/   # Headless WSS signaling hub & embedded TURN coordinator
│   ├── unicompute-gui/           # Desktop Workstation GUI daemon & embedded frontend (zero CDNs)
│   ├── test-samples/             # Standalone HIPIFY, checkpoint & live Docker sample verifier
│   └── verify-obj3/              # Objective 3 GPU probe, watchdog, sandbox & simulated ONNX verifier
├── internal/
│   ├── capbuf/                   # Bounded stdout/stderr capture buffers
│   ├── iceurl/                   # STUN/TURN URL validation and normalization helpers
│   ├── pingtracker/              # Bounded DataChannel ping/pong correlation and RTT tracking
│   └── winjob/                   # Win32 JobObject memory, process count, and priority wrapper
├── deploy/                       # Dockerfile, docker-compose.yml, Caddyfile, systemd & Ubuntu setup
├── docs/
│   ├── linux.md                  # Linux deployment, operation & verification guide
│   └── windows.md                # Windows deployment, operation & verification guide
├── pkg/
│   ├── blobstore/                # Content-addressed disk vault, reservedBytes quotas, tmp/ sweep, SHA-256 scrub
│   ├── codeexec/                 # Hardened Docker OCI sandbox (C, C++, Python) & OwnerID orphan reaping
│   ├── gpu/                      # DXGI / nvidia-smi / rocm-smi / DRM probe, hipify, simulated onnx, sandbox, watchdog
│   ├── instrumentation/          # PathMetrics, candidate-pair classification, FleetNATStats
│   ├── nat/                      # Dual-stack STUN probing, RFC 6598 CGNAT detection, virtual NIC filter
│   ├── node/                     # Unified Node facade, Substrate interface & Month 1 StubNode
│   ├── protocol/                 # Wire framing, envelopes, chunk transfer messages
│   ├── relay/                    # Standalone embedded TURN server (pion/turn/v5; turn.go)
│   ├── remoteshell/              # Allowlist-gated shell execution with OS process-tree teardown
│   ├── signaling/                # WSS hub/client with Ed25519 TOFU & persistent pinned keys
│   └── transport/                # pion/webrtc/v4 manager, 16 MiB SCTP buffer, trickle-ICE buffer, DTLS 1.2 (v3)
├── samples/                      # Canonical C, C++, Python, GPU CUDA/JSON & security test samples
├── go.mod                        # Go 1.27
└── go.sum
```

---

## 3. Substrate Interface (`node.Substrate`)

Higher objectives consume the storage, transport, and path-telemetry primitives exposed by `node.Substrate` (and `node.StubNode` for in-memory testing):

```go
type Substrate interface {
    // Local Content-Addressed Blob Store & Quotas
    PutBlob(id string, r io.Reader) (int64, error)
    GetBlob(id string) (io.ReadCloser, error)
    HasBlob(id string) bool
    DeleteBlob(id string) error
    StatBlob(id string) (blobstore.BlobInfo, error)
    ListBlobs() ([]blobstore.BlobInfo, error)
    VerifyBlob(id string) (bool, error)
    Scrub() ([]string, error)
    StorageUsage() blobstore.StorageUsage

    // P2P Data Plane (WebRTC DataChannels: stream + chunk)
    TransferChunk(ctx context.Context, peerID string, chunkID string) error
    FetchChunk(ctx context.Context, peerID string, chunkID string, expectedSize int64) error
    SendStream(peerID string, data []byte) error

    // Path Telemetry & Fleet Discovery
    GetPathMetrics(peerID string) (instrumentation.PathMetrics, bool)
    FleetStats() instrumentation.FleetNATStats
    NATReport() *nat.NATReport
    GetConnectedPeers() []string
    GetFleetNodes(ctx context.Context) ([]string, error)

    Close() error
}
```

### Target Interaction Matrix
| Objective | Interaction with `node.Substrate` |
|---|---|
| **O2 (CPU Sandboxing)** | Exchanges bounded code jobs over the `stream` channel and enforces hardened Docker OCI isolation (`512m` C/C++, `256m` Python, `--pull=never`). |
| **O3 (GPU & Governance)** | Probes local GPU hardware, applies watchdog preemption, gates CUDA portability with HIPIFY, and persists simulated ONNX checkpoints. |
| **O4 (Encrypted `RS(6,3)` Storage — Planned)** | Will apply FastCDC + client-side AES-256-GCM (cross-user MLE disabled) and `RS(6,3)` erasure-coded dispersal on top of `PutBlob`, `GetBlob`, `HasBlob`, `TransferChunk`, and `FetchChunk`. |
| **O5 (Locality Scheduling — Planned)** | Will read `GetPathMetrics`, `FleetStats`, and `StorageUsage` to drive delay scheduling (`NODE_LOCAL` → `LAB_LOCAL` → `ANY`) and LATE speculation. |

---

## 4. Empirical Defect Fixes & Windows-Specific Engineering

1. **WebSocket Keepalive & Deadlines**: Ping tickers, read deadlines, and pong handlers prevent consumer NATs from silently dropping idle signaling connections.
2. **SCTP Receive Buffer Raised to 16 MiB**: `settingEngine.SetSCTPMaxReceiveBufferSize(16 * 1024 * 1024)` avoids throughput caps on high-RTT residential links.
3. **Chunk Segmentation & Backpressure**: Chunk transfers segment payloads into 60 KiB frames with SCTP `BufferedAmount` flow control to prevent unbounded buffering.
4. **Dual-Stack STUN Probing**: Probes IPv4 and IPv6 STUN servers so native IPv6 peers can bypass IPv4 CGNAT.
5. **Carrier-Grade NAT (CGNAT) Detection**: Checks RFC 6598 (`100.64.0.0/10`) to distinguish hole-punchable consumer NATs from CGNAT gateways.
6. **Virtual Adapter Pruning (`SetInterfaceFilter`)**: Drops Hyper-V (`vEthernet`), WSL2, Docker bridges, VirtualBox, TAP, and VPN interfaces that pollute ICE candidates.
7. **Windows Socket Reset Handling**: Treats `WSAENETRESET` (10052) and `WSAECONNRESET` (10054) from unreachable hole-punch targets as transient errors.
8. **Fail-Closed Storage Pushes**: Incoming unsolicited peer chunk pushes are rejected by default (`-allow-unsolicited-chunks=false`) and capped at 64 MiB per peer when opted in.

---

## 5. Verification Record & Commands

Requires **Go 1.27** (e.g., `1.27.5`), Docker (for live `-run-docker` tests), Python 3 (for `test_pack.py`), and Node.js (for JS syntax check):

```bash
go vet ./...
go test -race -count=1 ./...
go run ./cmd/test-samples                 # HIPIFY, checkpoint & wire protocol round-trip
go run ./cmd/test-samples -run-docker     # Live Docker sandbox assertions (all 8 samples)
go run ./cmd/verify-obj3                  # GPU probe, HIPIFY, sandbox, watchdog & simulated ONNX
python -m unittest test_pack.py           # Digest packer unit tests
node --check cmd/unicompute-gui/web/js/app.js
```

On Windows, build and run the full verification suite with:
```powershell
powershell -ExecutionPolicy Bypass -File .\build.ps1
powershell -ExecutionPolicy Bypass -File .\test_all.ps1
```

On Linux, compile static CGO-free binaries with:
```bash
./build_linux.sh
```

Note: `pkg/node` includes `TestNode_InvariantCP1_CoordinatorFailureResilience`, proving Data Plane Independence (Invariant CP-1) after terminating the signaling hub.

---

## 6. Key Engineering Decisions

1. **Pion v4 Stack**: Built on `pion/webrtc/v4`, `pion/dtls/v3`, `pion/ice/v4`, `pion/stun/v4`, and `pion/turn/v5`.
2. **Ed25519 TOFU & Persistent Keys**: Signaling registration authenticates node identities with Ed25519 signatures; coordinators support `-pinned-keys` JSON persistence and reject duplicate/impersonating node IDs.
3. **Storage Safety**: `pkg/blobstore` isolates active blobs in `data/`, stages atomic writes in `tmp/` (swept on startup), and tracks in-flight writes with `reservedBytes`.
4. **Windows Smart App Control**: `build.ps1`, `run-gui.ps1`, and `test_all.ps1` auto-sign compiled binaries using the first available `CodeSigningCert` in `Cert:\CurrentUser\My` (or generate `CN=UniCompute Dev`).

---

## 7. Desktop Workstation GUI & Remote Code Execution

The Desktop Workstation GUI (`cmd/unicompute-gui`) serves an offline, zero-CDN control room across Coordinator, Worker, and System views:

- **One-Time Bootstrap Authentication**: On startup, `unicompute-gui` emits a single-use 30s bootstrap URL (`GET /auth/bootstrap?code=...`) that exchanges for an `HttpOnly; SameSite=Strict` `uc_session` cookie and redirects to `/` (replays return `401 Unauthorized`). For headless automation, pass `-headless -print-session-token` to emit the session bearer token to stdout.
- **Security Flags**:
  - `-enable-local-shell` (default `false`): opt-in gate for local GUI `/api/shell/exec`.
  - `-enable-remote-shell` + `-shell-allowlist`: opt-in peer allowlist for remote shell execution.
  - `-allow-unsolicited-chunks` (default `false`): opt-in gate for peer-pushed unsolicited chunks (64 MiB/peer cap).
  - `-gpu-ignore-battery` / `-gpu-ignore-user-activity`: bypass watchdog preemption during plugged-in lab runs or automated tests.
  - `-listen 127.0.0.1` (non-loopback binds refused unless `-allow-remote-gui` is supplied).

### Remote Code Execution (`unicompute-node` CLI & `pkg/codeexec`)
Workers opt in via `-enable-code-execution`, `-code-allowlist <peerIDs|*>`, and `-code-timeout <1-30>` (requires pre-pulled Docker images `gcc:14` and `python:3.13-slim`; containers launch with `--pull=never`).

```text
> connect node-B
> run node-B python "./my examples/hello world.py" ./input.txt
```

**Container Limits**:
- **Memory**: `512m` (`--memory-swap 512m`) for `c` and `cpp`; `256m` (`--memory-swap 256m`) for `python`.
- **Isolation**: `--pull=never`, `--network none`, `--ipc=none`, `--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges:true`, `--cpus 1.0`, `--pids-limit 64`, `--ulimit fsize=16777216:16777216`, `--user 65534:65534`, `/tmp` tmpfs (`noexec` for Python; `exec` only for C/C++ compile+run), and `OwnerID`-scoped container reaping.
- **Payload Caps**: Source ≤ 12 KiB, stdin ≤ 4 KiB, stdout/stderr ≤ 3 KiB each, wire frame ≤ 48 KiB.
- **Timeout & Concurrency**: 1–30s per job (default 10s), default worker concurrency of 2.

### Launching the Desktop Workstation
- **Windows**: `.\run-gui.bat` or `.\run-gui.ps1` (defaults to `-Signaling ws://127.0.0.1:8080/ws`; extra flags pass through)
- **Linux**: `./run-gui.sh` (or `./bin/unicompute-gui -headless -port 23080`)
- **Go Toolchain**: `go run ./cmd/unicompute-gui -port 23080`

For platform-specific setup, firewalling, multi-node walkthroughs, and sample tests:
- **Windows Guide**: [`docs/windows.md`](docs/windows.md)
- **Linux Guide**: [`docs/linux.md`](docs/linux.md)
