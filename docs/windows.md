# UniCompute: Windows 10/11 Deployment, Operation & Testing Guide

This guide covers prerequisites, code signing, building, operating, and verifying **UniCompute** (`Go 1.27`) on Windows 10 and Windows 11 (64-bit AMD64/ARM64).

---

## Table of Contents
1. [Architecture Overview & Binaries](#1-architecture-overview--binaries)
2. [Prerequisites Installation](#2-prerequisites-installation)
3. [Windows Security, Code Signing & Smart App Control](#3-windows-security-code-signing--smart-app-control)
4. [Cloning the Repository & Building Binaries](#4-cloning-the-repository--building-binaries)
5. [Automated Master Verification Suite (`test_all.ps1`)](#5-automated-master-verification-suite-test_allps1)
6. [Pre-Pulling Docker Sandbox Images](#6-pre-pulling-docker-sandbox-images)
7. [Running a 2-Node Cluster on Windows](#7-running-a-2-node-cluster-on-windows)
8. [CLI Command Reference & Feature Walkthrough](#8-cli-command-reference--feature-walkthrough)
9. [Sample Programs & Security Boundary Tests](#9-sample-programs--security-boundary-tests)
10. [Desktop Workstation GUI Operation](#10-desktop-workstation-gui-operation)
11. [Troubleshooting & Windows Diagnostics](#11-troubleshooting--windows-diagnostics)

---

## 1. Architecture Overview & Binaries

UniCompute follows a 5-objective architecture separating a lightweight WSS control plane (`unicompute-coordinator`) from symmetric DTLS 1.2 WebRTC peers (`unicompute-node`, `unicompute-gui`):

- **O1 — P2P Transport & NAT Traversal (Live)**: `pion/webrtc/v4` + `pion/dtls/v3` + `pion/ice/v4` + `pion/stun/v4` + `pion/turn/v5`, dual-stack STUN, RFC 6598 CGNAT detection, virtual NIC pruning (Hyper-V/WSL/Docker/VPN), early trickle-ICE candidate buffering, Ed25519 TOFU signaling with optional `-pinned-keys`, 16 MiB SCTP receive buffer, and embedded TURN (`pkg/relay/turn.go` with `-turn-min-port`/`-turn-max-port`).
- **O2 — Multi-Tier CPU Sandboxing (Tier 2 Live)**: hardened Docker OCI containers (`gcc:14` `512m` for C/C++, `python:3.13-slim` `256m` for Python, `--pull=never`, `--network none`, `--ipc=none`, `--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges:true`, `--pids-limit 64`, `--ulimit fsize=16777216:16777216`, `--user 65534:65534`, `OwnerID`-scoped orphan reaping) and allowlist-gated remote shell with OS process-tree teardown. *(Planned: Tier 1a Wasmtime/WASI, optional isolated Deno/Pyodide, Linux-only gVisor `runsc` (not Docker Desktop on Windows), Win32 AppContainer.)*
- **O3 — GPU Acceleration & Governance (Partial / Simulated)**: pure-Go DXGI COM vtable adapter probe (`dxgi.dll` with PowerShell `Win32_VideoController` WMI fallback), `directml.dll`/`nvcuda.dll` checks, `nvidia-smi` telemetry enrichment, 50 ms battery & user-activity watchdog, Win32 JobObject memory/process/priority limits (`internal/winjob`), static CUDA-to-HIP analyzer & translator (`hipify-clang` + builtin fallback), and **pure-Go simulated ONNX runner (`Simulated: true`)** with SHA-256 checkpoint persistence. *(Planned: native out-of-process ONNX Runtime worker, P2P GPU RPC.)*
- **O4 — Encrypted `RS(6,3)` Storage (Local Live)**: content-addressed disk vault (`pkg/blobstore`) with SHA-256 scrub, `reservedBytes` quota enforcement, startup `tmp/` sweep, and fail-closed unsolicited chunk pushes (`-allow-unsolicited-chunks` default `false`, capped at 64 MiB/peer). *(Planned: FastCDC + client-side AES-256-GCM with cross-user MLE disabled, `RS(6,3)` dispersal, Startup Safemode, key-free lazy repair.)*
- **O5 — Locality Scheduling, Verification & DAGs (UI / Telemetry Live)**: offline light-mode Desktop Workstation GUI (zero external CDNs), per-peer path telemetry (`pkg/instrumentation`), and manual dispatch. *(Planned: Delay Scheduling, Pending Queue, LATE speculation, Ed25519 + Sarmenta spot-checks, P2P ObjectRef DAGs.)*

Binaries built into `bin\` by `.\build.ps1`:

| Binary | Description |
|---|---|
| `bin\unicompute-node.exe` | Contributor peer node daemon & interactive CLI. |
| `bin\unicompute-coordinator.exe` | Headless WSS signaling hub & embedded TURN coordinator (`-turn-min-port`/`-turn-max-port`). |
| `bin\unicompute-gui.exe` | Desktop Workstation GUI daemon with embedded zero-CDN frontend and one-time `/auth/bootstrap?code=...` cookie auth. |
| `bin\verify-obj3.exe` | Objective 3 GPU probe, HIPIFY, Win32 JobObject, watchdog & simulated ONNX verifier. |
| `bin\test-samples.exe` | Standalone HIPIFY, checkpoint, wire-protocol & `-run-docker` sample verification runner. |

*(Legacy `cmd/unicompute-relay` has been removed; NAT traversal relies on Pion ICE and embedded/external TURN.)*

---

## 2. Prerequisites Installation

Requirements: Windows 10 (Build 19041+) or Windows 11 (64-bit), virtualization enabled in BIOS/UEFI, at least 8 GB RAM and 15 GB disk.

### 2.1 Git for Windows
```powershell
winget install --id Git.Git -e --source winget
git --version
```

### 2.2 Go Programming Language (`Go 1.27` / `1.27.5`)
```powershell
winget install --id GoLang.Go -e --source winget
# Or download Go 1.27.5 MSI from https://go.dev/dl/
go version   # Expected: go version go1.27.x windows/amd64 (requires >= 1.27)
```

### 2.3 Docker Desktop with WSL2 Backend
```powershell
wsl --install --no-distribution
wsl --update
winget install --id Docker.DockerDesktop -e --source winget
```
Launch Docker Desktop, select the **WSL 2 based engine**, ensure it is in **Linux container mode**, and confirm:
```powershell
docker info --format '{{.ServerVersion}}'
```

### 2.4 GPU Drivers & Runtime
- **DirectX 12 / DirectML**: Built into Windows 10 (1903+) and Windows 11 (`directml.dll`).
- **NVIDIA (CUDA)**: Install latest Game Ready / Studio driver (`nvcuda.dll` + `nvidia-smi`).
- **AMD / Intel**: Primary hardware enumeration uses pure-Go DXGI COM calls (`dxgi.dll`) for accurate 64-bit VRAM without spawning PowerShell; WMI (`Win32_VideoController`) is used only if DXGI fails.

### 2.5 Browser Runtime for Desktop GUI
Uses pre-installed Microsoft Edge or Google Chrome in borderless app-window mode (no Electron or WebView2 installer required).

---

## 3. Windows Security, Code Signing & Smart App Control

### 3.1 PowerShell Execution Policy
```powershell
Set-ExecutionPolicy -Scope Process -ExecutionPolicy Bypass -Force
```

### 3.2 Unblocking Downloaded Archives
```powershell
Get-ChildItem -Path . -Recurse | Unblock-File
```

### 3.3 Authenticode Code-Signing & Smart App Control (SAC)
`build.ps1`, `run-gui.ps1`, and `test_all.ps1` select the first available `CodeSigningCert` in `Cert:\CurrentUser\My` or create a self-signed `"CN=UniCompute Dev"` certificate to sign compiled executables in `bin\`. If Smart App Control still blocks local binaries, invoke tools via `go run ./cmd/...` (using Microsoft-signed `go.exe`).

---

## 4. Cloning the Repository & Building Binaries

```powershell
git clone https://github.com/unicompute/obj1.git UniComputeOBJ1
cd UniComputeOBJ1
go version   # Requires Go 1.27.5 (matching go.mod)
powershell -ExecutionPolicy Bypass -File .\build.ps1
```

`build.ps1` enables `$ErrorActionPreference = "Stop"`, checks `$LASTEXITCODE` after every `go build`, compiles `unicompute-node.exe`, `unicompute-coordinator.exe`, `verify-obj3.exe`, `test-samples.exe`, and `unicompute-gui.exe`, and signs them.

---

## 5. Automated Master Verification Suite (`test_all.ps1`)

```powershell
powershell -ExecutionPolicy Bypass -File .\test_all.ps1
```

Phases verified:
1. **Phase 1**: `go vet ./...` and unit tests across all `./pkg/...`, `./cmd/...`, and `./internal/...` packages (passing only when exit code is `0` and output contains no `^--- FAIL:` line; SAC fallback builds & signs test binaries in `bin\`).
2. **Phase 2**: `cmd/verify-obj3` (with SAC fallback build+sign) verifying DXGI/NVIDIA probe, HIPIFY sample reads & checks, Win32 JobObject, 50 ms watchdog, checkpoint integrity, and `Simulated: true` ONNX training/orchestration.
3. **Phase 3**: Native host executions of `samples\c\hello.c` (compiled with `gcc.exe`), `samples\cpp\fib.cpp` (`g++.exe`), `samples\python\calc.py` + `input.txt`, `samples\security\timeout_test.py` (fails immediately if process exits prematurely), and `cmd/test-samples` (automatically passes `-run-docker` when `docker info` succeeds; otherwise marks `network_leak_test.py` and `mem_limit_test.py` as `SKIP`).
4. **Phase 4**: Launches `bin\unicompute-gui.exe` on port `23098` with `-headless -port 23098 -signaling ws://127.0.0.1:8080/ws -print-session-token -gpu-ignore-battery -gpu-ignore-user-activity`; verifies `GET /auth/bootstrap?code=...` sets `uc_session` cookie and rejects replay with `401`; tests REST endpoints, `401` rejection on unauthenticated `/api/shell/exec`, token hygiene, worker allowlist, and `node --check` on frontend JS. Stops **only** the spawned PID in `finally`.
5. **Phase 5**: Summary scorecard.

---

## 6. Pre-Pulling Docker Sandbox Images

Worker containers run with **`--pull=never`**, so pre-pull both runtime images once:
```powershell
docker pull gcc:14
docker pull python:3.13-slim
docker images | Select-String "gcc|python"
```

---

## 7. Running a 2-Node Cluster on Windows

### Coordinator Flags & Auth
`unicompute-coordinator.exe` is a headless WSS signaling hub and optional embedded TURN server. Non-development deployments require `-auth-token` / `UNICOMPUTE_AUTH_TOKEN` (pass `-insecure-no-auth` only for local offline testing). Key flags:
- `-listen` (default `0.0.0.0:8080`), `-turn`, `-turn-port` (`3478`), `-turn-min-port` (`49152`), `-turn-max-port` (`49252`), `-public-ip`, `-realm`, `-turn-url`, `-pinned-keys`.

Health check (use `curl.exe`, not PowerShell's `curl` alias):
```powershell
curl.exe -s http://127.0.0.1:8080/health
curl.exe -s -H "Authorization: Bearer <token>" http://127.0.0.1:8080/api/nodes
```

### Option A: Local Coordinator (Default for Dev)
Terminal 0:
```powershell
.\bin\unicompute-coordinator.exe -listen 127.0.0.1:8080 -insecure-no-auth
```
Terminal 1 (Worker Node B):
```powershell
.\bin\unicompute-node.exe -id node-B -signaling ws://127.0.0.1:8080/ws -enable-code-execution -code-allowlist node-A -code-timeout 15 -enable-remote-shell -shell-allowlist node-A
```
Terminal 2 (Client Node A):
```powershell
.\bin\unicompute-node.exe -id node-A -signaling ws://127.0.0.1:8080/ws
```

### Option B: Public Coordinator (e.g. Render)
Use `-signaling wss://unicompute-coordinator.onrender.com/ws -auth-token $env:UNICOMPUTE_AUTH_TOKEN`. Render free-tier services sleep after 15 minutes of inactivity and do not proxy UDP TURN traffic.

*(Note: Unsolicited peer chunk pushes are rejected by default. Pass `-allow-unsolicited-chunks` only when opting in; pushes are capped at 64 MiB/peer.)*

---

## 8. CLI Command Reference & Feature Walkthrough

### 8.1 WebRTC P2P Signaling & Path Telemetry
```text
> peers
> connect node-B
> ping node-B
> stream node-B Hello from Client Node A!
> metrics
> nat
```

### 8.2 Content-Addressed Storage (CAS) Vault
```text
> put samples\python\input.txt
> list
> stat <blobID>
> transfer node-B <blobID>   # Requires -allow-unsolicited-chunks on node-B
> fetch node-B <blobID>      # Allowed when -allow-blob-fetch=true with empty -blob-allowlist; when -blob-allowlist is set, restricted exclusively to listed peers
> get <blobID> exported_data.txt
> scrub
> del <blobID>
```

### 8.3 Remote Terminal Execution (`exec`)
Requires `-enable-remote-shell -shell-allowlist <peerIDs>` on the worker (disabled by default):
```text
> exec node-B hostname
> exec node-B whoami
> exec all Get-Date
```

### 8.4 Air-Gapped Docker Sandbox Code Execution (`run`)
- `--pull=never` (pre-pulled images only)
- `--network none` and `--ipc=none`
- `--memory 512m --memory-swap 512m` for **`c` / `cpp`** (`gcc:14`); `--memory 256m --memory-swap 256m` for **`python`** (`python:3.13-slim`)
- `--cpus 1.0`, `--pids-limit 64`, `--ulimit fsize=16777216:16777216`
- `--cap-drop ALL`, `--security-opt no-new-privileges:true`, `--user 65534:65534`
- `--read-only` rootfs with `--tmpfs /tmp:rw,noexec,nosuid,nodev,size=64m` (`exec` enabled only for C/C++)
- `OwnerID`-scoped labels and orphan reaping on startup/shutdown
- Bounds: source ≤ 12 KiB, stdin ≤ 4 KiB, stdout/stderr ≤ 3 KiB each, wire frame ≤ 48 KiB, timeout 1–30s

### 8.5 Objective 3: GPU Acceleration & Resource Governance
```powershell
.\bin\unicompute-node.exe -id node-A -signaling ws://127.0.0.1:8080/ws -enable-gpu -gpu-backend auto -gpu-mem-limit-mb 2048 -gpu-watchdog-poll-ms 50
```

| Flag | Default | Description |
|---|---|---|
| `-enable-gpu` | `false` (`true` on GUI) | Enables DXGI/DirectML/CUDA/NVML probe, 50 ms watchdog, and Win32 JobObject governance. |
| `-gpu-backend` | `auto` | Preferred backend (`auto`, `directml`, `cuda`). |
| `-gpu-mem-limit-mb` | `2048` | Hard commit memory ceiling via Win32 JobObject for external assigned child PIDs. |
| `-gpu-watchdog-poll-ms` | `50` | Watchdog polling interval in ms (battery & user-activity monitoring). |
| `-gpu-ignore-battery` | `false` | Ignore battery state (plugged-in lab nodes / automated tests). |
| `-gpu-ignore-user-activity` | `false` (`unicompute-gui` only) | Ignore keyboard/mouse activity preemption during automated runs. |

**Probing & Simulation Boundaries:**
- Windows probing calls `dxgi.dll` (`CreateDXGIFactory1` / `EnumAdapters1` / `GetDesc1`) in pure Go for accurate 64-bit VRAM, falls back to PowerShell `Win32_VideoController` only if DXGI fails, and enriches live VRAM/temperature/power draw via `nvidia-smi` for NVIDIA GPUs.
- `pkg/gpu/onnx` is a **pure-Go simulated runner (`Simulated: true`)** validating checkpoint serialization, SHA-256 verification, and preemption without native ONNX Runtime CGO bindings.

Interactive commands:
```text
> gpu
> hipify samples\gpu\portable_vector_add.cu
> gpu-run onnx samples\gpu\test_model.json 10
```

---

## 9. Sample Programs & Security Boundary Tests

All sample sources live directly in `samples\` (not duplicated here so this guide cannot drift from the actual files).

| Sample File | Language / Type | How to Run | Expected Outcome |
|---|---|---|---|
| `samples\python\calc.py` + `samples\python\input.txt` | Python 3 stdin stats | `run node-B python samples\python\calc.py samples\python\input.txt` | `ExitCode == 0`, `Records Processed : 32` |
| `samples\python\matrix_multiply.py` | Python 3 benchmark | `run node-B python samples\python\matrix_multiply.py` | `ExitCode == 0`, matrix checksum output |
| `samples\c\hello.c` | ISO C17 (FNV-1a) | `run node-B c samples\c\hello.c` | `ExitCode == 0`, `Status: C worker execution passed.` |
| `samples\c\system_info.c` | ISO C17 (Murmur3-32) | `run node-B c samples\c\system_info.c` | `ExitCode == 0`, `Status: C worker execution passed.` |
| `samples\cpp\fib.cpp` | C++17 Fibonacci | `run node-B cpp samples\cpp\fib.cpp` | `ExitCode == 0`, Golden Ratio convergence |
| `samples\security\timeout_test.py` | Security (timeout) | `run node-B python samples\security\timeout_test.py` | `TimedOut == true`, `ExitCode != 0` |
| `samples\security\network_leak_test.py` | Security (`--network none`) | `run node-B python samples\security\network_leak_test.py` | `ExitCode == 0`, `AIR-GAP VERIFICATION PASSED` |
| `samples\security\mem_limit_test.py` | Security (`256m` RAM cap) | `run node-B python samples\security\mem_limit_test.py` | `ExitCode == 137` (OOM kill) or `MEMORY CAPPING ENFORCED` |
| `samples\gpu\portable_vector_add.cu` | CUDA (portable) | `hipify samples\gpu\portable_vector_add.cu` | `TRANSLATE_TO_HIP` |
| `samples\gpu\matrix_transpose.cu` | CUDA (shared mem) | `hipify samples\gpu\matrix_transpose.cu` | `TRANSLATE_TO_HIP` |
| `samples\gpu\warp_reduction.cu` | CUDA (warp blocker) | `hipify samples\gpu\warp_reduction.cu` | Blocked, `EXECUTE_NVIDIA_ONLY` |
| `samples\gpu\inline_ptx.cu` | CUDA (PTX blocker) | `hipify samples\gpu\inline_ptx.cu` | Blocked, `REJECT_RECOMMEND_ONNX` |
| `samples\gpu\test_model.json` | JSON model capsule | `go run ./cmd/test-samples` | Parsed JSON & SHA-256 checkpoint verified |

Run all sample checks with live Docker execution:
```powershell
go run ./cmd/test-samples -run-docker
```

Any `.py`, `.c`, `.cpp`, `.cc`, `.cu`, `.json`, or `.txt` file added under `samples\` is automatically picked up by `/api/samples`.

---

## 10. Desktop Workstation GUI Operation

### 10.1 Launching
```powershell
.\run-gui.bat
# Or:
.\run-gui.ps1                                # Defaults to -Signaling ws://127.0.0.1:8080/ws
.\run-gui.ps1 -Headless -print-session-token   # Extra args pass directly to unicompute-gui.exe
```
`run-gui.ps1` auto-builds and Authenticode-signs `bin\unicompute-gui.exe` if missing, and forwards extra CLI flags (e.g., `-enable-local-shell`, `-allow-unsolicited-chunks`, `-gpu-ignore-battery`, `-gpu-ignore-user-activity`).

### 10.2 One-Time Auth Bootstrap Flow
- At startup, `unicompute-gui.exe` generates a 32-byte random session token in memory and issues a single-use 30-second bootstrap code:
  `Bootstrap URL:  http://127.0.0.1:23080/auth/bootstrap?code=<hex>`
- Opening that URL sets an `HttpOnly; SameSite=Strict` `uc_session` cookie and redirects (`303 See Other`) to `/`. Replaying the same code returns `401 Unauthorized`.
- All `/api/*` routes enforce loopback `Origin` checks, `uc_session` cookie or `Authorization: Bearer <token>` auth (`?token=` is accepted only on `/api/events` WebSocket upgrades), method allowlists, and `application/json` `Content-Type` on mutating requests.
- Passing `-headless -print-session-token` emits `Session Token:  <hex>` to stdout for automation.
- Non-loopback `-listen` binds are refused unless `-allow-remote-gui` is specified.
- Local GUI `/api/shell/exec` is disabled by default unless `-enable-local-shell` is passed.

### 10.3 Workstation Views
- **Coordinator**: Overview, Network Topology (SVG P2P mesh), CPU Sandbox & Shell, GPU Compute (DXGI/DirectML telemetry, 50 ms watchdog, HIPIFY, simulated ONNX runner), Task Queue, Storage & Blobs.
- **Worker**: Worker Allowlist (`code_allowlist`), Nodes.
- **System**: Logs (`/api/events`), Settings (coordinator URL & auth token), Architecture.

---

## 11. Troubleshooting & Windows Diagnostics
1. **Docker not ready**: start Docker Desktop (WSL2 Linux containers) and check `docker ps`.
2. **Docker image missing (`--pull=never`)**: run `docker pull gcc:14; docker pull python:3.13-slim`.
3. **Smart App Control blocked binary**: re-run `.\build.ps1` (Authenticode-signs `bin\*.exe`) or invoke via `go run ./cmd/...`.
4. **PowerShell `<` redirection or `curl` alias**: pipe with `Get-Content` instead of `<`, and call `curl.exe` explicitly instead of `curl`.
5. **P2P connection timeout**: allow `unicompute-node.exe` through Windows Defender Firewall on Private networks; behind symmetric CGNAT, configure an external TURN server or a coordinator with `-turn -public-ip <IP> -turn-min-port 49152 -turn-max-port 49252`.
6. **Render free-tier cold starts & no UDP TURN**: free instances spin down after 15 minutes of inactivity and cannot proxy UDP TURN traffic.
