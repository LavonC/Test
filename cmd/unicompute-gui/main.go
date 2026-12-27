package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/unicompute/obj1/pkg/codeexec"
	"github.com/unicompute/obj1/pkg/gpu"
	"github.com/unicompute/obj1/pkg/node"
)

//go:embed web/*
var embeddedWebFS embed.FS

func main() {
	if err := run(); err != nil {
		log.Fatalf("[FATAL] %v", err)
	}
}

func run() error {
	defaultSignaling := strings.TrimSpace(os.Getenv("UNICOMPUTE_SIGNALING_URL"))
	if defaultSignaling == "" {
		defaultSignaling = "ws://127.0.0.1:8080/ws"
	}

	nodeID := flag.String("id", "", "Unique node identifier (default: generated UUID)")
	poolID := flag.String("pool", "default-pool", "Storage pool identifier")
	storageDir := flag.String("storage", "", "Storage directory for chunk blobs")
	quotaGB := flag.Int64("quota-gb", 10, "Contributed storage quota in GiB")
	signalingURL := flag.String("signaling", defaultSignaling, "Coordinator signaling WebSocket URL")
	authToken := flag.String("auth-token", os.Getenv("UNICOMPUTE_AUTH_TOKEN"), "Coordinator signaling authentication token")
	stunServer := flag.String("stun", "stun.l.google.com:19302", "STUN server address")
	stunServer6 := flag.String("stun6", "stun.l.google.com:19302", "IPv6 STUN server address")
	enableGPU := flag.Bool("enable-gpu", true, "Enable Objective 3 GPU acceleration and resource governance")
	gpuIgnoreBattery := flag.Bool("gpu-ignore-battery", false, "Ignore battery state for GPU watchdog governance")
	gpuIgnoreUserActivity := flag.Bool("gpu-ignore-user-activity", false, "Ignore user activity for GPU watchdog governance")
	enableCode := flag.Bool("enable-code-execution", true, "Enable Docker sandbox code execution if available")
	codeAllowlist := flag.String("code-allowlist", "", "Comma-separated peer IDs allowed to submit code jobs (* for any)")
	enableLocalShell := flag.Bool("enable-local-shell", false, "Enable local shell execution via GUI /api/shell/exec")
	enableRemoteShell := flag.Bool("enable-remote-shell", false, "Enable remote shell execution on this node (requires allowlist)")
	shellAllowlist := flag.String("shell-allowlist", "", "Comma-separated peer IDs allowed to execute remote shell commands")
	allowUnsolicitedChunks := flag.Bool("allow-unsolicited-chunks", false, "Allow peers to push unsolicited chunks to local storage (capped at 64 MiB/peer)")
	allowBlobFetch := flag.Bool("allow-blob-fetch", true, "Allow connected peers to fetch blobs from this node")
	blobAllowlist := flag.String("blob-allowlist", "", "Comma-separated peer IDs allowed to fetch blobs (restricts blob fetches exclusively to listed peers)")
	headless := flag.Bool("headless", false, "Run in headless server mode without launching desktop window")
	printSessionToken := flag.Bool("print-session-token", false, "Print the raw GUI session bearer token in headless mode for automation")
	port := flag.Int("port", 23080, "Port for GUI web server")
	listenHost := flag.String("listen", "127.0.0.1", "Host interface to bind the GUI server to (use 0.0.0.0 for LAN)")
	allowRemoteGUI := flag.Bool("allow-remote-gui", false, "Allow binding GUI server to non-loopback interfaces")
	devWebDir := flag.String("dev-web-dir", "", "Optional directory to serve live web assets from disk instead of embedded assets")

	flag.Parse()

	if *enableRemoteShell && strings.TrimSpace(*shellAllowlist) == "" {
		return fmt.Errorf("-enable-remote-shell is true but -shell-allowlist is empty; remote shell startup refused for security")
	}

	if *listenHost != "127.0.0.1" && *listenHost != "localhost" && *listenHost != "::1" && !*allowRemoteGUI {
		return fmt.Errorf("refusing to bind GUI server to non-loopback interface %q without -allow-remote-gui flag", *listenHost)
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
			if s = strings.TrimSpace(s); s != "" {
				stunListV4 = append(stunListV4, s)
			}
		}
	}

	var stunListV6 []string
	if *stunServer6 != "" {
		for s := range strings.SplitSeq(*stunServer6, ",") {
			if s = strings.TrimSpace(s); s != "" {
				stunListV6 = append(stunListV6, s)
			}
		}
	}

	var shellList []string
	if *shellAllowlist != "" {
		for s := range strings.SplitSeq(*shellAllowlist, ",") {
			if s = strings.TrimSpace(s); s != "" {
				shellList = append(shellList, s)
			}
		}
	}

	var blobAllow []string
	if *blobAllowlist != "" {
		for s := range strings.SplitSeq(*blobAllowlist, ",") {
			if s = strings.TrimSpace(s); s != "" {
				blobAllow = append(blobAllow, s)
			}
		}
	}

	var allowedCodePeers []string
	if *codeAllowlist != "" {
		for p := range strings.SplitSeq(*codeAllowlist, ",") {
			if p = strings.TrimSpace(p); p != "" {
				allowedCodePeers = append(allowedCodePeers, p)
			}
		}
	}

	effectiveAllowPublicBlobFetch := *allowBlobFetch
	if len(blobAllow) > 0 {
		effectiveAllowPublicBlobFetch = false
	} else if effectiveAllowPublicBlobFetch {
		log.Println("[INFO] Public blob fetch enabled without -blob-allowlist; any connected peer may fetch stored blobs")
	}

	quotaBytes := *quotaGB * 1024 * 1024 * 1024
	nodeCfg := node.NodeConfig{
		NodeID:                          *nodeID,
		PoolID:                          *poolID,
		StorageDir:                      *storageDir,
		StorageQuota:                    quotaBytes,
		SignalingURL:                    *signalingURL,
		AuthToken:                       *authToken,
		STUNServersV4:                   stunListV4,
		STUNServersV6:                   stunListV6,
		EnableRemoteShell:               *enableRemoteShell,
		ShellAllowlist:                  shellList,
		AllowUnsolicitedChunks:          *allowUnsolicitedChunks,
		MaxUnsolicitedChunkBytesPerPeer: node.DefaultMaxUnsolicitedChunkBytesPerPeer,
		AllowPublicBlobFetch:            effectiveAllowPublicBlobFetch,
		BlobFetchAllowlist:              blobAllow,
	}

	n, err := node.NewNode(nodeCfg)
	if err != nil {
		return fmt.Errorf("failed to initialize UniCompute node: %w", err)
	}
	reapOnShutdown := false
	defer func() {
		n.Close()
		if reapOnShutdown || n.HasCodeExecutor() {
			cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancelCleanup()
			if reapErr := codeexec.ReapOrphanedContainers(cleanupCtx, *nodeID); reapErr != nil {
				log.Printf("[WARN] Failed to reap orphaned codeexec containers on shutdown: %v\n", reapErr)
			}
		}
	}()

	// Initialize GPU Subsystem (Objective 3)
	gpuCfg := gpu.ManagerConfig{
		StorageDir:          filepath.Join(*storageDir, "gpu"),
		MaxMemoryBytes:      2048 * 1024 * 1024,
		PreferredBackend:    "",
		WatchdogInterval:    50 * time.Millisecond,
		UserActiveThreshold: 1000 * time.Millisecond,
		ResumeGracePeriod:   30 * time.Second,
		IgnoreBattery:       *gpuIgnoreBattery,
		IgnoreUserActivity:  *gpuIgnoreUserActivity,
	}

	if *enableGPU {
		if err := n.EnableGPU(gpuCfg); err != nil {
			log.Printf("[WARN] Failed to enable GPU subsystem: %v\n", err)
		} else {
			prof, _ := n.GPUProfile()
			log.Printf("[GPU] Objective 3 enabled: %s (%s, %d MB VRAM, DirectML=%v, CUDA=%v)",
				prof.DeviceName, prof.Vendor, prof.TotalVRAMBytes/(1024*1024), prof.DirectMLSupported, prof.CUDASupported)
		}
	}

	// Initialize Docker Sandbox (Objective 2) if Docker is present
	if *enableCode {
		dockerCtx, cancelDocker := context.WithTimeout(context.Background(), 3*time.Second)
		if err := codeexec.CheckDocker(dockerCtx); err == nil {
			reapCtx, cancelReap := context.WithTimeout(context.Background(), 10*time.Second)
			if reapErr := codeexec.ReapOrphanedContainers(reapCtx, *nodeID); reapErr != nil {
				log.Printf("[WARN] Failed to reap orphaned codeexec containers: %v\n", reapErr)
			}
			cancelReap()
			reapOnShutdown = true
			n.SetCodeExecutor(codeexec.NewDockerExecutor(codeexec.Config{
				DefaultTimeout: 10 * time.Second,
				MaxTimeout:     30 * time.Second,
				MaxConcurrent:  2,
				OwnerID:        *nodeID,
			}), allowedCodePeers...)
			log.Println("[CODEEXEC] Tier 2 Docker sandbox active on worker")
		} else {
			log.Printf("[CODEEXEC] Docker not available (%v); container jobs will be lazily re-probed or forwarded to peers\n", err)
		}
		cancelDocker()
	}

	ctx, cancelNode := context.WithCancel(context.Background())
	defer cancelNode()

	log.Printf("[INFO] Starting UniCompute node '%s' on %s...\n", *nodeID, *signalingURL)
	if err := n.Start(ctx); err != nil {
		log.Printf("[WARN] Node startup note: %v (operating in local/direct mode)\n", err)
	}

	// Initialize GUI Server State & API Mux
	state := NewServerState(n, nodeCfg, *enableGPU, gpuCfg)
	n.SetOnGPUPreempt(func(jobID, reason string) {
		state.Broadcast("gpu_preempted", "", fmt.Sprintf("GPU job %s preempted: %s", jobID, reason), map[string]string{
			"job_id": jobID,
			"reason": reason,
		})
	})
	state.SetAllowRemoteGUI(*allowRemoteGUI)
	state.SetLocalShellEnabled(*enableLocalShell)
	state.SetCodeExecConfig(*enableCode, allowedCodePeers)
	mux := http.NewServeMux()
	state.SetupRoutes(mux)

	// Serve web frontend assets from embedded FS by default; disk serving requires explicit -dev-web-dir
	var fileHandler http.Handler
	if dir := strings.TrimSpace(*devWebDir); dir != "" {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("-dev-web-dir %q is not a valid directory: %v", dir, err)
		}
		log.Printf("[GUI] Serving live web frontend assets from -dev-web-dir: %s\n", dir)
		fileHandler = http.FileServer(http.Dir(dir))
	} else {
		subFS, err := fs.Sub(embeddedWebFS, "web")
		if err != nil {
			return fmt.Errorf("failed to access embedded web files: %w", err)
		}
		fileHandler = http.FileServer(http.FS(subFS))
	}
	mux.Handle("/", fileHandler)

	// Find free port if default is occupied
	listener, err := net.Listen("tcp", fmt.Sprintf("%s:%d", *listenHost, *port))
	if err != nil {
		// Fallback to random free port
		listener, err = net.Listen("tcp", fmt.Sprintf("%s:0", *listenHost))
		if err != nil {
			return fmt.Errorf("failed to bind local GUI server: %w", err)
		}
	}
	actualPort := listener.Addr().(*net.TCPAddr).Port
	state.SetActivePort(actualPort)
	displayHost := *listenHost
	if displayHost == "" || displayHost == "0.0.0.0" {
		displayHost = "127.0.0.1"
	} else if displayHost == "::" {
		displayHost = "[::1]"
	} else if strings.Contains(displayHost, ":") && !strings.HasPrefix(displayHost, "[") {
		displayHost = "[" + displayHost + "]"
	}
	guiURL := fmt.Sprintf("http://%s:%d", displayHost, actualPort)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	go func() {
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Printf("[ERROR] GUI server error: %v\n", err)
		}
	}()

	fmt.Println("=========================================================================")
	fmt.Println(" UniCompute Native Desktop Application Active")
	fmt.Printf(" Node ID:        %s\n", *nodeID)
	fmt.Printf(" Coordinator:    %s\n", *signalingURL)
	if *headless {
		bootstrapURL := fmt.Sprintf("%s/auth/bootstrap?code=%s", guiURL, state.IssueBootstrapCodeWithTTL(headlessBootstrapCodeTTL))
		fmt.Printf(" Bootstrap URL:  %s\n", bootstrapURL)
		if *printSessionToken {
			fmt.Printf(" Session Token:  %s\n", state.SessionToken())
		}
	} else {
		fmt.Printf(" Local GUI URL:  %s\n", guiURL)
	}
	fmt.Println("=========================================================================")

	shutdownCh := make(chan struct{})
	var profileDir string

	// Launch dedicated native desktop app window unless headless
	if !*headless {
		var profErr error
		profileDir, profErr = createGUIProfileDir()
		if profErr != nil {
			log.Printf("[WARN] Could not create isolated browser profile dir: %v\n", profErr)
		} else if profileDir != "" {
			defer os.RemoveAll(profileDir)
		}
		bootstrapURL := fmt.Sprintf("%s/auth/bootstrap?code=%s", guiURL, state.IssueBootstrapCode())
		go func() {
			time.Sleep(300 * time.Millisecond)
			log.Printf("[GUI] Launching native desktop window for %s...\n", guiURL)
			cmd, err := launchDesktopWindow(bootstrapURL, profileDir)
			if err != nil {
				log.Printf("[WARN] Could not spawn desktop window (%v). Access GUI via: %s\n", err, bootstrapURL)
			} else if cmd != nil {
				_ = cmd.Wait() // When user closes desktop window, trigger graceful exit
				log.Println("[GUI] Desktop window closed by user. Exiting daemon...")
				close(shutdownCh)
			}
		}()
	} else {
		log.Printf("[HEADLESS] Running in headless mode. Open the one-time bootstrap URL above in your browser.\n")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	select {
	case <-sigCh:
	case <-shutdownCh:
	}

	log.Println("[INFO] Shutting down UniCompute GUI gracefully...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutdownCancel()
	_ = srv.Shutdown(shutdownCtx)
	return nil
}
