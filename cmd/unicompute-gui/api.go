package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/unicompute/obj1/internal/pingtracker"
	"github.com/unicompute/obj1/pkg/codeexec"
	"github.com/unicompute/obj1/pkg/gpu"
	"github.com/unicompute/obj1/pkg/nat"
	"github.com/unicompute/obj1/pkg/node"
	"github.com/unicompute/obj1/pkg/remoteshell"
	"github.com/unicompute/obj1/pkg/transport"
)

const (
	bootstrapCodeTTL         = 30 * time.Second
	headlessBootstrapCodeTTL = 3 * time.Minute
	sessionCookieName        = "uc_session"
	maxTaskOutputCap         = 64 * 1024
	wsReadLimitBytes         = 4096
	wsPongWait               = 60 * time.Second
	wsPingPeriod             = 25 * time.Second
	wsWriteWait              = 2 * time.Second
	wsSendBufferCap          = 128
)

type wsClient struct {
	conn   *websocket.Conn
	send   chan EventMessage
	closed atomic.Bool
}

type coordProbeCache struct {
	fetchedAt    time.Time
	coordURL     string
	authToken    string
	status       string
	authRequired bool
	fleetCount   int
	nodeIDs      []string
}

// ServerState encapsulates the active node and GUI runtime state.
type ServerState struct {
	mu                  sync.RWMutex
	node                *node.Node
	nodeConfig          node.NodeConfig
	gpuEnabled          bool
	gpuConfig           gpu.ManagerConfig
	coordinatorURL      string
	sessionToken        string
	activePort          int
	upgrader            websocket.Upgrader
	wsClients           map[*wsClient]bool
	wsMu                sync.Mutex
	nextEventSeq        uint64
	eventLog            []EventMessage
	bootstrapMu         sync.Mutex
	bootstrapCodes      map[string]time.Time
	pings               *pingtracker.Tracker
	pingWaitMu          sync.Mutex
	pingWaiters         map[string]chan time.Duration
	httpClient          *http.Client
	localShellExec      *remoteshell.SystemExecutor
	localShellEnabled   bool
	codeExecEnabled     bool
	codeExecAllowlist   []string
	dockerInitMu        sync.Mutex
	coordCacheMu        sync.Mutex
	coordCache          coordProbeCache
	fleetCacheMu        sync.Mutex
	fleetCacheAt        time.Time
	fleetCacheNodes     []string
	fleetCacheCoordURL  string
	fleetCacheAuthToken string
	startTime           time.Time
	allowRemoteGUI      bool
	tasksMu             sync.RWMutex
	tasks               []ClusterTask
}

// ClusterTask represents a DAG / ClassAd scheduled cluster task.
type ClusterTask struct {
	JobID          string  `json:"job_id"`
	Title          string  `json:"title,omitempty"`
	ClassAd        string  `json:"class_ad"`
	TargetMatch    string  `json:"target_match"`
	StageDAG       string  `json:"stage_dag"`
	Priority       string  `json:"priority"`
	Status         string  `json:"status"`
	DurationMs     int64   `json:"duration_ms"`
	Timestamp      string  `json:"timestamp"`
	Stdout         string  `json:"stdout,omitempty"`
	Stderr         string  `json:"stderr,omitempty"`
	ExitCode       *int    `json:"exit_code,omitempty"`
	Loss           float64 `json:"loss,omitempty"`
	CheckpointBlob string  `json:"checkpoint_blob,omitempty"`
	Diagnostic     string  `json:"diagnostic,omitempty"`
	Error          string  `json:"error,omitempty"`
	Simulated      bool    `json:"simulated,omitempty"`
}

// EventMessage represents a real-time event sent to the GUI.
type EventMessage struct {
	Seq       uint64    `json:"seq"`
	Timestamp time.Time `json:"timestamp"`
	Type      string    `json:"type"`
	PeerID    string    `json:"peer_id,omitempty"`
	Message   string    `json:"message"`
	Payload   any       `json:"payload,omitempty"`
}

func newCoordinatorHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 1200 * time.Millisecond,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			req.Header.Del("Authorization")
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				return fmt.Errorf("cross-host redirect refused")
			}
			if len(via) >= 3 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}

func shortID(id string, n int) string {
	if len(id) <= n {
		return id
	}
	return id[:n]
}

func (s *ServerState) SessionToken() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessionToken
}

func (s *ServerState) SetSessionToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessionToken = token
}

func (s *ServerState) SetActivePort(port int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activePort = port
}

func (s *ServerState) SetAllowRemoteGUI(allow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowRemoteGUI = allow
}

func (s *ServerState) SetLocalShellEnabled(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.localShellEnabled = enabled
}

func (s *ServerState) SetCodeExecConfig(enabled bool, allowlist []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codeExecEnabled = enabled
	s.codeExecAllowlist = append([]string(nil), allowlist...)
}

// IssueBootstrapCode creates a single-use 30s bootstrap code exchanged via GET /auth/bootstrap.
func (s *ServerState) IssueBootstrapCode() string {
	return s.IssueBootstrapCodeWithTTL(bootstrapCodeTTL)
}

// IssueBootstrapCodeWithTTL creates a single-use bootstrap code valid for ttl exchanged via GET /auth/bootstrap.
// Non-positive ttl values fall back to bootstrapCodeTTL.
func (s *ServerState) IssueBootstrapCodeWithTTL(ttl time.Duration) string {
	if ttl <= 0 {
		ttl = bootstrapCodeTTL
	}
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	code := hex.EncodeToString(raw[:])
	now := time.Now()
	s.bootstrapMu.Lock()
	for k, exp := range s.bootstrapCodes {
		if now.After(exp) {
			delete(s.bootstrapCodes, k)
		}
	}
	s.bootstrapCodes[code] = now.Add(ttl)
	s.bootstrapMu.Unlock()
	return code
}

func (s *ServerState) consumeBootstrapCode(code string) bool {
	if code == "" {
		return false
	}
	now := time.Now()
	s.bootstrapMu.Lock()
	defer s.bootstrapMu.Unlock()
	exp, ok := s.bootstrapCodes[code]
	if !ok {
		return false
	}
	delete(s.bootstrapCodes, code)
	return !now.After(exp)
}

func (s *ServerState) handleAuthBootstrap(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !s.isAllowedOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	code := r.URL.Query().Get("code")
	if !s.consumeBootstrapCode(code) {
		http.Error(w, "invalid or expired bootstrap code", http.StatusUnauthorized)
		return
	}
	s.mu.RLock()
	token := s.sessionToken
	s.mu.RUnlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func capTaskOutput(s string) string {
	if len(s) <= maxTaskOutputCap {
		return s
	}
	return s[:maxTaskOutputCap] + "\n...[truncated]"
}

func (s *ServerState) isAllowedOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "ws" && scheme != "wss" {
		return false
	}

	s.mu.RLock()
	allowRemote := s.allowRemoteGUI
	expectedPort := s.activePort
	s.mu.RUnlock()

	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http", "ws":
			port = "80"
		case "https", "wss":
			port = "443"
		}
	}

	isLoopback := host == "127.0.0.1" || host == "localhost" || host == "::1"
	portMatches := (expectedPort == 0 || port == fmt.Sprintf("%d", expectedPort))

	if !allowRemote {
		return isLoopback && portMatches
	}

	if isLoopback && portMatches {
		return true
	}
	if r.Host != "" && u.Host == r.Host {
		return true
	}
	return false
}

