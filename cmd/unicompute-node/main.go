package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/unicompute/obj1/pkg/codeexec"
	"github.com/unicompute/obj1/pkg/gpu"
	"github.com/unicompute/obj1/pkg/node"
	"github.com/unicompute/obj1/pkg/remoteshell"
	"github.com/unicompute/obj1/pkg/transport"
)

const (
	maxPingPayloadBytes = 64
	maxPingsPerSec      = 2
	pendingPingTTL      = 60 * time.Second
)

type pendingPing struct {
	peerID string
	sentAt time.Time
}

type peerPingRate struct {
	windowStart time.Time
	count       int
}

type pingTracker struct {
	mu           sync.Mutex
	pendingPings map[string]pendingPing
	rateByPeer   map[string]peerPingRate
}

func newPingTracker() *pingTracker {
	return &pingTracker{
		pendingPings: make(map[string]pendingPing),
		rateByPeer:   make(map[string]peerPingRate),
	}
}

func (p *pingTracker) newPing(peerID string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	pingID := hex.EncodeToString(raw[:])
	now := time.Now()
	p.mu.Lock()
	for id, entry := range p.pendingPings {
		if now.Sub(entry.sentAt) > pendingPingTTL {
			delete(p.pendingPings, id)
		}
	}
	p.pendingPings[pingID] = pendingPing{peerID: peerID, sentAt: now}
	p.mu.Unlock()
	return pingID, nil
}

func (p *pingTracker) cancelPing(pingID string) {
	p.mu.Lock()
	delete(p.pendingPings, pingID)
	p.mu.Unlock()
}

func (p *pingTracker) allowIncomingPing(peerID, payload string, now time.Time) bool {
	if len(payload) == 0 || len(payload) > maxPingPayloadBytes {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.rateByPeer) > 256 {
		for k, v := range p.rateByPeer {
			if now.Sub(v.windowStart) >= 5*time.Second {
				delete(p.rateByPeer, k)
			}
		}
	}
	st := p.rateByPeer[peerID]
	if st.windowStart.IsZero() || now.Sub(st.windowStart) >= time.Second {
		p.rateByPeer[peerID] = peerPingRate{windowStart: now, count: 1}
		return true
	}
	if st.count >= maxPingsPerSec {
		return false
	}
	st.count++
	p.rateByPeer[peerID] = st
	return true
}

func (p *pingTracker) completePong(peerID, pingID string) (time.Duration, bool) {
	if len(pingID) == 0 || len(pingID) > maxPingPayloadBytes {
		return 0, false
	}
	p.mu.Lock()
	entry, ok := p.pendingPings[pingID]
	if !ok || entry.peerID != peerID {
		p.mu.Unlock()
		return 0, false
	}
	delete(p.pendingPings, pingID)
	p.mu.Unlock()
	rtt := time.Since(entry.sentAt)
	if rtt > pendingPingTTL {
		return 0, false
	}
	return rtt, true
}

func main() {
	if err := run(); err != nil {
		log.Fatalf("[FATAL] %v", err)
	}
}

