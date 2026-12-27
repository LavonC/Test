# UniCompute: Linux Deployment, Operation & Testing Guide

This guide covers prerequisites, static CGO-free compilation, firewall configuration, cluster operation, and verification of **UniCompute** (`Go 1.27`) across Ubuntu 18.04/20.04/22.04/24.04 LTS, Debian 12, Fedora 40/41, and Arch Linux.

---

## Table of Contents
1. [Architecture Overview & Binaries](#1-architecture-overview--binaries)
2. [Prerequisites Installation](#2-prerequisites-installation)
3. [Linux Firewall & Network Setup](#3-linux-firewall--network-setup)
4. [Cloning the Repository](#4-cloning-the-repository)
5. [Compiling Static CGO-Free Binaries (`build_linux.sh`)](#5-compiling-static-cgo-free-binaries-build_linuxsh)
6. [Automated Verification Suite](#6-automated-verification-suite)
7. [Pre-Pulling Docker Sandbox Images](#7-pre-pulling-docker-sandbox-images)
8. [Running a 2-Node Cluster on Linux](#8-running-a-2-node-cluster-on-linux)
9. [CLI Command Reference & Feature Walkthrough](#9-cli-command-reference--feature-walkthrough)
10. [Sample Programs & Security Boundary Tests](#10-sample-programs--security-boundary-tests)
11. [Cross-Platform Interoperability (Linux <-> Windows)](#11-cross-platform-interoperability-linux---windows)
12. [Desktop Workstation GUI Operation on Linux](#12-desktop-workstation-gui-operation-on-linux)
13. [Production Daemonization with Systemd](#13-production-daemonization-with-systemd)
14. [Troubleshooting & Diagnostics](#14-troubleshooting--diagnostics)

---

## 1. Architecture Overview & Binaries

UniCompute follows a 5-objective architecture separating a lightweight WSS control plane (`unicompute-coordinator`) from symmetric DTLS 1.2 WebRTC peers (`unicompute-node`, `unicompute-gui`):

- **O1 — P2P Transport & NAT Traversal (Live)**: `pion/webrtc/v4` + `pion/dtls/v3` + `pion/ice/v4` + `pion/stun/v4` + `pion/turn/v5`, dual-stack STUN, RFC 6598 CGNAT detection, virtual NIC pruning, early trickle-ICE candidate buffering, Ed25519 TOFU signaling with optional `-pinned-keys`, 16 MiB SCTP receive buffer, and embedded TURN (`pkg/relay/turn.go` with `-turn-min-port`/`-turn-max-port`).
- **O2 — Multi-Tier CPU Sandboxing (Tier 2 Live)**: hardened Docker OCI containers (`gcc:14` `512m` for C/C++, `python:3.13-slim` `256m` for Python, `--pull=never`, `--network none`, `--ipc=none`, `--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges:true`, `--pids-limit 64`, `--ulimit fsize=16777216:16777216`, `--user 65534:65534`, `OwnerID`-scoped orphan reaping) and allowlist-gated remote shell with OS process-tree teardown. *(Planned: Tier 1a Wasmtime/WASI, optional isolated Deno/Pyodide, Linux-only gVisor `runsc` (not Docker Desktop on Windows), Win32 AppContainer.)*
- **O3 — GPU Acceleration & Governance (Partial / Simulated)**: `nvidia-smi` / `rocm-smi` / `/sys/class/drm` hardware probing on Linux, 50 ms battery & user-activity watchdog, `nice 19` priority via `syscall.Setpriority` (plus `BuildSystemdRunArgs` helper for cgroups v2 user scopes), static CUDA-to-HIP analyzer & translator (`hipify-clang` + builtin fallback), and **pure-Go simulated ONNX runner (`Simulated: true`)** with SHA-256 checkpoint persistence. *(Planned: native out-of-process ONNX Runtime worker, P2P GPU RPC.)*
- **O4 — Encrypted `RS(6,3)` Storage (Local Live)**: content-addressed disk vault (`pkg/blobstore`) with SHA-256 scrub, `reservedBytes` quota enforcement, startup `tmp/` sweep, and fail-closed unsolicited chunk pushes (`-allow-unsolicited-chunks` default `false`, capped at 64 MiB/peer). *(Planned: FastCDC + client-side AES-256-GCM with cross-user MLE disabled, `RS(6,3)` dispersal, Startup Safemode, key-free lazy repair.)*
- **O5 — Locality Scheduling, Verification & DAGs (UI / Telemetry Live)**: offline light-mode Desktop Workstation GUI (zero external CDNs), per-peer path telemetry (`pkg/instrumentation`), and manual dispatch. *(Planned: Delay Scheduling, Pending Queue, LATE speculation, Ed25519 + Sarmenta spot-checks, P2P ObjectRef DAGs.)*

Compiled static CGO-free ELF executables produced by `./build_linux.sh` in `bin/`:

| Binary | Description |
|---|---|
| `bin/unicompute-node` | Contributor peer node daemon & interactive CLI. |
| `bin/unicompute-coordinator` | Headless WSS signaling hub & embedded TURN coordinator (`-turn-min-port`/`-turn-max-port`). |
| `bin/unicompute-gui` | Desktop Workstation GUI daemon with embedded zero-CDN frontend and one-time `/auth/bootstrap?code=...` cookie auth. |
| `bin/verify-obj3` | Objective 3 GPU probe, HIPIFY, sandbox, watchdog & simulated ONNX verifier. |
| `bin/test-samples` | Standalone HIPIFY, checkpoint, wire-protocol & `-run-docker` sample verification runner. |

*(Legacy `cmd/unicompute-relay` has been removed; NAT traversal relies on Pion ICE and embedded/external TURN.)*

---

## 2. Prerequisites Installation

Requirements: 64-bit x86_64 or ARM64 Linux, kernel 5.15+ recommended (cgroup v2), at least 4 GB RAM and 15 GB disk.

### 2.1 Ubuntu 22.04 / 24.04 LTS & Debian 12
```bash
sudo apt update && sudo apt upgrade -y
sudo apt install -y git curl build-essential ca-certificates gnupg lsb-release docker.io docker-compose-plugin
```

#### Install Go 1.27 (`1.27.5`)
```bash
GO_VERSION="1.27.5"
ARCH="$(dpkg --print-architecture)"
curl -fsSLO "https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz"
sudo rm -rf /usr/local/go
sudo tar -C /usr/local -xzf "go${GO_VERSION}.linux-${ARCH}.tar.gz"
rm "go${GO_VERSION}.linux-${ARCH}.tar.gz"

if ! grep -q "/usr/local/go/bin" ~/.bashrc; then
    echo 'export PATH=$PATH:/usr/local/go/bin' >> ~/.bashrc
fi
source ~/.bashrc
go version   # Expected: go version go1.27.5 linux/amd64 (or arm64)
```

### 2.1a Ubuntu 18.04 LTS Notes
Ubuntu 18.04 requires these fixes before running Go 1.27 and modern OCI images (`gcc:14`, `python:3.13-slim`):
1. Point `/etc/apt/sources.list` to `old-releases.ubuntu.com` and enable `bionic-backports`.
2. Refresh `ca-certificates` and disable expired `DST_Root_CA_X3.crt` before TLS/WSS handshakes.
3. Install backported `libseccomp2` (>= 2.4.4) from `bionic-backports` so `clone3` works in containers, then restart `containerd` and `docker`.
4. Enable `cgroup_enable=memory swapaccount=1` via `/etc/default/grub.d/99-swapaccounting.cfg`, run `sudo update-grub`, and reboot.
5. Install Go `1.27.5` from the official tarball above (do not use `apt`'s Go).

### 2.1b Ubuntu 20.04 LTS Notes
1. Update `libseccomp2` (>= 2.5.1) from `focal-updates` and restart `containerd` and `docker`.
2. Check `docker info 2>/dev/null | grep -i swap`; if missing, enable `cgroup_enable=memory swapaccount=1`, run `sudo update-grub`, and reboot.
3. Install Go `1.27.5` from the official tarball above.

### 2.2 Fedora 40 / 41 & RHEL 9
```bash
sudo dnf install -y git curl gcc gcc-c++ make moby-engine docker-compose-plugin
# Install Go 1.27.5 via the official tarball from https://go.dev/dl/ if distro Go < 1.27
```

### 2.3 Arch Linux
```bash
sudo pacman -Syu --noconfirm git curl base-devel go docker
```

### 2.4 Docker User Group & Service Activation
```bash
sudo systemctl enable --now docker
sudo usermod -aG docker "$USER"
newgrp docker
docker run --rm hello-world
```

### 2.5 GPU Drivers & Monitoring Permissions
- **NVIDIA (CUDA)**: Install proprietary driver (e.g. `sudo apt install -y nvidia-driver-550`) and verify `nvidia-smi`.
- **AMD (ROCm / DRM)**: Install `hip-runtime-amd` / `rocm-smi` (if unavailable, Linux probing falls back to `/sys/class/drm/card*/device/mem_info_vram_*` for vendor `0x1002`).
- **Permissions**:
  ```bash
  sudo usermod -aG video,render "$USER"
  ```

### 2.6 Browser Runtime for Desktop GUI
Install Chromium or Chrome (`chromium-browser`, `chromium`, `google-chrome`, or `microsoft-edge`); `./run-gui.sh` falls back to `xdg-open` if none is found.

---

## 3. Linux Firewall & Network Setup

### 3.1 UFW (Ubuntu / Debian)
```bash
sudo ufw default allow outgoing
sudo ufw allow 8080/tcp comment "UniCompute Coordinator WebSocket"
sudo ufw allow 3478/udp comment "UniCompute Embedded TURN"
sudo ufw allow 49152:49252/udp comment "UniCompute TURN Relay Range"
sudo ufw reload
```

### 3.2 firewalld (Fedora / RHEL)
```bash
sudo firewall-cmd --permanent --add-port=8080/tcp
sudo firewall-cmd --permanent --add-port=3478/udp
sudo firewall-cmd --permanent --add-port=49152-49252/udp
sudo firewall-cmd --reload
```

### 3.3 Kernel Forwarding & Virtual Interface Filtering
Ensure IPv4 forwarding is enabled for Docker bridges (`sudo sysctl -w net.ipv4.ip_forward=1`). `pkg/nat` automatically filters virtual adapters (`docker0`, `br-*`, `veth*`, `tailscale0`, `tun*`, `tap*`) out of WebRTC ICE candidates.

---

## 4. Cloning the Repository
```bash
git clone https://github.com/unicompute/obj1.git UniComputeOBJ1
cd UniComputeOBJ1
go version   # Requires Go 1.27.5 (matching go.mod)
```

---

## 5. Compiling Static CGO-Free Binaries (`build_linux.sh`)
```bash
chmod +x build_linux.sh
./build_linux.sh
ls -lh bin/
file bin/unicompute-gui
```

This builds `bin/unicompute-node`, `bin/unicompute-coordinator`, `bin/verify-obj3`, `bin/test-samples`, and `bin/unicompute-gui` with `CGO_ENABLED=0 -ldflags="-s -w"`.

---

## 6. Automated Verification Suite
```bash
go vet ./...
go test -race -count=1 ./...
go run ./cmd/test-samples                 # HIPIFY, checkpoint & wire-protocol checks
go run ./cmd/test-samples -run-docker     # Live Docker assertions across all 8 code samples
go run ./cmd/verify-obj3                  # GPU probe, HIPIFY, sandbox, watchdog & simulated ONNX
python3 -m unittest test_pack.py
node --check cmd/unicompute-gui/web/js/app.js
```

If PowerShell Core (`pwsh`) is installed, `pwsh -File ./test_all.ps1` runs the multi-phase scorecard (Windows-specific Authenticode signing and Win32 tests apply on Windows).

---

## 7. Pre-Pulling Docker Sandbox Images
Worker containers run with **`--pull=never`**, so images must be pre-pulled before submitting jobs:
```bash
docker pull gcc:14
docker pull python:3.13-slim
docker images | grep -E "gcc|python"
```

---

## 8. Running a 2-Node Cluster on Linux

### Coordinator Flags & Auth
`unicompute-coordinator` is a headless WSS signaling hub and optional embedded TURN server. Non-development deployments require `-auth-token` / `UNICOMPUTE_AUTH_TOKEN` (pass `-insecure-no-auth` only for local offline testing). Key flags:
- `-listen` (default `0.0.0.0:8080`, or `:$PORT`)
- `-turn` (enable embedded TURN), `-turn-port` (`3478`), `-turn-min-port` (`49152`), `-turn-max-port` (`49252`), `-public-ip`, `-realm`, `-turn-url`
- `-pinned-keys` (optional JSON path to persist Ed25519 TOFU node keys)

Verify coordinator health:
```bash
curl -s http://127.0.0.1:8080/health
curl -s -H "Authorization: Bearer <token>" http://127.0.0.1:8080/api/nodes
```

### Option A: Public Coordinator (e.g. Render)
*Note:* Render's free tier sleeps after 15 minutes of inactivity and does **not** route UDP packets, so embedded TURN must remain disabled (`UNICOMPUTE_TURN=false`).

Terminal 1 (Worker Node B):
```bash
./bin/unicompute-node \
  -id node-B \
  -signaling wss://unicompute-coordinator.onrender.com/ws \
  -auth-token "$UNICOMPUTE_AUTH_TOKEN" \
  -enable-code-execution \
  -code-allowlist node-A \
  -code-timeout 15 \
  -enable-remote-shell \
  -shell-allowlist node-A
```

Terminal 2 (Client Node A):
```bash
./bin/unicompute-node \
  -id node-A \
  -signaling wss://unicompute-coordinator.onrender.com/ws \
  -auth-token "$UNICOMPUTE_AUTH_TOKEN"
```

### Option B: Local Coordinator
Terminal 0:
```bash
./bin/unicompute-coordinator -listen 127.0.0.1:8080 -insecure-no-auth
```
Terminal 1 & 2: run the same `unicompute-node` commands pointing at `-signaling ws://127.0.0.1:8080/ws` (add `-auth-token <secret>` if the coordinator is configured with one).

*(Note: Unsolicited peer chunk pushes are rejected by default. Pass `-allow-unsolicited-chunks` only if you want connected peers to push chunks into local storage, capped at 64 MiB/peer.)*

---

## 9. CLI Command Reference & Feature Walkthrough

### 9.1 WebRTC P2P Signaling & Path Telemetry
```text
> peers
> connect node-B
> ping node-B
> stream node-B Hello from Linux Client Node A!
> metrics
> nat
```

### 9.2 Content-Addressed Storage (CAS) Vault
```text
> put samples/python/input.txt
> list
> stat <blobID>
> transfer node-B <blobID>   # Requires -allow-unsolicited-chunks on node-B
> fetch node-B <blobID>      # Allowed when -allow-blob-fetch=true with empty -blob-allowlist; when -blob-allowlist is set, restricted exclusively to listed peers
> get <blobID> ./downloaded_input.txt
> scrub
> del <blobID>
```

### 9.3 Remote Terminal Execution (`exec`)
Requires `-enable-remote-shell -shell-allowlist <peerIDs>` on the worker (disabled by default):
```text
> exec node-B uname -a
> exec node-B df -h
> exec all uptime
```

### 9.4 Air-Gapped Docker Sandbox Code Execution (`run`)
Code jobs execute in short-lived Linux containers with:
- `--pull=never` (pre-pulled images only)
- `--network none` and `--ipc=none`
- `--memory 512m --memory-swap 512m` for **`c` / `cpp`** (`gcc:14`); `--memory 256m --memory-swap 256m` for **`python`** (`python:3.13-slim`)
- `--cpus 1.0`, `--pids-limit 64`, `--ulimit fsize=16777216:16777216`
- `--cap-drop ALL`, `--security-opt no-new-privileges:true`, `--user 65534:65534`
- `--read-only` rootfs with `--tmpfs /tmp:rw,noexec,nosuid,nodev,size=64m` (`exec` enabled only for C/C++)
- `OwnerID`-scoped labels and orphan reaping on startup/shutdown
- Bounds: source ≤ 12 KiB, stdin ≤ 4 KiB, stdout/stderr ≤ 3 KiB each, wire frame ≤ 48 KiB, timeout 1–30s

### 9.5 Objective 3: GPU Acceleration & Resource Governance
```bash
./bin/unicompute-node \
  -id node-A \
  -signaling ws://127.0.0.1:8080/ws \
  -enable-gpu \
  -gpu-backend auto \
  -gpu-mem-limit-mb 2048 \
  -gpu-watchdog-poll-ms 50
```

| Flag | Default | Description |
|---|---|---|
| `-enable-gpu` | `false` (`true` on GUI) | Enables GPU probing, 50 ms watchdog, and GPU manager governance. |
| `-gpu-backend` | `auto` | Preferred backend (`auto`, `cuda`, `directml`). |
| `-gpu-mem-limit-mb` | `2048` | Memory ceiling passed to `JobObjectSandbox` (`BuildSystemdRunArgs` formats cgroups v2 `MemoryMax`/`CPUWeight`/`TasksMax` args on Linux). |
| `-gpu-watchdog-poll-ms` | `50` | Watchdog polling interval in ms (battery and user-activity polling). |
| `-gpu-ignore-battery` | `false` | Ignore battery state (AC servers / lab nodes). |
| `-gpu-ignore-user-activity` | `false` (`unicompute-gui` only) | Ignore user activity preemption during automated runs. |

**Probing & Sandbox Boundaries on Linux:**
- Hardware probing queries `nvidia-smi` (CSV), then `rocm-smi --showproductname --showmeminfo vram --showtemp --json`, falling back to `/sys/class/drm/card*/device/mem_info_vram_*` (AMD vendor `0x1002`).
- `JobObjectSandbox.AssignProcess(pid)` applies `nice 19` via `syscall.Setpriority` (`EPERM`/`EACCES` logged and skipped); `BuildSystemdRunArgs` is provided as a helper for launching child GPU workers inside `systemd-run --user --scope` cgroups v2 slices.
- `pkg/gpu/onnx` is a **pure-Go simulated runner (`Simulated: true`)** used to test checkpoint serialization, SHA-256 integrity, and watchdog preemption loops without native ONNX Runtime CGO bindings.

Interactive CLI commands:
```text
> gpu
> hipify samples/gpu/portable_vector_add.cu
> gpu-run onnx samples/gpu/test_model.json 10
```

---

## 10. Sample Programs & Security Boundary Tests

All sample sources live directly in `samples/` (not duplicated here so this guide stays in sync with the files under test).

| Sample File | Language / Type | How to Run | Expected Outcome |
|---|---|---|---|
| `samples/python/calc.py` + `samples/python/input.txt` | Python 3 stdin stats | `run node-B python samples/python/calc.py samples/python/input.txt` | `ExitCode == 0`, `Records Processed : 32` |
| `samples/python/matrix_multiply.py` | Python 3 benchmark | `run node-B python samples/python/matrix_multiply.py` | `ExitCode == 0`, matrix checksum output |
| `samples/c/hello.c` | ISO C17 (FNV-1a) | `run node-B c samples/c/hello.c` | `ExitCode == 0`, `Status: C worker execution passed.` |
| `samples/c/system_info.c` | ISO C17 (Murmur3-32) | `run node-B c samples/c/system_info.c` | `ExitCode == 0`, `Status: C worker execution passed.` |
| `samples/cpp/fib.cpp` | C++17 Fibonacci | `run node-B cpp samples/cpp/fib.cpp` | `ExitCode == 0`, Golden Ratio convergence |
| `samples/security/timeout_test.py` | Security (timeout) | `run node-B python samples/security/timeout_test.py` | `TimedOut == true`, `ExitCode != 0` |
| `samples/security/network_leak_test.py` | Security (`--network none`) | `run node-B python samples/security/network_leak_test.py` | `ExitCode == 0`, `AIR-GAP VERIFICATION PASSED` |
| `samples/security/mem_limit_test.py` | Security (`256m` RAM cap) | `run node-B python samples/security/mem_limit_test.py` | `ExitCode == 137` (OOM kill) or `MEMORY CAPPING ENFORCED` |
| `samples/gpu/portable_vector_add.cu` | CUDA (portable) | `hipify samples/gpu/portable_vector_add.cu` | `TRANSLATE_TO_HIP` |
| `samples/gpu/matrix_transpose.cu` | CUDA (shared mem) | `hipify samples/gpu/matrix_transpose.cu` | `TRANSLATE_TO_HIP` |
| `samples/gpu/warp_reduction.cu` | CUDA (warp blocker) | `hipify samples/gpu/warp_reduction.cu` | Blocked, `EXECUTE_NVIDIA_ONLY` |
| `samples/gpu/inline_ptx.cu` | CUDA (PTX blocker) | `hipify samples/gpu/inline_ptx.cu` | Blocked, `REJECT_RECOMMEND_ONNX` |
| `samples/gpu/test_model.json` | JSON model capsule | `go run ./cmd/test-samples` | Parsed JSON & SHA-256 checkpoint verified |

Run the entire sample matrix automatically against live Docker containers:
```bash
go run ./cmd/test-samples -run-docker
```

Any `.py`, `.c`, `.cpp`, `.cc`, `.cu`, `.json`, or `.txt` file placed under `samples/` is automatically discovered by the GUI `/api/samples` endpoint.

---

## 11. Cross-Platform Interoperability (Linux <-> Windows)
- Linux and Windows nodes connect directly over WebRTC DataChannels and run identical Linux OCI containers (`gcc:14`, `python:3.13-slim`).
- Host `exec` uses `/bin/sh` or `/bin/bash` on Linux and PowerShell on Windows.
- The CLI parser handles both POSIX `/` and Windows `\` paths as well as quoted paths with spaces.

---

## 12. Desktop Workstation GUI Operation on Linux

### 12.1 Launching
```bash
chmod +x run-gui.sh
./run-gui.sh
```
Headless server mode:
```bash
./bin/unicompute-gui -headless -port 23080
# Add -print-session-token only for automated testing/scripts
# Add -enable-local-shell to opt into local GUI /api/shell/exec
# Add -allow-unsolicited-chunks to accept unsolicited peer chunk pushes
# Add -listen 0.0.0.0 -allow-remote-gui only on a trusted LAN
```

### 12.2 One-Time Auth Bootstrap Flow
- On startup, `unicompute-gui` generates a 32-byte random session token in memory and issues a single-use 30-second bootstrap code printed as:
  `Bootstrap URL:  http://127.0.0.1:23080/auth/bootstrap?code=<hex>`
- Opening that URL sets an `HttpOnly; SameSite=Strict` `uc_session` cookie and redirects (`303 See Other`) to `/`. Replaying the same code returns `401 Unauthorized`.
- All `/api/*` endpoints enforce loopback `Origin` checks, `uc_session` cookie or `Authorization: Bearer <token>` auth (`?token=` is accepted only for `/api/events` WebSocket upgrades), method allowlists, and `application/json` `Content-Type` on mutating requests.
- Passing `-print-session-token` with `-headless` prints `Session Token:  <hex>` to stdout for automated API testing.

### 12.3 Workstation Views
- **Coordinator**: Overview, Network Topology (SVG P2P mesh), CPU Sandbox & Shell, GPU Compute (hardware telemetry, 50 ms watchdog, HIPIFY, simulated ONNX runner), Task Queue, Storage & Blobs.
- **Worker**: Worker Allowlist (`code_allowlist`), Nodes.
- **System**: Logs (`/api/events`), Settings (coordinator URL & auth token), Architecture.

---

## 13. Production Daemonization with Systemd
Create `/etc/systemd/system/unicompute-node.service`:
```ini
[Unit]
Description=UniCompute Contributor Storage & Compute Node
After=network-online.target docker.service
Wants=network-online.target docker.service

[Service]
Type=simple
User=YOUR_LINUX_USERNAME
WorkingDirectory=/home/YOUR_LINUX_USERNAME
ExecStart=/path/to/UniComputeOBJ1/bin/unicompute-node \
  -id node-linux-worker \
  -signaling wss://unicompute-coordinator.onrender.com/ws \
  -auth-token YOUR_CLUSTER_TOKEN \
  -storage /var/lib/unicompute/storage \
  -quota-gb 50 \
  -enable-code-execution \
  -code-allowlist node-client-1 \
  -code-timeout 30
Restart=always
RestartSec=5
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
```
Enable and follow logs:
```bash
sudo systemctl daemon-reload
sudo systemctl enable --now unicompute-node.service
sudo journalctl -u unicompute-node.service -f
```

---

## 14. Troubleshooting & Diagnostics
1. **Docker permission denied**: run `sudo usermod -aG docker "$USER" && newgrp docker` and verify `docker ps`.
2. **Docker image missing (`--pull=never`)**: run `docker pull gcc:14 && docker pull python:3.13-slim`.
3. **Peer connection timeout**: check UFW/iptables UDP rules; behind symmetric CGNAT, configure an external TURN server via `-turn` or host `unicompute-coordinator` with `-turn -public-ip <IP> -turn-min-port 49152 -turn-max-port 49252` and `UNICOMPUTE_TURN_SECRET`.
4. **Go version error**: install Go `1.27.5` from `https://go.dev/dl/` (matching `go 1.27.5` in `go.mod`).
5. **Render free-tier cold starts & no UDP TURN**: free instances spin down after 15 minutes of inactivity and cannot proxy UDP TURN traffic.