func NewServerState(n *node.Node, nCfg node.NodeConfig, gpuEnabled bool, gCfg gpu.ManagerConfig) *ServerState {
	tokenBytes := make([]byte, 32)
	_, _ = rand.Read(tokenBytes)

	s := &ServerState{
		node:           n,
		nodeConfig:     nCfg,
		gpuEnabled:     gpuEnabled,
		gpuConfig:      gCfg,
		coordinatorURL: nCfg.SignalingURL,
		sessionToken:   hex.EncodeToString(tokenBytes),
		startTime:      time.Now(),
		wsClients:      make(map[*wsClient]bool),
		eventLog:       make([]EventMessage, 0, 100),
		bootstrapCodes: make(map[string]time.Time),
		pings:          pingtracker.New(),
		pingWaiters:    make(map[string]chan time.Duration),
		httpClient:     newCoordinatorHTTPClient(),
		localShellExec: remoteshell.NewSystemExecutor(),
		tasks:          []ClusterTask{}, // Real empty task queue; no fake seed tasks
	}

	s.upgrader = websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return s.isAllowedOrigin(r)
		},
	}

	// Register event hooks from node
	n.SetOnFleetPeerJoined(func(peerID string) {
		s.invalidateFleetCache()
		s.Broadcast("fleet_peer_joined", peerID, fmt.Sprintf("Peer '%s' registered with coordinator", peerID), nil)
	})

	n.SetOnFleetPeerLeft(func(peerID string) {
		s.invalidateFleetCache()
		s.Broadcast("fleet_peer_left", peerID, fmt.Sprintf("Peer '%s' disconnected from coordinator", peerID), nil)
	})

	n.SetOnPeerConnected(func(peerID string) {
		metrics, _ := n.GetPathMetrics(peerID)
		s.Broadcast("peer_connected", peerID, fmt.Sprintf("P2P WebRTC DataChannel established with '%s'", peerID), metrics)
	})

	n.SetOnPeerDisconnected(func(peerID string) {
		s.Broadcast("peer_disconnected", peerID, fmt.Sprintf("P2P link closed with '%s'", peerID), nil)
	})

	n.SetOnStreamMessage(func(peerID string, data []byte) {
		msg := string(data)
		if pingID, ok := strings.CutPrefix(msg, "__PING__:"); ok {
			if !s.pings.AllowIncomingPing(peerID, pingID, time.Now()) {
				return
			}
			_ = n.SendStream(peerID, []byte("__PONG__:"+pingID))
			return
		}
		if pingID, ok := strings.CutPrefix(msg, "__PONG__:"); ok {
			rtt, valid := s.pings.CompletePong(peerID, pingID)
			if !valid {
				return
			}
			n.RecordPeerRTT(peerID, rtt)
			s.pingWaitMu.Lock()
			ch := s.pingWaiters[pingID]
			s.pingWaitMu.Unlock()
			if ch != nil {
				select {
				case ch <- rtt:
				default:
				}
			}
			return
		}
		s.Broadcast("stream_message", peerID, msg, map[string]string{"from": peerID, "text": msg})
	})

	n.SetOnChunkReceived(func(peerID, chunkID string, size int64) {
		s.Broadcast("chunk_received", peerID, fmt.Sprintf("Received chunk %s (%d bytes) from %s", shortID(chunkID, 8), size, peerID), map[string]any{
			"chunk_id": chunkID,
			"size":     size,
		})
	})

	return s
}

// addTask prepends a new task to the global cluster task queue.
func (s *ServerState) addTask(task ClusterTask) {
	s.tasksMu.Lock()
	s.tasks = append([]ClusterTask{task}, s.tasks...)
	if len(s.tasks) > 50 {
		s.tasks = s.tasks[:50]
	}
	s.tasksMu.Unlock()
	s.Broadcast("task_dispatched", "", fmt.Sprintf("Cluster task %s updated: %s", task.JobID, task.Status), task)
}

func (s *ServerState) removeWSClient(client *wsClient) {
	if !client.closed.CompareAndSwap(false, true) {
		return
	}
	s.wsMu.Lock()
	delete(s.wsClients, client)
	close(client.send)
	s.wsMu.Unlock()
	_ = client.conn.Close()
}

// Broadcast dispatches an event non-blockingly to all connected GUI browser/desktop windows.
func (s *ServerState) Broadcast(eventType, peerID, message string, payload any) {
	var evicted []*websocket.Conn

	s.wsMu.Lock()
	s.nextEventSeq++
	evt := EventMessage{
		Seq:       s.nextEventSeq,
		Timestamp: time.Now(),
		Type:      eventType,
		PeerID:    peerID,
		Message:   message,
		Payload:   payload,
	}
	if len(s.eventLog) >= 200 {
		s.eventLog = s.eventLog[1:]
	}
	s.eventLog = append(s.eventLog, evt)

	for client := range s.wsClients {
		select {
		case client.send <- evt:
		default:
			if client.closed.CompareAndSwap(false, true) {
				delete(s.wsClients, client)
				close(client.send)
				evicted = append(evicted, client.conn)
			}
		}
	}
	s.wsMu.Unlock()

	for _, conn := range evicted {
		_ = conn.Close()
	}
}

// authMiddleware enforces Origin checks, constant-time bearer/cookie token auth, HTTP method allowlists, and Content-Type validation.
func (s *ServerState) authMiddleware(next http.HandlerFunc, allowedMethods ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 1. Origin header validation (if present)
		if !s.isAllowedOrigin(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}

		// 2. Token validation: Authorization: Bearer <token>, uc_session cookie, or ?token= ONLY on /api/events WebSocket upgrade
		s.mu.RLock()
		expectedToken := s.sessionToken
		s.mu.RUnlock()

		if expectedToken != "" {
			token := ""
			authHdr := r.Header.Get("Authorization")
			if after, ok := strings.CutPrefix(authHdr, "Bearer "); ok {
				token = after
			} else if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
				token = c.Value
			} else if r.URL.Path == "/api/events" {
				token = r.URL.Query().Get("token")
			}

			if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(expectedToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}

		// 3. Enforce allowed HTTP methods
		if len(allowedMethods) > 0 {
			methodAllowed := slices.Contains(allowedMethods, r.Method)
			if !methodAllowed {
				w.Header().Set("Allow", strings.Join(allowedMethods, ", "))
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
		}

		// 4. Content-Type validation for mutating requests (POST, PUT, DELETE)
		if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete {
			ct := r.Header.Get("Content-Type")
			if !strings.HasPrefix(strings.ToLower(ct), "application/json") {
				http.Error(w, "unsupported media type: application/json required", http.StatusUnsupportedMediaType)
				return
			}
		}

		next(w, r)
	}
}