func run() error {
	nodeID := flag.String("id", "", "Unique node identifier (default: generated UUID)")
	poolID := flag.String("pool", "default-pool", "Storage pool identifier")
	storageDir := flag.String("storage", "", "Storage directory for chunk blobs (default: ~/.unicompute/storage/<id>)")
	quotaGB := flag.Int64("quota-gb", 10, "Contributed storage quota in GiB")
	signalingURL := flag.String("signaling", "ws://127.0.0.1:8080/ws", "Coordinator signaling WebSocket URL")
	authToken := flag.String("auth-token", os.Getenv("UNICOMPUTE_AUTH_TOKEN"), "Coordinator signaling authentication token")
	enableRemoteShell := flag.Bool("enable-remote-shell", false, "Enable remote shell execution on this node (requires allowlist)")
	shellAllowlist := flag.String("shell-allowlist", "", "Comma-separated peer IDs allowed to execute remote shell commands")
	allowUnsolicitedChunks := flag.Bool("allow-unsolicited-chunks", false, "Allow peers to push unsolicited chunks to local storage (capped at 64 MiB/peer)")
	allowBlobFetch := flag.Bool("allow-blob-fetch", true, "Allow connected peers to fetch blobs from this node")
	blobAllowlist := flag.String("blob-allowlist", "", "Comma-separated peer IDs allowed to fetch blobs when -allow-blob-fetch is false")
	stunServer := flag.String("stun", "stun.l.google.com:19302", "STUN server address (comma-separated for multiple)")
	stunServer6 := flag.String("stun6", "stun.l.google.com:19302", "IPv6 STUN server address (comma-separated for multiple)")
	turnServer := flag.String("turn", "", "TURN server address (e.g., turn:relay.example.com:3478, comma-separated for multiple)")
	turnUser := flag.String("turn-user", "", "TURN server username")
	turnCred := flag.String("turn-cred", "", "TURN server credential / password")
	enableCodeExecution := flag.Bool("enable-code-execution", false, "Enable Docker sandbox code execution on this worker")
	codeAllowlist := flag.String("code-allowlist", "", "Comma-separated node IDs allowed to submit code jobs")
	codeTimeout := flag.Int("code-timeout", 10, "Code job timeout in seconds (1-30)")
	enableGPU := flag.Bool("enable-gpu", false, "Enable Objective 3 GPU acceleration and resource governance")
	gpuBackend := flag.String("gpu-backend", "auto", "Preferred GPU compute backend: auto, directml, cuda")
	gpuMemLimitMB := flag.Int("gpu-mem-limit-mb", 2048, "GPU process memory ceiling in MB")
	gpuWatchdogPollMS := flag.Int("gpu-watchdog-poll-ms", 50, "Watchdog polling frequency in ms (default: 50)")
	gpuIgnoreBattery := flag.Bool("gpu-ignore-battery", false, "Ignore battery state (for testing or plugged-in lab machines)")

	flag.Parse()
	if *codeTimeout < 1 || *codeTimeout > codeexec.MaxTimeoutSeconds {
		return fmt.Errorf("-code-timeout must be between 1 and %d seconds", codeexec.MaxTimeoutSeconds)
	}

	if *enableRemoteShell && strings.TrimSpace(*shellAllowlist) == "" {
		return errors.New("-enable-remote-shell is true but -shell-allowlist is empty; remote shell startup refused for security")
	}

	var shellList []string
	if *shellAllowlist != "" {
		for s := range strings.SplitSeq(*shellAllowlist, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				shellList = append(shellList, s)
			}
		}
	}

	if *nodeID == "" {
		*nodeID = "node-" + uuid.New().String()[:8]
	}

	if *storageDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		*storageDir = filepath.Join(home, ".unicompute", "storage", *nodeID)
	}

	var stunListV4 []string
	if *stunServer != "" {
		for s := range strings.SplitSeq(*stunServer, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				stunListV4 = append(stunListV4, s)
			}
		}
	}

	var stunListV6 []string
	if *stunServer6 != "" {
		for s := range strings.SplitSeq(*stunServer6, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				stunListV6 = append(stunListV6, s)
			}
		}
	}

	var turnConfigs []transport.TURNServerConfig
	if *turnServer != "" {
		for s := range strings.SplitSeq(*turnServer, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				turnConfigs = append(turnConfigs, transport.TURNServerConfig{
					URL:        s,
					Username:   *turnUser,
					Credential: *turnCred,
				})
			}
		}
	}

	fmt.Println("===================================================================")
	fmt.Println(" UniCompute Objective 1: Peer-to-Peer Storage Substrate")
	fmt.Printf(" Node ID:        %s\n", *nodeID)
	fmt.Printf(" Pool ID:        %s\n", *poolID)
	fmt.Printf(" Storage Quota:  %d GiB\n", *quotaGB)
	fmt.Printf(" Storage Path:   %s\n", *storageDir)
	fmt.Printf(" Signaling URL:  %s\n", *signalingURL)
	if len(stunListV4) > 0 {
		fmt.Printf(" STUN Server(s): %s\n", strings.Join(stunListV4, ", "))
	}
	if len(stunListV6) > 0 {
		fmt.Printf(" STUN IPv6:      %s\n", strings.Join(stunListV6, ", "))
	}
	if len(turnConfigs) > 0 {
		fmt.Printf(" TURN Server(s): %s\n", *turnServer)
	}
	fmt.Println("===================================================================")

	var blobAllow []string
	if *blobAllowlist != "" {
		for s := range strings.SplitSeq(*blobAllowlist, ",") {
			if s = strings.TrimSpace(s); s != "" {
				blobAllow = append(blobAllow, s)
			}
		}
	}

	quotaBytes := *quotaGB * 1024 * 1024 * 1024
	n, err := node.NewNode(node.NodeConfig{
		NodeID:                          *nodeID,
		PoolID:                          *poolID,
		StorageDir:                      *storageDir,
		StorageQuota:                    quotaBytes,
		SignalingURL:                    *signalingURL,
		AuthToken:                       *authToken,
		STUNServersV4:                   stunListV4,
		STUNServersV6:                   stunListV6,
		TURNServers:                     turnConfigs,
		EnableRemoteShell:               *enableRemoteShell,
		ShellAllowlist:                  shellList,
		AllowUnsolicitedChunks:          *allowUnsolicitedChunks,
		MaxUnsolicitedChunkBytesPerPeer: node.DefaultMaxUnsolicitedChunkBytesPerPeer,
		AllowPublicBlobFetch:            *allowBlobFetch,
		BlobFetchAllowlist:              blobAllow,
	})
	if err != nil {
		return fmt.Errorf("failed to initialize node: %w", err)
	}
	reapOnShutdown := false
	defer func() {
		n.Close()
		if reapOnShutdown {
			cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancelCleanup()
			if reapErr := codeexec.ReapOrphanedContainers(cleanupCtx, *nodeID); reapErr != nil {
				log.Printf("[WARN] Failed to reap orphaned codeexec containers on shutdown: %v", reapErr)
			}
		}
	}()
	n.SetOnGPUPreempt(func(jobID, reason string) {
		fmt.Printf("\n[GPU] Job %s preempted: %s\n> ", jobID, reason)
	})
	if *enableCodeExecution {
		var allowedPeers []string
		for peerID := range strings.SplitSeq(*codeAllowlist, ",") {
			if peerID = strings.TrimSpace(peerID); peerID != "" {
				allowedPeers = append(allowedPeers, peerID)
			}
		}
		if len(allowedPeers) == 0 {
			return errors.New("-enable-code-execution requires -code-allowlist with one or more trusted peer IDs")
		}
		dockerCtx, cancelDocker := context.WithTimeout(context.Background(), 5*time.Second)
		dockerErr := codeexec.CheckDocker(dockerCtx)
		cancelDocker()
		if dockerErr != nil {
			return fmt.Errorf("code execution requested but Docker is unavailable: %w", dockerErr)
		}
		reapCtx, cancelReap := context.WithTimeout(context.Background(), 10*time.Second)
		if reapErr := codeexec.ReapOrphanedContainers(reapCtx, *nodeID); reapErr != nil {
			log.Printf("[WARN] Failed to reap orphaned codeexec containers: %v", reapErr)
		}
		cancelReap()
		reapOnShutdown = true
		n.SetCodeExecutor(codeexec.NewDockerExecutor(codeexec.Config{
			DefaultTimeout: time.Duration(*codeTimeout) * time.Second,
			MaxTimeout:     time.Duration(codeexec.MaxTimeoutSeconds) * time.Second,
			MaxConcurrent:  2,
			OwnerID:        *nodeID,
		}), allowedPeers...)
		log.Printf("[CODEEXEC] Docker sandbox enabled; allowed submitting peers: %s", strings.Join(allowedPeers, ", "))
	}
	if *enableGPU {
		prefBackend := gpu.BackendDirectML
		switch strings.ToLower(*gpuBackend) {
		case "cuda":
			prefBackend = gpu.BackendCUDA
		case "directml":
			prefBackend = gpu.BackendDirectML
		default:
			prefBackend = ""
		}
		gpuCfg := gpu.ManagerConfig{
			StorageDir:          filepath.Join(*storageDir, "gpu"),
			MaxMemoryBytes:      uint64(*gpuMemLimitMB) * 1024 * 1024,
			PreferredBackend:    prefBackend,
			WatchdogInterval:    time.Duration(*gpuWatchdogPollMS) * time.Millisecond,
			UserActiveThreshold: 1000 * time.Millisecond,
			ResumeGracePeriod:   30 * time.Second,
			IgnoreBattery:       *gpuIgnoreBattery,
		}
		if err := n.EnableGPU(gpuCfg); err != nil {
			log.Printf("[WARN] Failed to enable GPU subsystem: %v\n", err)
		} else {
			prof, _ := n.GPUProfile()
			log.Printf("[GPU] Objective 3 enabled: %s (%s, %d MB VRAM, DirectML=%v, CUDA=%v)",
				prof.DeviceName, prof.Vendor, prof.TotalVRAMBytes/(1024*1024), prof.DirectMLSupported, prof.CUDASupported)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	log.Println("[INFO] Starting node and classifying network topology...")
	if err := n.Start(ctx); err != nil {
		log.Printf("[WARN] Node startup note: %v (running in offline/direct mode)\n", err)
	}

	// Print NAT & Network diagnostics
	natRep := n.NATReport()
	if natRep != nil {
		fmt.Println("\n--- Network Diagnostics ---")
		fmt.Printf(" NAT Classification: %s\n", natRep.NATType)
		fmt.Printf(" Behind CGNAT:        %v (RFC 6598 100.64.0.0/10)\n", natRep.IsBehindCGNAT)
		fmt.Printf(" IPv4 Available:      %v (Public: %s)\n", natRep.IPv4Supported, natRep.PublicIPv4)
		fmt.Printf(" IPv6 Available:      %v (Public: %s)\n", natRep.IPv6Supported, natRep.PublicIPv6)
		fmt.Printf(" Hole-Punch Feasible: %v\n", natRep.HolePunchFeasible)
		fmt.Printf(" Requires Relay:      %v\n", natRep.RequiresRelay)
		if len(natRep.FilteredInterfaces) > 0 {
			fmt.Printf(" Pruned Virtual Adapters: %v\n", natRep.FilteredInterfaces)
		}
		fmt.Println("---------------------------")
	}

	// Event hooks
	pings := newPingTracker()

	n.SetOnChunkReceived(func(peerID, chunkID string, size int64) {
		fmt.Printf("\n[EVENT] Chunk %s (%d bytes) received from peer %s and stored\n> ", chunkID, size, peerID)
	})

	n.SetOnStreamMessage(func(peerID string, data []byte) {
		msgStr := string(data)
		if pingID, ok := strings.CutPrefix(msgStr, "__PING__:"); ok {
			if !pings.allowIncomingPing(peerID, pingID, time.Now()) {
				return
			}
			_ = n.SendStream(peerID, []byte("__PONG__:"+pingID))
			return
		}
		if pingID, ok := strings.CutPrefix(msgStr, "__PONG__:"); ok {
			rtt, valid := pings.completePong(peerID, pingID)
			if !valid {
				return
			}
			n.RecordPeerRTT(peerID, rtt)
			fmt.Printf("\n[PONG] Reply from %s: RTT=%.2fms\n> ", peerID, float64(rtt)/float64(time.Millisecond))
			return
		}
		fmt.Printf("\n[STREAM] Message from %s: %s\n> ", peerID, msgStr)
	})

	n.SetOnPeerConnected(func(peerID string) {
		fmt.Printf("\n[EVENT] Peer %s connected via WebRTC DataChannel\n", peerID)
		if m, ok := n.GetPathMetrics(peerID); ok {
			fmt.Printf("[METRICS] Peer %s path: direct=%v, pair=%s, local=%s, remote=%s\n> ",
				peerID, m.IsDirect, m.PairType, m.LocalCandidate, m.RemoteCandidate)
		} else {
			fmt.Print("> ")
		}
	})

	n.SetOnFleetPeerJoined(func(peerID string) {
		fmt.Printf("\n[FLEET] Peer '%s' joined the fleet! (Type 'connect %s' to establish P2P link)\n> ", peerID, peerID)
	})

	n.SetOnFleetPeerLeft(func(peerID string) {
		fmt.Printf("\n[FLEET] Peer '%s' disconnected from the fleet.\n> ", peerID)
	})

	// Initial fleet discovery
	fleetNodes, _ := n.GetFleetNodes(context.Background())
	if len(fleetNodes) > 0 {
		fmt.Printf("[FLEET] %d other peer(s) currently online: %v\n", len(fleetNodes), fleetNodes)
	} else {
		fmt.Println("[FLEET] Connected to coordinator. Waiting for other laptops to connect...")
	}

	// Periodic telemetry reporting
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	go func() {
		for {
			select {
			case <-ticker.C:
				usage := n.StorageUsage()
				var pct float64
				if usage.QuotaBytes > 0 {
					pct = (float64(usage.UsedBytes) / float64(usage.QuotaBytes)) * 100
				}
				log.Printf("[STATUS] Storage: %d / %d MB used (%.1f%%) | Blobs: %d\n",
					usage.UsedBytes/(1024*1024), usage.QuotaBytes/(1024*1024), pct, usage.BlobCount)
			case <-ctx.Done():
				return
			}
		}
	}()

	// Interactive Console Loop
	fmt.Println("\nInteractive Mode Active!")
	fmt.Println("Type 'help' to see commands, or Ctrl+C to exit.")
	fmt.Print("> ")

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				fmt.Print("> ")
				continue
			}
			cmdHead, _, headErr := splitCommandAndRemainder(line, 1)
			if headErr != nil {
				fmt.Printf("Invalid command syntax: %v\n> ", headErr)
				continue
			}
			if len(cmdHead) == 0 {
				fmt.Print("> ")
				continue
			}
			cmd := strings.ToLower(cmdHead[0])

			var parts []string
			var remainder string
			if cmd == "exec" || cmd == "shell" || cmd == "stream" {
				var parseErr error
				parts, remainder, parseErr = splitCommandAndRemainder(line, 2)
				if parseErr != nil {
					fmt.Printf("Invalid command syntax: %v\n> ", parseErr)
					continue
				}
			} else {
				var parseErr error
				parts, parseErr = splitConsoleArgs(line)
				if parseErr != nil {
					fmt.Printf("Invalid command syntax: %v\n> ", parseErr)
					continue
				}
			}

			switch cmd {
			case "help":
				fmt.Println("Available Commands:")
				fmt.Println("  peers, users, nodes            - List all online fleet nodes & active P2P links")
				fmt.Println("  connect <peerID>               - Establish P2P WebRTC link with a peer")
				fmt.Println("  disconnect <peerID>            - Disconnect active P2P link with a peer")
				fmt.Println("  ping <peerID>                  - Ping a connected peer over SCTP stream channel")
				fmt.Println("  stream <peerID> <message>      - Send live stream message/log to a peer")
				fmt.Println("  put <filePath>                 - Store a local file into the disk vault")
				fmt.Println("  get <blobID> [destFile]        - Retrieve and view/export a stored blob")
				fmt.Println("  transfer <peerID> <blobID>     - Transfer a blob to peer over WebRTC")
				fmt.Println("  fetch <peerID> <blobID> [sz]   - Fetch a blob from peer over WebRTC")
				fmt.Println("  list, ls                       - List all stored blobs in the local vault")
				fmt.Println("  stat <blobID>                  - Show metadata for a stored blob")
				fmt.Println("  del <blobID>                   - Delete a stored blob from vault")
				fmt.Println("  scrub                          - Scrub blob store for bitrot")
				fmt.Println("  status, info                   - Display full local node and network status")
				fmt.Println("  metrics                        - Display live path metrics")
				fmt.Println("  nat                            - Show local NAT diagnostics")
				fmt.Println("  exec <peerID|all> <command...> - Execute shell command on connected remote PC(s)")
				fmt.Println("  shell <peerID|all> <cmd...>    - Alias for remote command execution")
				fmt.Println("  run <peerID> <c|cpp|python> <source-file> [stdin-file] - Run source code in a Docker sandbox")
				fmt.Println("  gpu                            - Display GPU hardware profile & watchdog state")
				fmt.Println("  gpu-run <c|cpp|onnx> <file>    - Run local simulated GPU workload (ONNX runner / CUDA pre-flight)")
				fmt.Println("  hipify <cuda-source-file>      - Analyze CUDA C++ source for AMD compatibility & translate")
				fmt.Println("  quit, exit                     - Terminate the node")
			case "peers", "users", "nodes":
				fleetList, err := n.GetFleetNodes(context.Background())
				connectedPeers := n.GetConnectedPeers()

				connectedMap := make(map[string]bool)
				for _, p := range connectedPeers {
					connectedMap[p] = true
				}

				fmt.Println("\n=================== UniCompute Network Status ===================")
				fmt.Printf(" Local Node ID:  %s\n", *nodeID)
				fmt.Printf(" Signaling URL:  %s\n", *signalingURL)
				fmt.Println("-----------------------------------------------------------------")

				fmt.Printf(" Available Fleet Nodes (%d online):\n", len(fleetList))
				if len(fleetList) == 0 {
					fmt.Println("   (No other nodes currently registered with coordinator)")
				} else {
					for _, fn := range fleetList {
						if connectedMap[fn] {
							fmt.Printf("   [*] %s (Connected P2P)\n", fn)
						} else {
							fmt.Printf("   [*] %s (Online on coordinator - type 'connect %s')\n", fn, fn)
						}
					}
				}

				fmt.Println("-----------------------------------------------------------------")
				fmt.Printf(" Active P2P DataChannels (%d connected):\n", len(connectedPeers))
				if len(connectedPeers) == 0 {
					fmt.Println("   (No active P2P links. Connect using 'connect <peerID>')")
				} else {
					for i, p := range connectedPeers {
						pathStr := "P2P DataChannel"
						if m, ok := n.GetPathMetrics(p); ok {
							pathStr = fmt.Sprintf("direct=%v | pair=%s | local=%s | remote=%s",
								m.IsDirect, m.PairType, m.LocalCandidate, m.RemoteCandidate)
						}
						fmt.Printf("   [%d] %s [%s]\n", i+1, p, pathStr)
					}
				}
				if err != nil {
					fmt.Printf(" [NOTE] Coordinator query note: %v\n", err)
				}
				fmt.Println("=================================================================")
			case "disconnect":
				if len(parts) < 2 {
					fmt.Println("Usage: disconnect <peerID>")
					break
				}
				peerID := parts[1]
				if err := n.DisconnectPeer(peerID); err != nil {
					fmt.Printf("Disconnect failed: %v\n", err)
				} else {
					fmt.Printf("Disconnected P2P link with %s.\n", peerID)
				}
			case "ping":
				if len(parts) < 2 {
					fmt.Println("Usage: ping <peerID>")
					break
				}
				peerID := parts[1]
				pingID, pingErr := pings.newPing(peerID)
				if pingErr != nil {
					fmt.Printf("Ping failed: %v\n", pingErr)
					break
				}
				if err := n.SendStream(peerID, []byte("__PING__:"+pingID)); err != nil {
					pings.cancelPing(pingID)
					fmt.Printf("Ping failed: %v (are you connected? type 'connect %s')\n", err, peerID)
				} else {
					fmt.Printf("Ping sent to %s...\n", peerID)
				}
			case "status", "info":
				usage := n.StorageUsage()
				connectedPeers := n.GetConnectedPeers()
				rep := n.NATReport()

				fmt.Println("\n==================== Local Node Diagnostics ====================")
				fmt.Printf(" Node ID:        %s\n", *nodeID)
				fmt.Printf(" Storage Path:   %s\n", *storageDir)
				var pct float64
				if usage.QuotaBytes > 0 {
					pct = (float64(usage.UsedBytes) / float64(usage.QuotaBytes)) * 100
				}
				fmt.Printf(" Storage Quota:  %d MB total | %d MB used (%.1f%%) | %d Blobs\n",
					usage.QuotaBytes/(1024*1024), usage.UsedBytes/(1024*1024), pct, usage.BlobCount)
				fmt.Printf(" Signaling Hub:  %s\n", *signalingURL)
				fmt.Printf(" Connected P2P:  %d peer(s) %v\n", len(connectedPeers), connectedPeers)
				if rep != nil {
					fmt.Printf(" NAT Type:       %s (CGNAT: %v, HolePunch: %v)\n",
						rep.NATType, rep.IsBehindCGNAT, rep.HolePunchFeasible)
				}
				fmt.Println("================================================================")
			case "get":
				if len(parts) < 2 {
					fmt.Println("Usage: get <blobID> [destinationPath]")
					break
				}
				dest := ""
				if len(parts) >= 3 {
					dest = parts[2]
				}
				handleGetBlob(n, parts[1], dest)
			case "fetch":
				if len(parts) < 3 {
					fmt.Println("Usage: fetch <peerID> <blobID> [expectedSize]")
					break
				}
				peerID, blobID := parts[1], parts[2]
				var expectedSize int64
				if len(parts) >= 4 {
					fmt.Sscanf(parts[3], "%d", &expectedSize)
				}
				start := time.Now()
				fetchCtx, cancelFetch := context.WithTimeout(context.Background(), 30*time.Second)
				err := n.FetchChunk(fetchCtx, peerID, blobID, expectedSize)
				cancelFetch()
				if err != nil {
					fmt.Printf("Fetch failed: %v\n", err)
				} else {
					fmt.Printf("Successfully fetched blob %s from %s in %v\n", blobID, peerID, time.Since(start))
				}
			case "put":
				if len(parts) < 2 {
					fmt.Println("Usage: put <filePath>")
					break
				}
				filePath := parts[1]
				f, err := os.Open(filePath)
				if err != nil {
					fmt.Printf("Error opening file: %v\n", err)
					break
				}
				hasher := sha256.New()
				if _, err := io.Copy(hasher, f); err != nil {
					f.Close()
					fmt.Printf("Error hashing file: %v\n", err)
					break
				}
				blobID := hex.EncodeToString(hasher.Sum(nil))
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					f.Close()
					fmt.Printf("Error rewinding file: %v\n", err)
					break
				}
				written, err := n.PutBlob(blobID, f)
				f.Close()
				if err != nil {
					fmt.Printf("PutBlob failed: %v\n", err)
				} else {
					fmt.Printf("Successfully stored blob: %s (%d bytes)\n", blobID, written)
				}
			case "list", "ls":
				blobs, err := n.ListBlobs()
				if err != nil {
					fmt.Printf("Error listing blobs: %v\n", err)
					break
				}
				fmt.Printf("Stored Blobs in Local Vault (%d total):\n", len(blobs))
				if len(blobs) == 0 {
					fmt.Println("  (Storage vault is currently empty. Use 'put <file>' to store blobs)")
				} else {
					for i, b := range blobs {
						sizeKB := float64(b.Size) / 1024.0
						fmt.Printf("  [%d] ID: %s | Size: %d bytes (%.2f KB) | Mod: %s\n",
							i+1, b.ID, b.Size, sizeKB, b.ModTime.Format("2006-01-02 15:04:05"))
					}
				}
			case "stat":
				if len(parts) < 2 {
					fmt.Println("Usage: stat <blobID>")
					break
				}
				info, err := n.StatBlob(parts[1])
				if err != nil {
					fmt.Printf("Stat error: %v\n", err)
				} else {
					fmt.Printf("Blob: %s | Size: %d bytes | Mod: %s | SHA256: %s\n", info.ID, info.Size, info.ModTime.Format(time.RFC3339), info.SHA256)
				}
			case "del", "rm":
				if len(parts) < 2 {
					fmt.Println("Usage: del <blobID>")
					break
				}
				if err := n.DeleteBlob(parts[1]); err != nil {
					fmt.Printf("Delete error: %v\n", err)
				} else {
					fmt.Printf("Blob %s deleted successfully\n", parts[1])
				}
			case "scrub":
				corrupted, err := n.Scrub()
				if err != nil {
					fmt.Printf("Scrub error: %v\n", err)
				} else if len(corrupted) == 0 {
					fmt.Println("Scrub complete: all stored blobs passed cryptographic SHA-256 verification.")
				} else {
					fmt.Printf("WARNING: Found %d corrupt blobs: %v\n", len(corrupted), corrupted)
				}
			case "connect":
				if len(parts) < 2 {
					fmt.Println("Usage: connect <peerID>")
					break
				}
				peerID := parts[1]
				fmt.Printf("Establishing WebRTC P2P link with %s...\n", peerID)
				connCtx, cancelConn := context.WithTimeout(context.Background(), 15*time.Second)
				_, err := n.ConnectPeer(connCtx, peerID)
				cancelConn()
				if err != nil {
					fmt.Printf("Connection to %s failed: %v\n", peerID, err)
				} else {
					fmt.Printf("WebRTC DataChannel connected to %s!\n", peerID)
				}
			case "transfer":
				if len(parts) < 3 {
					fmt.Println("Usage: transfer <peerID> <blobID>")
					break
				}
				peerID, blobID := parts[1], parts[2]
				start := time.Now()
				txCtx, cancelTx := context.WithTimeout(context.Background(), 30*time.Second)
				err := n.TransferChunk(txCtx, peerID, blobID)
				cancelTx()
				if err != nil {
					fmt.Printf("Transfer failed: %v\n", err)
				} else {
					fmt.Printf("Transferred blob %s to %s in %v\n", blobID, peerID, time.Since(start))
				}
			case "stream":
				if len(parts) < 2 || remainder == "" {
					fmt.Println("Usage: stream <peerID> <message...>")
					break
				}
				peerID := parts[1]
				if err := n.SendStream(peerID, []byte(remainder)); err != nil {
					fmt.Printf("Stream error: %v\n", err)
				} else {
					fmt.Printf("Stream message sent to %s\n", peerID)
				}
			case "metrics":
				stats := n.FleetStats()
				fmt.Printf("Fleet Metrics: Total=%d | Direct=%d | Relayed=%d | Direct%%=%.1f%% | CGNAT%%=%.1f%%\n",
					stats.TotalConnections, stats.DirectConnections, stats.RelayedConnections, stats.DirectConnectionPct, stats.CGNATPrevalencePct)
			case "nat":
				rep := n.NATReport()
				if rep != nil {
					fmt.Printf("NAT: %s | CGNAT: %v | HolePunchFeasible: %v | IPv4: %s | IPv6: %s\n",
						rep.NATType, rep.IsBehindCGNAT, rep.HolePunchFeasible, rep.PublicIPv4, rep.PublicIPv6)
				}
			case "exec", "shell":
				if len(parts) < 2 || remainder == "" {
					fmt.Println("Usage: exec <peerID|all> <command...>")
					fmt.Println("Example: exec node-a1b2 whoami")
					fmt.Println("Example: exec all Get-Process")
					break
				}
				targetPeer := parts[1]
				commandStr := remainder

				if targetPeer == "all" {
					activePeers := n.GetConnectedPeers()
					if len(activePeers) == 0 {
						fmt.Println("[EXEC] No connected remote peers. Establish connection first via 'connect <peerID>'.")
						break
					}
					fmt.Printf("[EXEC] Broadcasting '%s' to %d connected remote peer(s)...\n", commandStr, len(activePeers))
					execCtx, cancelExec := context.WithTimeout(context.Background(), 45*time.Second)
					results := n.ExecuteRemoteCommandAll(execCtx, remoteshell.ShellRequest{
						Command:   commandStr,
						ShellType: remoteshell.ShellAuto,
					})
					cancelExec()

					for pid, res := range results {
						fmt.Println("=================================================================")
						fmt.Printf(" Remote Node: %s | Exit Code: %d | Duration: %d ms\n", pid, res.ExitCode, res.DurationMs)
						if res.Error != "" {
							fmt.Printf(" [!] Error: %s\n", res.Error)
						}
						if res.Stdout != "" {
							fmt.Println(" --- STDOUT ---")
							fmt.Print(res.Stdout)
							if !strings.HasSuffix(res.Stdout, "\n") {
								fmt.Println()
							}
						}
						if res.Stderr != "" {
							fmt.Println(" --- STDERR ---")
							fmt.Print(res.Stderr)
							if !strings.HasSuffix(res.Stderr, "\n") {
								fmt.Println()
							}
						}
						fmt.Println("=================================================================")
					}
				} else {
					fmt.Printf("[EXEC] Executing '%s' on remote PC '%s'...\n", commandStr, targetPeer)
					execCtx, cancelExec := context.WithTimeout(context.Background(), 45*time.Second)
					res, err := n.ExecuteRemoteCommand(execCtx, targetPeer, remoteshell.ShellRequest{
						Command:   commandStr,
						ShellType: remoteshell.ShellAuto,
					})
					cancelExec()

					if err != nil {
						fmt.Printf("[EXEC] Remote execution failed: %v\n", err)
						break
					}

					fmt.Println("=================================================================")
					fmt.Printf(" Remote Node: %s | Exit Code: %d | Duration: %d ms\n", targetPeer, res.ExitCode, res.DurationMs)
					if res.Error != "" {
						fmt.Printf(" [!] Error: %s\n", res.Error)
					}
					if res.Stdout != "" {
						fmt.Println(" --- STDOUT ---")
						fmt.Print(res.Stdout)
						if !strings.HasSuffix(res.Stdout, "\n") {
							fmt.Println()
						}
					}
					if res.Stderr != "" {
						fmt.Println(" --- STDERR ---")
						fmt.Print(res.Stderr)
						if !strings.HasSuffix(res.Stderr, "\n") {
							fmt.Println()
						}
					}
					fmt.Println("=================================================================")
				}
			case "run":
				if len(parts) < 4 || len(parts) > 5 {
					fmt.Println("Usage: run <peerID> <c|cpp|python> <source-file> [stdin-file]")
					fmt.Println(`Example: run node-b python "./hello world.py"`)
					break
				}
				peerID := parts[1]
				language := strings.ToLower(parts[2])
				if language != "c" && language != "cpp" && language != "python" {
					fmt.Println("Supported languages: c, cpp, python")
					break
				}
				fileInfo, statErr := os.Stat(parts[3])
				if statErr != nil {
					fmt.Printf("Cannot access source file: %v\n", statErr)
					break
				}
				if !fileInfo.Mode().IsRegular() || fileInfo.Size() > int64(codeexec.MaxSourceBytes) {
					fmt.Printf("Source file must be a regular file no larger than %d bytes.\n", codeexec.MaxSourceBytes)
					break
				}
				sourceBytes, readErr := os.ReadFile(parts[3])
				if readErr != nil {
					fmt.Printf("Cannot read source file: %v\n", readErr)
					break
				}
				stdin := ""
				if len(parts) == 5 {
					inputInfo, inputStatErr := os.Stat(parts[4])
					if inputStatErr != nil {
						fmt.Printf("Cannot access stdin file: %v\n", inputStatErr)
						break
					}
					if !inputInfo.Mode().IsRegular() || inputInfo.Size() > int64(codeexec.MaxStdinBytes) {
						fmt.Printf("Stdin file must be a regular file no larger than %d bytes.\n", codeexec.MaxStdinBytes)
						break
					}
					inputBytes, inputReadErr := os.ReadFile(parts[4])
					if inputReadErr != nil {
						fmt.Printf("Cannot read stdin file: %v\n", inputReadErr)
						break
					}
					stdin = string(inputBytes)
				}
				req := codeexec.Request{
					JobID: "job-" + uuid.New().String(), Language: language,
					Source: string(sourceBytes), Stdin: stdin, TimeoutSeconds: *codeTimeout,
				}
				fmt.Printf("[RUN] Submitting %s job %s to %s...\n", language, req.JobID, peerID)
				jobStart := time.Now()
				execCtx, cancelExec := context.WithTimeout(context.Background(), time.Duration(*codeTimeout+8)*time.Second)
				resp, execErr := n.ExecuteRemoteCode(execCtx, peerID, req)
				cancelExec()
				if execErr != nil {
					fmt.Printf("[RUN] Job failed: %v\n", execErr)
					break
				}
				fmt.Println("=================================================================")
				fmt.Printf(" Job ID: %s | Worker: %s | Language: %s\n", resp.JobID, peerID, resp.Language)
				if resp.TimedOut {
					fmt.Println(" Status: Timed out")
				} else if resp.ExitCode == 0 && resp.Error == "" {
					fmt.Println(" Status: Completed")
				} else {
					fmt.Println(" Status: Failed")
				}
				if resp.Error != "" {
					fmt.Printf(" Error: %s\n", resp.Error)
				}
				if resp.Stdout != "" {
					fmt.Println(" --- STDOUT ---")
					fmt.Print(resp.Stdout)
					if !strings.HasSuffix(resp.Stdout, "\n") {
						fmt.Println()
					}
				}
				if resp.Stderr != "" {
					fmt.Println(" --- STDERR ---")
					fmt.Print(resp.Stderr)
					if !strings.HasSuffix(resp.Stderr, "\n") {
						fmt.Println()
					}
				}
				if resp.OutputTruncated {
					fmt.Println(" [!] Output was truncated by the worker's output limit.")
				}
				fmt.Printf(" Exit code: %d | Worker execution: %d ms | Round trip: %d ms\n", resp.ExitCode, resp.DurationMs, time.Since(jobStart).Milliseconds())
				fmt.Println("=================================================================")
			case "gpu":
				prof, enabled := n.GPUProfile()
				if !enabled {
					fmt.Println("GPU subsystem is not enabled. Run node with -enable-gpu to activate Objective 3.")
					break
				}
				wdStatus, _ := n.GPUWatchdogStatus()
				fmt.Println("\n======================= Objective 3: GPU Hardware & Governance =======================")
				fmt.Printf(" Device Name:        %s\n", prof.DeviceName)
				fmt.Printf(" Vendor:             %s\n", prof.Vendor)
				fmt.Printf(" Total VRAM:         %d MB (%.2f GB)\n", prof.TotalVRAMBytes/(1024*1024), float64(prof.TotalVRAMBytes)/(1024*1024*1024))
				fmt.Printf(" Available VRAM:     %d MB\n", prof.AvailableVRAMBytes/(1024*1024))
				if prof.DriverVersion != "" {
					fmt.Printf(" Driver Version:     %s\n", prof.DriverVersion)
				}
				if prof.TemperatureC > 0 {
					fmt.Printf(" GPU Temperature:    %.1f °C | Power: %.1f W\n", prof.TemperatureC, prof.PowerUsageW)
				}
				fmt.Printf(" DirectML Support:   %v (Universal DirectX 12 acceleration across AMD/Intel/NVIDIA)\n", prof.DirectMLSupported)
				fmt.Printf(" CUDA Support:       %v\n", prof.CUDASupported)
				fmt.Printf(" Backends Detected:  %v\n", prof.SupportedBackends)
				fmt.Println("--------------------------------- 50 ms Watchdog State ---------------------------------")
				fmt.Printf(" Watchdog Status:    %s\n", wdStatus.State)
				fmt.Printf(" Power Source:       OnBattery=%v (%d%% remaining)\n", wdStatus.OnBattery, wdStatus.BatteryPercent)
				fmt.Printf(" User Activity:      Active=%v (Idle: %v | Sustained Idle: %v)\n",
					wdStatus.UserActive, wdStatus.UserIdleDuration.Round(time.Millisecond), wdStatus.SustainedIdlePeriod.Round(time.Second))
				if wdStatus.LastPauseReason != "" {
					fmt.Printf(" Last Pause Reason:  %s (%v ago)\n", wdStatus.LastPauseReason, time.Since(wdStatus.LastPauseTime).Round(time.Second))
				}
				fmt.Println("=======================================================================================")
			case "hipify":
				if len(parts) < 2 {
					fmt.Println("Usage: hipify <cuda-source-file>")
					fmt.Println("Example: hipify ./samples/cuda/vector_add.cu")
					break
				}
				cudaBytes, err := os.ReadFile(parts[1])
				if err != nil {
					fmt.Printf("Cannot read source file: %v\n", err)
					break
				}
				res := gpu.TranslateCUDAToHIP(string(cudaBytes))
				fmt.Println("\n======================= CUDA -> AMD HIPIFY Portability Analysis =======================")
				fmt.Printf(" Source File:        %s (%d lines)\n", parts[1], res.Report.TotalLines)
				fmt.Printf(" Portable to AMD:    %v\n", res.Report.TargetAMDSupported)
				fmt.Printf(" Suggested Action:   %s\n", res.Report.SuggestedAction)
				if len(res.Report.Issues) > 0 {
					fmt.Printf("\n Detected %d Incompatibility Issue(s):\n", len(res.Report.Issues))
					for idx, iss := range res.Report.Issues {
						fmt.Printf("  [%d] Line %d: [%s] %s\n      Reason: %s\n      Remedy: %s\n",
							idx+1, iss.LineNumber, iss.Severity, iss.Construct, iss.Reason, iss.Remediation)
					}
				}
				if res.Success {
					fmt.Printf("\n[SUCCESS] Kernel successfully translated to portable HIP C++ (%d replacements made).\n", res.ReplacementsMade)
					fmt.Println("--- Translated Code Preview ---")
					lines := strings.Split(res.TranslatedSource, "\n")
					limit := min(len(lines), 15)
					for i := range limit {
						fmt.Println(lines[i])
					}
					if len(lines) > limit {
						fmt.Printf("... (%d lines total)\n", len(lines))
					}
				} else {
					fmt.Printf("\n[BLOCKED] %s\n", res.Error)
				}
				fmt.Println("=======================================================================================")
			case "gpu-run":
				if len(parts) < 3 {
					fmt.Println("Usage: gpu-run <c|cpp|onnx> <source-file> [batches]")
					fmt.Println("Example: gpu-run onnx ./model.onnx 100")
					fmt.Println("Example: gpu-run cpp ./kernel.cu")
					break
				}
				lang := strings.ToLower(parts[1])
				filePath := parts[2]
				totalBatches := 50
				if len(parts) >= 4 {
					fmt.Sscanf(parts[3], "%d", &totalBatches)
				}
				srcBytes, err := os.ReadFile(filePath)
				if err != nil {
					fmt.Printf("Cannot read source file: %v\n", err)
					break
				}
				req := gpu.GPUTaskRequest{
					JobID: "gpu-job-" + uuid.New().String()[:8],
					Manifest: gpu.TaskCapsuleManifest{
						Name:         filepath.Base(filePath),
						TargetTier:   "tier3",
						TaskType:     "training",
						TotalBatches: totalBatches,
					},
					SourceCode:     string(srcBytes),
					TimeoutSeconds: 60,
				}
				if lang == "onnx" {
					req.Manifest.TaskType = "inference"
					req.InputTensors = map[string][]float32{
						"input": {1.0, 2.0, 3.0, 4.0},
					}
				}
				fmt.Printf("[GPU-RUN] Executing %s task %s (local simulated run)...\n", lang, req.JobID)
				execCtx, cancelExec := context.WithTimeout(context.Background(), 60*time.Second)
				resp, execErr := n.ExecuteGPUTask(execCtx, req)
				cancelExec()
				if execErr != nil {
					fmt.Printf("[GPU-RUN] Execution failed: %v\n", execErr)
					break
				}
				fmt.Println("\n============================ Objective 3 GPU Task Result ============================")
				fmt.Printf(" Job ID:          %s\n", resp.JobID)
				fmt.Printf(" Status:          %s\n", resp.Status)
				fmt.Printf(" Execution Time:  %d ms\n", resp.ExecutionMs)
				if resp.PreemptedReason != "" {
					fmt.Printf(" Preempted By:    %s\n", resp.PreemptedReason)
					fmt.Printf(" Checkpoint Saved: %s\n", resp.CheckpointBlob)
				}
				if resp.DiagnosticMessage != "" {
					fmt.Printf(" Diagnostic:      %s\n", resp.DiagnosticMessage)
				}
				if resp.Error != "" {
					fmt.Printf(" Error:           %s\n", resp.Error)
				}
				if len(resp.OutputTensors) > 0 {
					fmt.Printf(" Outputs:         %+v\n", resp.OutputTensors)
				}
				fmt.Println("=====================================================================================")
			case "quit", "exit":
				fmt.Println("Exiting node...")
				cancel()
				select {
				case sigCh <- os.Interrupt:
				default:
				}
				return
			default:
				fmt.Printf("Unknown command: %s. Type 'help' for command list.\n", cmd)
			}
			fmt.Print("> ")
		}
		if err := scanner.Err(); err != nil {
			log.Printf("[WARN] Console input error: %v", err)
		}
		cancel()
		select {
		case sigCh <- os.Interrupt:
		default:
		}
	}()

	<-sigCh

	log.Println("[INFO] Shutting down UniCompute node gracefully...")
	return nil
}

func handleGetBlob(n *node.Node, blobID string, destFile string) {
	rc, err := n.GetBlob(blobID)
	if err != nil {
		fmt.Printf("Error getting blob: %v\n", err)
		return
	}
	defer rc.Close()

	if destFile != "" {
		outFile, err := os.Create(destFile)
		if err != nil {
			fmt.Printf("Error creating output file: %v\n", err)
			return
		}
		defer outFile.Close()
		written, err := io.Copy(outFile, rc)
		if err != nil {
			fmt.Printf("Error saving blob: %v\n", err)
		} else {
			fmt.Printf("Exported blob %s (%d bytes) to %s\n", blobID, written, destFile)
		}
	} else {
		data, err := io.ReadAll(io.LimitReader(rc, 256))
		if err != nil {
			fmt.Printf("Read error: %v\n", err)
		} else {
			fmt.Printf("Blob %s Preview: %s\n", blobID, string(data))
		}
	}
}