// SetupRoutes registers all REST, bootstrap, and WebSocket API endpoints.
func (s *ServerState) SetupRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/auth/bootstrap", s.handleAuthBootstrap)
	mux.HandleFunc("/api/status", s.authMiddleware(s.handleStatus, http.MethodGet))
	mux.HandleFunc("/api/coordinator/connect", s.authMiddleware(s.handleCoordinatorConnect, http.MethodPost))
	mux.HandleFunc("/api/coordinator/status", s.authMiddleware(s.handleCoordinatorStatus, http.MethodGet))
	mux.HandleFunc("/api/coordinator/settings", s.authMiddleware(s.handleCoordinatorSettings, http.MethodGet, http.MethodPost))
	mux.HandleFunc("/api/worker/settings", s.authMiddleware(s.handleWorkerSettings, http.MethodGet, http.MethodPost))
	mux.HandleFunc("/api/tasks", s.authMiddleware(s.handleTasks, http.MethodGet))
	mux.HandleFunc("/api/fleet", s.authMiddleware(s.handleFleet, http.MethodGet))
	mux.HandleFunc("/api/peers", s.authMiddleware(s.handlePeers, http.MethodGet))
	mux.HandleFunc("/api/peer/connect", s.authMiddleware(s.handlePeerConnect, http.MethodPost))
	mux.HandleFunc("/api/peer/disconnect", s.authMiddleware(s.handlePeerDisconnect, http.MethodPost))
	mux.HandleFunc("/api/peer/ping", s.authMiddleware(s.handlePeerPing, http.MethodPost))
	mux.HandleFunc("/api/peer/stream", s.authMiddleware(s.handlePeerStream, http.MethodPost))
	mux.HandleFunc("/api/gpu", s.authMiddleware(s.handleGPU, http.MethodGet))
	mux.HandleFunc("/api/gpu/hipify", s.authMiddleware(s.handleGPUHipify, http.MethodPost))
	mux.HandleFunc("/api/gpu/run", s.authMiddleware(s.handleGPURun, http.MethodPost))
	mux.HandleFunc("/api/code/run", s.authMiddleware(s.handleCodeRun, http.MethodPost))
	mux.HandleFunc("/api/shell/exec", s.authMiddleware(s.handleShellExec, http.MethodPost))
	mux.HandleFunc("/api/storage/blobs", s.authMiddleware(s.handleStorageBlobs, http.MethodGet))
	mux.HandleFunc("/api/storage/get", s.authMiddleware(s.handleStorageGet, http.MethodGet))
	mux.HandleFunc("/api/storage/put", s.authMiddleware(s.handleStoragePut, http.MethodPost))
	mux.HandleFunc("/api/storage/del", s.authMiddleware(s.handleStorageDel, http.MethodPost))
	mux.HandleFunc("/api/storage/scrub", s.authMiddleware(s.handleStorageScrub, http.MethodPost))
	mux.HandleFunc("/api/samples", s.authMiddleware(s.handleSamples, http.MethodGet))
	mux.HandleFunc("/api/events", s.authMiddleware(s.handleEventsWS, http.MethodGet))
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func (s *ServerState) getCachedFleetNodes(ctx context.Context) ([]string, error) {
	s.mu.RLock()
	coordURL := s.coordinatorURL
	authToken := s.nodeConfig.AuthToken
	s.mu.RUnlock()

	s.fleetCacheMu.Lock()
	defer s.fleetCacheMu.Unlock()

	if !s.fleetCacheAt.IsZero() &&
		time.Since(s.fleetCacheAt) < 3*time.Second &&
		s.fleetCacheCoordURL == coordURL &&
		s.fleetCacheAuthToken == authToken {
		cp := make([]string, len(s.fleetCacheNodes))
		copy(cp, s.fleetCacheNodes)
		return cp, nil
	}

	nodes, err := s.node.GetFleetNodes(ctx)
	if err != nil {
		return nil, err
	}
	if nodes == nil {
		nodes = []string{}
	}
	s.fleetCacheAt = time.Now()
	s.fleetCacheCoordURL = coordURL
	s.fleetCacheAuthToken = authToken
	s.fleetCacheNodes = make([]string, len(nodes))
	copy(s.fleetCacheNodes, nodes)

	cp := make([]string, len(nodes))
	copy(cp, nodes)
	return cp, nil
}

func (s *ServerState) invalidateFleetCache() {
	s.fleetCacheMu.Lock()
	s.fleetCacheAt = time.Time{}
	s.fleetCacheNodes = nil
	s.fleetCacheMu.Unlock()
}

func (s *ServerState) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	coordURL := s.coordinatorURL
	nodeID := s.nodeConfig.NodeID
	poolID := s.nodeConfig.PoolID
	s.mu.RUnlock()

	usage := s.node.StorageUsage()
	natRep := s.node.NATReport()
	if natRep == nil {
		natRep = &nat.NATReport{NATType: nat.NATTypeUnknown}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	fleet, _ := s.getCachedFleetNodes(ctx)
	cancel()
	peers := s.node.GetConnectedPeers()

	gpuProf, gpuActive := s.node.GPUProfile()
	wdStat, _ := s.node.GPUWatchdogStatus()

	writeJSON(w, http.StatusOK, map[string]any{
		"node_id":          nodeID,
		"pool_id":          poolID,
		"coordinator_url":  coordURL,
		"storage":          usage,
		"nat":              natRep,
		"fleet_count":      len(fleet),
		"peer_count":       len(peers),
		"gpu_enabled":      gpuActive,
		"gpu_profile":      gpuProf,
		"watchdog":         wdStat,
		"os":               runtime.GOOS,
		"arch":             runtime.GOARCH,
		"cpus":             runtime.NumCPU(),
		"go_version":       runtime.Version(),
		"docker_available": s.node.HasCodeExecutor(),
	})
}

func (s *ServerState) handleCoordinatorConnect(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body struct {
		URL       string  `json:"url"`
		AuthToken *string `json:"auth_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.URL == "" {
		http.Error(w, "invalid coordinator url", http.StatusBadRequest)
		return
	}

	rawURL := strings.TrimSpace(body.URL)
	parsedURL, parseErr := url.Parse(rawURL)
	if parseErr != nil || (parsedURL.Scheme != "ws" && parsedURL.Scheme != "wss") || parsedURL.Host == "" || parsedURL.Hostname() == "" {
		http.Error(w, "invalid coordinator url: must be ws:// or wss:// with a valid host", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	s.coordinatorURL = rawURL
	if body.AuthToken != nil {
		tok := strings.TrimSpace(*body.AuthToken)
		s.nodeConfig.AuthToken = tok
		s.node.SetAuthToken(tok)
	}
	s.mu.Unlock()

	s.coordCacheMu.Lock()
	s.coordCache = coordProbeCache{}
	s.coordCacheMu.Unlock()
	s.invalidateFleetCache()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reconnErr := s.node.ReconnectSignaling(ctx, rawURL)

	resp := map[string]any{
		"status":         "reconnecting",
		"url":            rawURL,
		"auth_token_set": s.node.HasAuthToken(),
	}
	msg := fmt.Sprintf("Connecting to coordinator: %s", rawURL)
	if reconnErr != nil {
		resp["status"] = "reconnect_failed"
		resp["reconnect_error"] = reconnErr.Error()
		msg = fmt.Sprintf("Failed to connect to coordinator %s: %v", rawURL, reconnErr)
	}

	s.Broadcast("coordinator_reconnect", "", msg, resp)
	writeJSON(w, http.StatusOK, resp)
}

func coordinatorHTTPBaseURL(coordURL string) string {
	u, err := url.Parse(coordURL)
	if err != nil {
		return strings.TrimSuffix(coordURL, "/ws")
	}
	switch strings.ToLower(u.Scheme) {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/ws")
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimSuffix(u.String(), "/")
}

func (s *ServerState) handleCoordinatorStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	coordURL := s.coordinatorURL
	startTime := s.startTime
	authToken := s.nodeConfig.AuthToken
	s.mu.RUnlock()

	httpURL := coordinatorHTTPBaseURL(coordURL)

	client := s.httpClient
	if client == nil {
		client = newCoordinatorHTTPClient()
	} else if client.CheckRedirect == nil {
		clone := *client
		clone.CheckRedirect = newCoordinatorHTTPClient().CheckRedirect
		client = &clone
	}

	status := "RUNNING"
	authRequired := false
	fleetCount := 0
	nodeIDs := []string{}

	s.coordCacheMu.Lock()
	cacheHit := !s.coordCache.fetchedAt.IsZero() &&
		time.Since(s.coordCache.fetchedAt) < 8*time.Second &&
		s.coordCache.coordURL == coordURL &&
		s.coordCache.authToken == authToken
	if cacheHit {
		status = s.coordCache.status
		authRequired = s.coordCache.authRequired
		fleetCount = s.coordCache.fleetCount
		nodeIDs = append([]string(nil), s.coordCache.nodeIDs...)
	}
	s.coordCacheMu.Unlock()

	if !cacheHit {
		// Query coordinator /health
		healthResp, err := client.Get(httpURL + "/health")
		if err == nil && healthResp.StatusCode == http.StatusOK {
			healthResp.Body.Close()
			// Health succeeded; query coordinator /api/nodes
			req, err := http.NewRequest("GET", httpURL+"/api/nodes", nil)
			if err != nil {
				status = "DEGRADED"
			} else {
				if authToken != "" {
					req.Header.Set("Authorization", "Bearer "+authToken)
				}
				nodesResp, err := client.Do(req)
				if err != nil {
					status = "DEGRADED"
				} else {
					defer nodesResp.Body.Close()
					switch nodesResp.StatusCode {
					case http.StatusOK:
						var nData struct {
							Count int      `json:"count"`
							Nodes []string `json:"nodes"`
						}
						if json.NewDecoder(nodesResp.Body).Decode(&nData) == nil {
							fleetCount = nData.Count
							if nData.Nodes != nil {
								nodeIDs = nData.Nodes
							} else {
								nodeIDs = []string{}
							}
						} else {
							status = "DEGRADED"
						}
					case http.StatusUnauthorized:
						status = "AUTH_REQUIRED"
						authRequired = true
					default:
						status = "DEGRADED"
					}
				}
			}
		} else {
			if healthResp != nil {
				healthResp.Body.Close()
			}
			// Remote HTTP probe failed or timed out; check locally cached fleet with fast timeout
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			fleet, fErr := s.getCachedFleetNodes(ctx)
			cancel()
			if fErr == nil && len(fleet) > 0 {
				fleetCount = len(fleet)
				nodeIDs = fleet
				status = "CONNECTED"
			} else {
				status = "DISCONNECTED"
				fleetCount = 0
				nodeIDs = []string{}
			}
		}

		s.coordCacheMu.Lock()
		s.coordCache = coordProbeCache{
			fetchedAt:    time.Now(),
			coordURL:     coordURL,
			authToken:    authToken,
			status:       status,
			authRequired: authRequired,
			fleetCount:   fleetCount,
			nodeIDs:      append([]string(nil), nodeIDs...),
		}
		s.coordCacheMu.Unlock()
	}

	connectedPeers := s.node.GetConnectedPeers()
	directCount := 0
	relayedCount := 0
	unknownCount := 0
	var totalRTTMs float64
	rttSamples := 0
	directNodes := []string{}
	relayedNodes := []string{}
	unknownNodes := []string{}

	for _, p := range connectedPeers {
		m, ok := s.node.GetPathMetrics(p)
		if !ok {
			unknownCount++
			unknownNodes = append(unknownNodes, p)
			continue
		}
		if m.RTT > 0 {
			totalRTTMs += float64(m.RTT.Microseconds()) / 1000.0
			rttSamples++
		}
		if m.IsDirect {
			directCount++
			directNodes = append(directNodes, p)
		} else {
			relayedCount++
			relayedNodes = append(relayedNodes, p)
		}
	}

	avgRTT := 0.0
	if rttSamples > 0 {
		avgRTT = totalRTTMs / float64(rttSamples)
	}

	uptimeDur := time.Since(startTime)
	uptimeStr := fmt.Sprintf("%dh %02dm %02ds", int(uptimeDur.Hours()), int(uptimeDur.Minutes())%60, int(uptimeDur.Seconds())%60)

	usage := s.node.StorageUsage()
	natRep := s.node.NATReport()
	natType := "Unknown"
	if natRep != nil {
		natType = string(natRep.NATType)
	}

	coordHost := ""
	if u, err := url.Parse(coordURL); err == nil && u.Host != "" {
		coordHost = u.Host
	} else {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(coordURL, "wss://"), "ws://")
		if before, _, ok := strings.Cut(trimmed, "/"); ok {
			coordHost = before
		} else {
			coordHost = trimmed
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":              status,
		"auth_required":       authRequired,
		"auth_token_set":      authToken != "",
		"uptime":              uptimeStr,
		"coordinator_url":     coordURL,
		"coordinator_host":    coordHost,
		"http_url":            httpURL,
		"transport":           "WebRTC DataChannel (ICE/DTLS/SCTP)",
		"blob_count":          usage.BlobCount,
		"storage_bytes":       usage.UsedBytes,
		"nat_type":            natType,
		"fleet_count":         fleetCount,
		"node_ids":            nodeIDs,
		"avg_rtt_ms":          avgRTT,
		"direct_peers_count":  directCount,
		"relayed_peers_count": relayedCount,
		"unknown_peers_count": unknownCount,
		"direct_nodes":        directNodes,
		"relayed_nodes":       relayedNodes,
		"unknown_nodes":       unknownNodes,
	})
}

func (s *ServerState) handleCoordinatorSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var body struct {
			AuthToken      *string `json:"auth_token"`
			ClearAuthToken bool    `json:"clear_auth_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid settings payload: "+err.Error(), http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		tokenUpdated := false
		if body.ClearAuthToken {
			s.nodeConfig.AuthToken = ""
			s.node.SetAuthToken("")
			tokenUpdated = true
		} else if body.AuthToken != nil {
			tok := strings.TrimSpace(*body.AuthToken)
			s.nodeConfig.AuthToken = tok
			s.node.SetAuthToken(tok)
			tokenUpdated = true
		}
		coordURL := s.coordinatorURL
		authTokenSet := s.node.HasAuthToken()
		s.mu.Unlock()

		var reconnErr error
		if tokenUpdated {
			s.coordCacheMu.Lock()
			s.coordCache = coordProbeCache{}
			s.coordCacheMu.Unlock()
			s.invalidateFleetCache()
			if coordURL != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				reconnErr = s.node.ReconnectSignaling(ctx, coordURL)
			}
		}

		resp := map[string]any{
			"auth_token_set": authTokenSet,
		}
		if reconnErr != nil {
			resp["reconnect_error"] = reconnErr.Error()
		}

		msg := "Coordinator settings updated"
		if body.ClearAuthToken {
			msg = "Cluster auth token cleared"
		} else if body.AuthToken != nil {
			msg = "Cluster auth token updated"
		}
		s.Broadcast("coordinator_settings_updated", "", msg, resp)

		writeJSON(w, http.StatusOK, resp)
		return
	}

	s.mu.RLock()
	authTokenSet := s.node.HasAuthToken()
	s.mu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"auth_token_set": authTokenSet,
	})
}

func (s *ServerState) handleWorkerSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var body struct {
			CodeAllowlist *[]string `json:"code_allowlist"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.CodeAllowlist == nil {
			http.Error(w, "invalid worker settings payload", http.StatusBadRequest)
			return
		}
		if len(*body.CodeAllowlist) > 100 {
			http.Error(w, "code_allowlist exceeds maximum 100 entries", http.StatusBadRequest)
			return
		}
		clean := make([]string, 0, len(*body.CodeAllowlist))
		for _, entry := range *body.CodeAllowlist {
			trimmed := strings.TrimSpace(entry)
			if trimmed == "" {
				continue
			}
			if len(trimmed) > 128 {
				http.Error(w, "allowlist entry exceeds 128 characters", http.StatusBadRequest)
				return
			}
			clean = append(clean, trimmed)
		}

		s.mu.Lock()
		s.codeExecAllowlist = append([]string(nil), clean...)
		s.node.SetCodeAllowlist(clean...)
		s.mu.Unlock()

		allowlist := s.node.CodeAllowlist()
		wildcard := slices.Contains(allowlist, "*")
		state := map[string]any{
			"code_allowlist":   allowlist,
			"docker_active":    s.node.CodeExecutorActive(),
			"wildcard_allowed": wildcard,
		}

		s.Broadcast("worker_settings_updated", "", "Worker code execution allowlist updated", state)
		writeJSON(w, http.StatusOK, state)
		return
	}

	allowlist := s.node.CodeAllowlist()
	wildcard := slices.Contains(allowlist, "*")
	writeJSON(w, http.StatusOK, map[string]any{
		"code_allowlist":   allowlist,
		"docker_active":    s.node.CodeExecutorActive(),
		"wildcard_allowed": wildcard,
	})
}

func (s *ServerState) handleTasks(w http.ResponseWriter, r *http.Request) {
	s.tasksMu.RLock()
	tasksCopy := make([]ClusterTask, len(s.tasks))
	copy(tasksCopy, s.tasks)
	s.tasksMu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"tasks": tasksCopy,
		"count": len(tasksCopy),
	})
}

func (s *ServerState) handleFleet(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	fleet, err := s.getCachedFleetNodes(ctx)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"nodes": []string{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"nodes": fleet})
}

func (s *ServerState) handlePeers(w http.ResponseWriter, r *http.Request) {
	connectedPeers := s.node.GetConnectedPeers()
	type PeerMetrics struct {
		IsDirect        bool    `json:"is_direct"`
		RTTMs           float64 `json:"rtt_ms"`
		LocalCandidate  string  `json:"local_candidate,omitempty"`
		RemoteCandidate string  `json:"remote_candidate,omitempty"`
		PairType        string  `json:"pair_type,omitempty"`
		BytesSent       int64   `json:"bytes_sent"`
		BytesReceived   int64   `json:"bytes_received"`
	}
	type PeerInfo struct {
		PeerID   string       `json:"peer_id"`
		IsDirect bool         `json:"is_direct"`
		Metrics  *PeerMetrics `json:"metrics,omitempty"`
	}

	result := make([]PeerInfo, 0, len(connectedPeers))
	for _, p := range connectedPeers {
		info := PeerInfo{PeerID: p}
		if m, ok := s.node.GetPathMetrics(p); ok {
			rttMs := float64(m.RTT.Microseconds()) / 1000.0
			info.IsDirect = m.IsDirect
			info.Metrics = &PeerMetrics{
				IsDirect:        m.IsDirect,
				RTTMs:           rttMs,
				LocalCandidate:  m.LocalCandidate,
				RemoteCandidate: m.RemoteCandidate,
				PairType:        string(m.PairType),
				BytesSent:       m.BytesSent,
				BytesReceived:   m.BytesReceived,
			}
		}
		result = append(result, info)
	}

	writeJSON(w, http.StatusOK, map[string]any{"peers": result})
}

func (s *ServerState) handlePeerConnect(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		PeerID string `json:"peer_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PeerID == "" {
		http.Error(w, "peer_id required", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	s.Broadcast("connection_request_sent", body.PeerID, fmt.Sprintf("Establishing P2P link with %s...", body.PeerID), nil)

	_, err := s.node.ConnectPeer(ctx, body.PeerID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	metrics, _ := s.node.GetPathMetrics(body.PeerID)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "connected",
		"peer_id": body.PeerID,
		"metrics": metrics,
	})
}

func (s *ServerState) handlePeerDisconnect(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		PeerID string `json:"peer_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PeerID == "" {
		http.Error(w, "peer_id required", http.StatusBadRequest)
		return
	}

	err := s.node.DisconnectPeer(body.PeerID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "disconnected", "peer_id": body.PeerID})
}

func (s *ServerState) handlePeerPing(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		PeerID string `json:"peer_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PeerID == "" {
		http.Error(w, "peer_id required", http.StatusBadRequest)
		return
	}

	pingID, err := s.pings.NewPing(body.PeerID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	respCh := make(chan time.Duration, 1)

	s.pingWaitMu.Lock()
	s.pingWaiters[pingID] = respCh
	s.pingWaitMu.Unlock()

	defer func() {
		s.pings.CancelPing(pingID)
		s.pingWaitMu.Lock()
		delete(s.pingWaiters, pingID)
		s.pingWaitMu.Unlock()
	}()

	err = s.node.SendStream(body.PeerID, []byte("__PING__:"+pingID))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	select {
	case rtt := <-respCh:
		rttMs := float64(rtt.Microseconds()) / 1000.0
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      "pong_received",
			"peer_id":     body.PeerID,
			"duration_ms": rtt.Milliseconds(),
			"rtt_ms":      rttMs,
		})
	case <-time.After(5 * time.Second):
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      "ping_timeout",
			"peer_id":     body.PeerID,
			"duration_ms": 5000,
			"rtt_ms":      5000.0,
		})
	}
}

func (s *ServerState) handlePeerStream(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		PeerID  string `json:"peer_id"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PeerID == "" {
		http.Error(w, "peer_id and message required", http.StatusBadRequest)
		return
	}

	err := s.node.SendStream(body.PeerID, []byte(body.Message))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, transport.ErrMessageTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "sent", "peer_id": body.PeerID})
}

func (s *ServerState) handleGPU(w http.ResponseWriter, r *http.Request) {
	prof, enabled := s.node.GPUProfile()
	wdStat, _ := s.node.GPUWatchdogStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":  enabled,
		"profile":  prof,
		"watchdog": wdStat,
	})
}

func (s *ServerState) handleGPUHipify(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		Source string `json:"source"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Source) == "" {
		http.Error(w, "source code required", http.StatusBadRequest)
		return
	}

	res := gpu.TranslateCUDAToHIP(body.Source)
	writeJSON(w, http.StatusOK, res)
}

func (s *ServerState) handleGPURun(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		Title      string `json:"title"`
		TaskType   string `json:"task_type"`
		SourceCode string `json:"source_code"`
		Batches    int    `json:"batches"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	body.TaskType = strings.ToLower(strings.TrimSpace(body.TaskType))
	if body.TaskType != "inference" && body.TaskType != "training" {
		http.Error(w, `task_type must be "inference" or "training"`, http.StatusBadRequest)
		return
	}

	if body.Batches == 0 {
		body.Batches = 20
	} else if body.Batches < 0 || body.Batches > 500 {
		http.Error(w, "batches must be between 1 and 500", http.StatusBadRequest)
		return
	}

	req := gpu.GPUTaskRequest{
		JobID: "gpu-job-" + uuid.New().String()[:8],
		Manifest: gpu.TaskCapsuleManifest{
			Name:         "gui-task",
			TargetTier:   "tier3",
			TaskType:     body.TaskType,
			TotalBatches: body.Batches,
		},
		SourceCode:     body.SourceCode,
		TimeoutSeconds: 60,
	}

	if body.TaskType == "inference" {
		req.InputTensors = map[string][]float32{
			"input": {1.0, 2.0, 3.0, 4.0},
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	startGPU := time.Now()
	resp, err := s.node.ExecuteGPUTask(ctx, req)
	durMs := time.Since(startGPU).Milliseconds()

	status := "FAILED"
	if err == nil {
		switch strings.ToLower(strings.TrimSpace(resp.Status)) {
		case "completed":
			status = "COMPLETED"
		case "preempted":
			status = "PREEMPTED"
		case "rejected":
			status = "REJECTED"
		default:
			status = "FAILED"
		}
	}
	s.mu.RLock()
	nodeID := s.nodeConfig.NodeID
	prefBackend := s.gpuConfig.PreferredBackend
	s.mu.RUnlock()

	prof, _ := s.node.GPUProfile()
	backend := "CPU"
	if prof.CUDASupported && (prefBackend == gpu.BackendCUDA || prefBackend == "") {
		backend = "CUDA Tier 3"
	} else if prof.DirectMLSupported {
		backend = "DirectML Tier 3"
	}
	stageDAG := "LOCAL_GPU_EXEC"
	runnerLabel := "ONNX Runner"
	if resp.Simulated {
		stageDAG = "LOCAL_GPU_SIMULATION"
		runnerLabel = "Simulated ONNX Runner"
		backend += " (Simulated)"
	}

	exitCode := resp.ExitCode
	taskErr := resp.Error
	if err != nil && taskErr == "" {
		taskErr = err.Error()
	}

	s.addTask(ClusterTask{
		JobID:          req.JobID,
		Title:          strings.TrimSpace(body.Title),
		ClassAd:        fmt.Sprintf("%s && Task == %q", runnerLabel, body.TaskType),
		TargetMatch:    fmt.Sprintf("Matched -> %s (%s)", nodeID, backend),
		StageDAG:       stageDAG,
		Priority:       "P0 CRITICAL",
		Status:         status,
		DurationMs:     durMs,
		Timestamp:      time.Now().Format("15:04:05"),
		ExitCode:       &exitCode,
		Loss:           resp.Loss,
		CheckpointBlob: resp.CheckpointBlob,
		Diagnostic:     resp.DiagnosticMessage,
		Error:          taskErr,
		Simulated:      resp.Simulated,
	})

	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "resp": resp})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *ServerState) tryLazyAttachDocker(ctx context.Context, localNodeID string) bool {
	if s.node.HasCodeExecutor() {
		return true
	}
	s.mu.RLock()
	enabled := s.codeExecEnabled
	s.mu.RUnlock()
	if !enabled {
		return false
	}

	s.dockerInitMu.Lock()
	defer s.dockerInitMu.Unlock()
	if s.node.HasCodeExecutor() {
		return true
	}
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := codeexec.CheckDocker(checkCtx); err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.codeExecEnabled {
		return false
	}
	if s.node.HasCodeExecutor() {
		return true
	}
	allowedPeers := append([]string(nil), s.codeExecAllowlist...)
	s.node.SetCodeExecutor(codeexec.NewDockerExecutor(codeexec.Config{
		DefaultTimeout: 10 * time.Second,
		MaxTimeout:     time.Duration(codeexec.MaxTimeoutSeconds) * time.Second,
		MaxConcurrent:  2,
		OwnerID:        localNodeID,
	}), allowedPeers...)
	return true
}

func (s *ServerState) isPeerConnected(peerID string) bool {
	return slices.Contains(s.node.GetConnectedPeers(), peerID)
}

func (s *ServerState) handleCodeRun(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		Title    string `json:"title"`
		PeerID   string `json:"peer_id"`
		Language string `json:"language"`
		Source   string `json:"source"`
		Stdin    string `json:"stdin"`
		Timeout  int    `json:"timeout"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Source) == "" {
		http.Error(w, "language and source required", http.StatusBadRequest)
		return
	}

	if body.Timeout == 0 {
		body.Timeout = 10
	} else if body.Timeout < 0 || body.Timeout > codeexec.MaxTimeoutSeconds {
		http.Error(w, fmt.Sprintf("timeout must be between 1 and %d seconds", codeexec.MaxTimeoutSeconds), http.StatusBadRequest)
		return
	}

	req := codeexec.Request{
		JobID:          "code-" + uuid.New().String()[:8],
		Language:       body.Language,
		Source:         body.Source,
		Stdin:          body.Stdin,
		TimeoutSeconds: body.Timeout,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(body.Timeout+15)*time.Second)
	defer cancel()

	startRun := time.Now()

	s.mu.RLock()
	localNodeID := s.nodeConfig.NodeID
	s.mu.RUnlock()

	// If local node or local worker is selected:
	if body.PeerID == "local" || body.PeerID == localNodeID || body.PeerID == "" {
		if !s.node.HasCodeExecutor() && !s.tryLazyAttachDocker(ctx, localNodeID) {
			errMsg := "Docker is not available or code execution is disabled on this worker. Start Docker Desktop (WSL2 backend) to execute Tier 2 containers locally, or target a connected fleet peer."
			exitCode := -1
			s.addTask(ClusterTask{
				JobID:       req.JobID,
				Title:       strings.TrimSpace(body.Title),
				ClassAd:     fmt.Sprintf("SandboxTier == Tier2 && Lang == %q", body.Language),
				TargetMatch: fmt.Sprintf("Matched -> %s (Local)", localNodeID),
				StageDAG:    "CONTAINER_EXEC",
				Priority:    "P1 HIGH",
				Status:      "FAILED (NO_DOCKER)",
				DurationMs:  0,
				Timestamp:   time.Now().Format("15:04:05"),
				ExitCode:    &exitCode,
				Error:       errMsg,
			})
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"job_id":      req.JobID,
				"language":    body.Language,
				"exit_code":   -1,
				"duration_ms": 0,
				"error":       errMsg,
			})
			return
		}

		resp, err := s.node.ExecuteCodeLocal(ctx, req)
		durMs := time.Since(startRun).Milliseconds()
		taskStatus := "COMPLETED"
		if err != nil || resp.ExitCode != 0 {
			taskStatus = "FAILED"
		}
		exitCode := resp.ExitCode
		taskErr := resp.Error
		if err != nil && taskErr == "" {
			taskErr = err.Error()
		}
		s.addTask(ClusterTask{
			JobID:       req.JobID,
			Title:       strings.TrimSpace(body.Title),
			ClassAd:     fmt.Sprintf("SandboxTier == Tier2 && Lang == %q", body.Language),
			TargetMatch: fmt.Sprintf("Matched -> %s (Local)", localNodeID),
			StageDAG:    "CONTAINER_EXEC",
			Priority:    "P1 HIGH",
			Status:      taskStatus,
			DurationMs:  durMs,
			Timestamp:   time.Now().Format("15:04:05"),
			Stdout:      capTaskOutput(resp.Stdout),
			Stderr:      capTaskOutput(resp.Stderr),
			ExitCode:    &exitCode,
			Error:       taskErr,
		})

		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "resp": resp})
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Remote peer execution over WebRTC DataChannel.
	// If peer is in the fleet but not yet connected via WebRTC, auto-connect on-demand.
	if !s.isPeerConnected(body.PeerID) {
		s.Broadcast("P2P_CONNECT", body.PeerID, fmt.Sprintf("Auto-establishing direct WebRTC link with %s via coordinator...", body.PeerID), nil)
		connectCtx, cancelConnect := context.WithTimeout(ctx, 10*time.Second)
		_, err := s.node.ConnectPeer(connectCtx, body.PeerID)
		cancelConnect()
		if err != nil {
			errMsg := fmt.Sprintf("Failed to auto-connect P2P WebRTC link with %s: %v", body.PeerID, err)
			exitCode := -1
			s.addTask(ClusterTask{
				JobID:       req.JobID,
				Title:       strings.TrimSpace(body.Title),
				ClassAd:     fmt.Sprintf("SandboxTier == Tier2 && Lang == %q", body.Language),
				TargetMatch: fmt.Sprintf("Matched -> %s", body.PeerID),
				StageDAG:    "CONTAINER_EXEC",
				Priority:    "P1 HIGH",
				Status:      "FAILED (P2P_CONNECT)",
				DurationMs:  time.Since(startRun).Milliseconds(),
				Timestamp:   time.Now().Format("15:04:05"),
				ExitCode:    &exitCode,
				Error:       errMsg,
			})
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"job_id":      req.JobID,
				"language":    body.Language,
				"exit_code":   -1,
				"duration_ms": 0,
				"error":       errMsg,
			})
			return
		}
		s.Broadcast("P2P_CONNECTED", body.PeerID, fmt.Sprintf("Direct WebRTC link active with %s. Dispatching task...", body.PeerID), nil)
	}

	resp, err := s.node.ExecuteRemoteCode(ctx, body.PeerID, req)
	durMs := time.Since(startRun).Milliseconds()
	taskStatus := "COMPLETED"
	if err != nil || resp.ExitCode != 0 {
		taskStatus = "FAILED"
	}
	exitCode := resp.ExitCode
	taskErr := resp.Error
	if err != nil && taskErr == "" {
		taskErr = err.Error()
	}
	s.addTask(ClusterTask{
		JobID:       req.JobID,
		Title:       strings.TrimSpace(body.Title),
		ClassAd:     fmt.Sprintf("SandboxTier == Tier2 && Lang == %q", body.Language),
		TargetMatch: fmt.Sprintf("Matched -> %s", body.PeerID),
		StageDAG:    "CONTAINER_EXEC",
		Priority:    "P1 HIGH",
		Status:      taskStatus,
		DurationMs:  durMs,
		Timestamp:   time.Now().Format("15:04:05"),
		Stdout:      capTaskOutput(resp.Stdout),
		Stderr:      capTaskOutput(resp.Stderr),
		ExitCode:    &exitCode,
		Error:       taskErr,
	})

	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "resp": resp})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *ServerState) handleShellExec(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		PeerID  string `json:"peer_id"`
		Command string `json:"command"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Command) == "" {
		http.Error(w, "command required", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if body.PeerID == "all" {
		res := s.node.ExecuteRemoteCommandAll(ctx, remoteshell.ShellRequest{
			Command:   body.Command,
			ShellType: remoteshell.ShellAuto,
		})
		writeJSON(w, http.StatusOK, map[string]any{"results": res})
		return
	}

	s.mu.RLock()
	enabled := s.localShellEnabled
	nodeID := s.nodeConfig.NodeID
	s.mu.RUnlock()

	if body.PeerID == "local" || body.PeerID == nodeID || body.PeerID == "" {
		if !enabled {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "local shell execution is disabled (start with -enable-local-shell to opt in)"})
			return
		}
		executor := s.localShellExec
		if executor == nil {
			executor = remoteshell.NewSystemExecutor()
		}
		res := executor.Execute(ctx, remoteshell.ShellRequest{
			Command:   body.Command,
			ShellType: remoteshell.ShellAuto,
		})
		writeJSON(w, http.StatusOK, res)
		return
	}

	// If remote peer is not yet connected via WebRTC, auto-connect on-demand.
	if !s.isPeerConnected(body.PeerID) {
		s.Broadcast("P2P_CONNECT", body.PeerID, fmt.Sprintf("Auto-establishing direct WebRTC link with %s for shell command...", body.PeerID), nil)
		connectCtx, cancelConnect := context.WithTimeout(ctx, 10*time.Second)
		_, err := s.node.ConnectPeer(connectCtx, body.PeerID)
		cancelConnect()
		if err != nil {
			writeJSON(w, http.StatusBadGateway, remoteshell.ShellResponse{
				ExitCode: -1,
				Error:    fmt.Sprintf("Failed to auto-connect P2P WebRTC link with %s: %v", body.PeerID, err),
			})
			return
		}
		s.Broadcast("P2P_CONNECTED", body.PeerID, fmt.Sprintf("Direct WebRTC link active with %s. Executing shell...", body.PeerID), nil)
	}

	res, err := s.node.ExecuteRemoteCommand(ctx, body.PeerID, remoteshell.ShellRequest{
		Command:   body.Command,
		ShellType: remoteshell.ShellAuto,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "res": res})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *ServerState) handleStorageBlobs(w http.ResponseWriter, r *http.Request) {
	blobs, err := s.node.ListBlobs()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	type enrichedBlob struct {
		ID        string    `json:"id"`
		Size      int64     `json:"size"`
		SizeBytes int64     `json:"size_bytes"`
		ModTime   time.Time `json:"mod_time"`
		CreatedAt time.Time `json:"created_at"`
	}
	enriched := make([]enrichedBlob, 0, len(blobs))
	for _, b := range blobs {
		enriched = append(enriched, enrichedBlob{
			ID:        b.ID,
			Size:      b.Size,
			SizeBytes: b.Size,
			ModTime:   b.ModTime,
			CreatedAt: b.ModTime,
		})
	}
	usage := s.node.StorageUsage()
	writeJSON(w, http.StatusOK, map[string]any{"blobs": enriched, "usage": usage})
}

func (s *ServerState) handleStorageGet(w http.ResponseWriter, r *http.Request) {
	blobID := r.URL.Query().Get("id")
	if blobID == "" {
		http.Error(w, "blob id required", http.StatusBadRequest)
		return
	}

	stat, statErr := s.node.StatBlob(blobID)
	if statErr != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": statErr.Error()})
		return
	}

	reader, err := s.node.GetBlob(blobID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	defer reader.Close()

	// Read up to 512 KiB for viewer preview (+1 sentinel byte to detect truncation)
	const maxPreviewBytes = 512 * 1024
	buf := make([]byte, maxPreviewBytes+1)
	n, readErr := io.ReadFull(reader, buf)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": fmt.Sprintf("failed to read blob: %v", readErr)})
		return
	}
	truncated := false
	if n > maxPreviewBytes {
		truncated = true
		n = maxPreviewBytes
	}

	preview := buf[:n]
	encoding := "utf-8"
	var content string
	if !utf8.Valid(preview) || bytes.ContainsRune(preview, 0) {
		encoding = "base64"
		content = base64.StdEncoding.EncodeToString(preview)
	} else {
		content = string(preview)
	}

	verified, verifyErr := s.node.VerifyBlob(blobID)
	isValid := verified && verifyErr == nil

	writeJSON(w, http.StatusOK, map[string]any{
		"blob_id":       blobID,
		"content":       content,
		"encoding":      encoding,
		"size":          stat.Size,
		"size_bytes":    stat.Size,
		"preview_bytes": n,
		"truncated":     truncated,
		"verified":      isValid,
		"valid":         isValid,
	})
}

func (s *ServerState) handleStoragePut(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	var body struct {
		Content  *string `json:"content"`
		Encoding string  `json:"encoding"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Content == nil {
		http.Error(w, "content required", http.StatusBadRequest)
		return
	}

	var data []byte
	switch strings.ToLower(strings.TrimSpace(body.Encoding)) {
	case "", "utf-8", "utf8":
		data = []byte(*body.Content)
	case "base64":
		decoded, err := base64.StdEncoding.DecodeString(*body.Content)
		if err != nil {
			http.Error(w, "invalid base64 content", http.StatusBadRequest)
			return
		}
		data = decoded
	default:
		http.Error(w, "encoding must be \"utf-8\" or \"base64\"", http.StatusBadRequest)
		return
	}

	// Compute real SHA-256 hash as blobID (64 hex characters)
	h := sha256.Sum256(data)
	blobID := hex.EncodeToString(h[:])
	size, err := s.node.PutBlob(blobID, bytes.NewReader(data))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	s.Broadcast("storage_put", "", fmt.Sprintf("Stored blob %s (%d bytes)", blobID, size), map[string]any{
		"blob_id":    blobID,
		"size":       size,
		"size_bytes": size,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"blob_id":    blobID,
		"size":       size,
		"size_bytes": size,
	})
}

func (s *ServerState) handleStorageDel(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		BlobID string `json:"blob_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.BlobID) == "" {
		http.Error(w, "blob_id required", http.StatusBadRequest)
		return
	}

	err := s.node.DeleteBlob(body.BlobID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	s.Broadcast("storage_del", "", fmt.Sprintf("Deleted blob %s", body.BlobID), body.BlobID)
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "blob_id": body.BlobID})
}

func (s *ServerState) handleStorageScrub(w http.ResponseWriter, r *http.Request) {
	corrupted, err := s.node.Scrub()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "complete", "corrupted": corrupted})
}

func resolveSamplesDir(cwdDir, exePath string) string {
	cwdSamples := filepath.Join(cwdDir, "samples")
	if info, err := os.Stat(cwdSamples); err == nil && info.IsDir() {
		return cwdSamples
	}
	if exePath != "" {
		exeDir := filepath.Dir(exePath)
		candidates := []string{
			filepath.Join(exeDir, "..", "samples"),
			filepath.Join(exeDir, "samples"),
		}
		for _, cand := range candidates {
			if cInfo, cErr := os.Stat(cand); cErr == nil && cInfo.IsDir() {
				return cand
			}
		}
	}
	return cwdSamples
}

func (s *ServerState) handleSamples(w http.ResponseWriter, r *http.Request) {
	type SampleItem struct {
		Name     string `json:"name"`
		Category string `json:"category"`
		Language string `json:"language"`
		Content  string `json:"content"`
	}

	samples := []SampleItem{}

	cwd, _ := os.Getwd()
	exePath, _ := os.Executable()
	samplesDir := resolveSamplesDir(cwd, exePath)

	// Dynamically scan samples/ directory recursively
	_ = filepath.Walk(samplesDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}

		rel, relErr := filepath.Rel(samplesDir, path)
		relSlash := ""
		if relErr == nil {
			relSlash = filepath.ToSlash(rel)
		}

		ext := strings.ToLower(filepath.Ext(path))
		var lang, cat string

		switch ext {
		case ".py":
			lang = "python"
			if strings.HasPrefix(relSlash, "security/") {
				cat = "Security (O2)"
			} else {
				cat = "Python Container (O2)"
			}
		case ".c":
			lang = "c"
			cat = "C Container (O2)"
		case ".cpp", ".cc":
			lang = "cpp"
			cat = "C++ Container (O2)"
		case ".cu":
			lang = "cuda"
			cat = "GPU Kernel (O3)"
		case ".json":
			lang = "json"
			if strings.HasPrefix(relSlash, "gpu/") {
				cat = "GPU Model (O3)"
			} else {
				cat = "Sample Data"
			}
		case ".txt":
			lang = "text"
			cat = "Sample Data"
		default:
			return nil
		}

		data, readErr := os.ReadFile(path)
		if readErr == nil {
			samples = append(samples, SampleItem{
				Name:     filepath.Base(path),
				Category: cat,
				Language: lang,
				Content:  string(data),
			})
		}
		return nil
	})

	writeJSON(w, http.StatusOK, map[string]any{"samples": samples})
}

func (s *ServerState) handleEventsWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(wsReadLimitBytes)
	_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	client := &wsClient{
		conn: conn,
		send: make(chan EventMessage, wsSendBufferCap),
	}

	s.wsMu.Lock()
	backlog := make([]EventMessage, len(s.eventLog))
	copy(backlog, s.eventLog)
	var lastBacklogSeq uint64
	if len(backlog) > 0 {
		lastBacklogSeq = backlog[len(backlog)-1].Seq
	}
	s.wsClients[client] = true
	s.wsMu.Unlock()

	defer s.removeWSClient(client)

	// Dedicated writer goroutine drains backlog in order, then live events + periodic pings.
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer s.removeWSClient(client)

		for _, evt := range backlog {
			if client.closed.Load() {
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.WriteJSON(evt); err != nil {
				return
			}
		}

		ticker := time.NewTicker(wsPingPeriod)
		defer ticker.Stop()

		for {
			select {
			case evt, ok := <-client.send:
				if !ok {
					return
				}
				if evt.Seq <= lastBacklogSeq {
					continue
				}
				_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
				if err := conn.WriteJSON(evt); err != nil {
					return
				}
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteWait)); err != nil {
					return
				}
			}
		}
	}()

	// Read pump to detect close and trigger pong handler updates.
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
	s.removeWSClient(client)
	<-writerDone
}
