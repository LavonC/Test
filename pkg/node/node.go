// Package node implements the Objective 1 UniCompute peer node combining storage, signaling, NAT, and WebRTC transport.
package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
	"github.com/unicompute/obj1/pkg/blobstore"
	"github.com/unicompute/obj1/pkg/codeexec"
	"github.com/unicompute/obj1/pkg/gpu"
	"github.com/unicompute/obj1/pkg/instrumentation"
	"github.com/unicompute/obj1/pkg/nat"
	"github.com/unicompute/obj1/pkg/protocol"
	"github.com/unicompute/obj1/pkg/remoteshell"
	"github.com/unicompute/obj1/pkg/signaling"
	"github.com/unicompute/obj1/pkg/transport"
)

const (
	DefaultMaxUnsolicitedChunkBytesPerPeer int64 = 64 * 1024 * 1024 // 64 MiB cap per peer
	maxIncomingJobSlots                          = 8
)

var _ Substrate = (*Node)(nil)

// NodeConfig specifies configuration parameters for an Objective 1 Peer Node.
type NodeConfig struct {
	NodeID                          string
	PoolID                          string
	StorageDir                      string
	StorageQuota                    int64 // Quota in bytes
	SignalingURL                    string
	AuthToken                       string // Cluster auth secret token
	STUNServersV4                   []string
	STUNServersV6                   []string
	TURNServers                     []transport.TURNServerConfig
	EnableRemoteShell               bool     // Opt-in gate for remote shell execution
	ShellAllowlist                  []string // Explicit peer IDs allowed to execute shell commands
	AllowUnsolicitedChunks          bool     // Explicit opt-in for unsolicited OnChunkReceived disk writes (default false = fail-closed)
	MaxUnsolicitedChunkBytesPerPeer int64    // Per-peer byte cap for unsolicited chunk writes (default 64 MiB)
	AllowPublicBlobFetch            bool     // Allow any connected peer to fetch blobs via OnChunkRequest when BlobFetchAllowlist is empty
	BlobFetchAllowlist              []string // Explicit peer IDs allowed to fetch blobs; when non-empty, restricts fetches exclusively to listed peers regardless of AllowPublicBlobFetch
}

type pendingShellResult struct {
	peerID string
	ch     chan remoteshell.ShellResponse
}

// Node represents a full Objective 1 peer node combining storage substrate,
// NAT classification, WebRTC P2P transport, relay fallback, and path instrumentation.
type Node struct {
	mu                sync.RWMutex
	cfg               NodeConfig
	store             blobstore.Store
	transport         *transport.Manager
	signaling         *signaling.Client
	classifier        *nat.Classifier
	natReport         *nat.NATReport
	tracker           *instrumentation.Tracker
	privKey           ed25519.PrivateKey
	unsolicitedBytes  map[string]int64
	unsolicitedOwners map[string]string
	unsolicitedSizes  map[string]int64

	onChunkRecv  func(peerID, chunkID string, size int64)
	onStreamMsg  func(peerID string, data []byte)
	onPeerConn   func(peerID string)
	onPeerDisc   func(peerID string)
	onGPUPreempt func(jobID, reason string)

	fleetNodes       map[string]bool
	blobFetchAllowed map[string]struct{}
	onFleetPeerJoin  func(peerID string)
	onFleetPeerLeft  func(peerID string)

	shellExecutor     remoteshell.Executor
	shellAllowedPeers map[string]struct{}
	codeExecutor      codeexec.Executor
	codeAllowedPeers  map[string]struct{}
	pendingCodeMu     sync.Mutex
	pendingCode       map[string]pendingCodeResult
	pendingExecsMu    sync.Mutex
	pendingExecs      map[string]pendingShellResult
	incomingJobSlots  chan struct{}
	gpuManager        *gpu.Manager

	started      bool
	closed       bool
	reconnectSeq uint64
	ctx          context.Context
	cancel  context.CancelFunc
}

// NewNode initializes a new Objective 1 peer storage node.
func NewNode(cfg NodeConfig) (*Node, error) {
	if cfg.NodeID == "" {
		return nil, errors.New("node ID is required")
	}
	if cfg.StorageDir == "" {
		return nil, errors.New("storage directory is required")
	}

	// 1. Initialize BlobStore with quota accounting
	store, err := blobstore.NewDiskBlobStore(blobstore.Config{
		RootDir:    cfg.StorageDir,
		QuotaBytes: cfg.StorageQuota,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to init blobstore: %w", err)
	}

	privKey, err := loadOrCreateIdentityKey(filepath.Join(cfg.StorageDir, "node_identity.key"))
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("failed to init node identity key: %w", err)
	}

	tracker := instrumentation.NewTracker()
	classifier := nat.NewClassifier(cfg.STUNServersV4, cfg.STUNServersV6)

	shellAllowed := make(map[string]struct{}, len(cfg.ShellAllowlist))
	for _, id := range cfg.ShellAllowlist {
		id = strings.TrimSpace(id)
		if id != "" {
			shellAllowed[id] = struct{}{}
		}
	}

	blobFetchAllowed := make(map[string]struct{}, len(cfg.BlobFetchAllowlist))
	for _, id := range cfg.BlobFetchAllowlist {
		id = strings.TrimSpace(id)
		if id != "" {
			blobFetchAllowed[id] = struct{}{}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	n := &Node{
		cfg:               cfg,
		store:             store,
		privKey:           privKey,
		tracker:           tracker,
		classifier:        classifier,
		unsolicitedBytes:  make(map[string]int64),
		unsolicitedOwners: make(map[string]string),
		unsolicitedSizes:  make(map[string]int64),
		fleetNodes:        make(map[string]bool),
		blobFetchAllowed:  blobFetchAllowed,
		shellExecutor:     remoteshell.NewSystemExecutor(),
		shellAllowedPeers: shellAllowed,
		codeAllowedPeers:  make(map[string]struct{}),
		pendingCode:       make(map[string]pendingCodeResult),
		pendingExecs:      make(map[string]pendingShellResult),
		incomingJobSlots:  make(chan struct{}, maxIncomingJobSlots),
		ctx:               ctx,
		cancel:            cancel,
	}

	return n, nil
}

// ensureTransportLocked initializes the WebRTC transport manager if nil.
// Caller must hold n.mu.
func (n *Node) ensureTransportLocked() (*transport.Manager, error) {
	if n.transport != nil {
		return n.transport, nil
	}

	stunList := append([]string(nil), n.cfg.STUNServersV4...)
	if len(n.cfg.STUNServersV6) > 0 {
		stunList = append(stunList, n.cfg.STUNServersV6...)
	}

	tm, err := transport.NewManager(transport.Config{
		NodeID:        n.cfg.NodeID,
		STUNServers:   stunList,
		TURNServers:   n.cfg.TURNServers,
		PrivateKey:    n.privKey,
		IsBehindCGNAT: n.natReport != nil && n.natReport.IsBehindCGNAT,
		ChunkTempDir:  filepath.Join(n.cfg.StorageDir, "tmp"),
		StorageDir:    n.cfg.StorageDir,
	}, n.signaling, n.tracker)
	if err != nil {
		return nil, fmt.Errorf("failed to create transport manager: %w", err)
	}
	tm.SetOnNewConnection(n.bindIncomingPeerConnection)
	n.transport = tm
	return tm, nil
}

// Start boots the node, classifies NAT, registers with signaling, and initializes P2P transport.
func (n *Node) Start(ctx context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.started {
		return nil
	}

	// 1. Run dual-stack NAT and CGNAT classification
	natCtx, cancelNAT := context.WithTimeout(ctx, 3*time.Second)
	report, err := n.classifier.Classify(natCtx)
	cancelNAT()
	if err != nil || report == nil {
		report = &nat.NATReport{
			NATType:   nat.NATTypeUnknown,
			Timestamp: time.Now(),
		}
	}
	n.natReport = report

	// 2. Always initialize WebRTC P2P Transport Manager before dialing signaling
	// so any TURN servers returned during MsgRegisterAck can be wired immediately.
	tm, err := n.ensureTransportLocked()
	if err != nil {
		return err
	}

	// 3. Connect to signaling hub (if URL provided)
	// Release n.mu around dialing because NewClientAsyncWithKey invokes the
	// handler synchronously on MsgRegisterAck, and handleSignalingEnvelope acquires n.mu.RLock().
	var sigErr error
	if n.cfg.SignalingURL != "" {
		sigURL := n.cfg.SignalingURL
		nodeID := n.cfg.NodeID
		privKey := n.privKey
		authToken := n.cfg.AuthToken
		n.mu.Unlock()
		sigClient, err := signaling.NewClientAsyncWithKey(sigURL, nodeID, privKey, n.handleSignalingEnvelope, authToken)
		n.mu.Lock()
		if n.closed {
			if sigClient != nil {
				_ = sigClient.Close()
			}
			return errors.New("node is closed")
		}
		if n.started {
			if sigClient != nil {
				_ = sigClient.Close()
			}
			return nil
		}
		if sigClient != nil {
			n.signaling = sigClient
			if tm != nil {
				tm.SetSignalingClient(sigClient)
				if sigTURNs := sigClient.TURNServers(); len(sigTURNs) > 0 {
					turns := make([]transport.TURNServerConfig, 0, len(sigTURNs))
					for _, ts := range sigTURNs {
						turns = append(turns, transport.TURNServerConfig{
							URL:        ts.URL,
							Username:   ts.Username,
							Credential: ts.Credential,
						})
					}
					tm.SetDynamicTURNServers(turns)
				}
			}
		}
		if err != nil {
			// Invariant CP-1: Signaling failure must not prevent transport/local initialization;
			// capture warning/error to return after transport setup.
			sigErr = fmt.Errorf("failed to connect to signaling hub: %w", err)
		}
	}

	n.started = true
	return sigErr
}

func (n *Node) handleSignalingEnvelope(env protocol.Envelope) {
	if env.Type == protocol.MsgRegisterAck {
		var ack protocol.RegisterAckPayload
		if json.Unmarshal(env.Payload, &ack) == nil && ack.Error == "" && len(ack.TURNServers) > 0 {
			turns := make([]transport.TURNServerConfig, 0, len(ack.TURNServers))
			for _, ts := range ack.TURNServers {
				turns = append(turns, transport.TURNServerConfig{
					URL:        ts.URL,
					Username:   ts.Username,
					Credential: ts.Credential,
				})
			}
			n.mu.RLock()
			tm := n.transport
			n.mu.RUnlock()
			if tm != nil {
				tm.SetDynamicTURNServers(turns)
			}
		}
		return
	}

	if env.Type == protocol.MsgTURNRefreshAck {
		var ack protocol.TURNRefreshAckPayload
		if json.Unmarshal(env.Payload, &ack) == nil && ack.Error == "" {
			turns := make([]transport.TURNServerConfig, 0, len(ack.TURNServers))
			for _, ts := range ack.TURNServers {
				turns = append(turns, transport.TURNServerConfig{
					URL:        ts.URL,
					Username:   ts.Username,
					Credential: ts.Credential,
				})
			}
			n.mu.RLock()
			tm := n.transport
			n.mu.RUnlock()
			if tm != nil {
				tm.SetDynamicTURNServers(turns)
			}
		}
		return
	}

	if env.Type == protocol.MsgPeerJoined {
		var p protocol.PeerEventPayload
		_ = json.Unmarshal(env.Payload, &p)
		if p.NodeID != "" && p.NodeID != n.cfg.NodeID {
			n.mu.Lock()
			n.fleetNodes[p.NodeID] = true
			cb := n.onFleetPeerJoin
			n.mu.Unlock()
			if cb != nil {
				cb(p.NodeID)
			}
		}
		return
	}

	if env.Type == protocol.MsgPeerLeft {
		var p protocol.PeerEventPayload
		_ = json.Unmarshal(env.Payload, &p)
		if p.NodeID != "" {
			n.mu.Lock()
			delete(n.fleetNodes, p.NodeID)
			cb := n.onFleetPeerLeft
			n.mu.Unlock()
			if cb != nil {
				cb(p.NodeID)
			}
		}
		return
	}

	if env.Type == protocol.MsgPeerListResponse {
		var list protocol.PeerListPayload
		if json.Unmarshal(env.Payload, &list) == nil {
			n.mu.Lock()
			fresh := make(map[string]bool, len(list.Nodes))
			for _, id := range list.Nodes {
				if id != n.cfg.NodeID {
					fresh[id] = true
				}
			}
			n.fleetNodes = fresh
			n.mu.Unlock()
		}
		return
	}

	n.mu.RLock()
	tm := n.transport
	n.mu.RUnlock()

	if tm != nil {
		_ = tm.HandleSignalingEnvelope(env)
	}
}

func (n *Node) bindIncomingPeerConnection(pc *transport.PeerConnection) {
	peerID := pc.RemotePeerID

	var connOnce sync.Once
	var discOnce sync.Once
	pc.SetOnStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			connOnce.Do(func() {
				n.mu.RLock()
				cb := n.onPeerConn
				n.mu.RUnlock()
				if cb != nil {
					cb(peerID)
				}
			})
			return
		}
		if state == webrtc.PeerConnectionStateDisconnected ||
			state == webrtc.PeerConnectionStateFailed ||
			state == webrtc.PeerConnectionStateClosed {
			discOnce.Do(func() {
				n.mu.RLock()
				cb := n.onPeerDisc
				n.mu.RUnlock()
				if cb != nil {
					cb(peerID)
				}
			})
		}
	})

	pc.SetOnChunkRequest(func(chunkID string) {
		n.mu.RLock()
		allowPublic := n.cfg.AllowPublicBlobFetch
		hasAllowlist := len(n.blobFetchAllowed) > 0
		_, inAllowlist := n.blobFetchAllowed[peerID]
		_, wildcard := n.blobFetchAllowed["*"]
		n.mu.RUnlock()
		authorized := allowPublic
		if hasAllowlist {
			authorized = inAllowlist || wildcard
		}
		if !authorized {
			_ = pc.SendChunkError(chunkID, "blob fetch not authorized")
			return
		}

		stat, err := n.store.Stat(chunkID)
		if err != nil {
			_ = pc.SendChunkError(chunkID, err.Error())
			return
		}
		rc, err := n.store.Get(chunkID)
		if err != nil {
			_ = pc.SendChunkError(chunkID, err.Error())
			return
		}
		defer rc.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = pc.SendChunk(ctx, chunkID, rc, stat.Size)
	})

	pc.SetOnUnsolicitedChunkStart(func(chunkID string, totalSize uint64) error {
		n.mu.RLock()
		allowed := n.cfg.AllowUnsolicitedChunks
		capBytes := n.cfg.MaxUnsolicitedChunkBytesPerPeer
		if capBytes <= 0 {
			capBytes = DefaultMaxUnsolicitedChunkBytesPerPeer
		}
		used := n.unsolicitedBytes[peerID]
		n.mu.RUnlock()
		if !allowed || used+int64(totalSize) > capBytes {
			return errors.New("unsolicited chunk rejected")
		}
		return nil
	})

	pc.SetOnChunkFileReceived(func(chunkID string, filePath string, size int64) {
		defer os.Remove(filePath)

		alreadyHas := n.store.Has(chunkID)
		n.mu.Lock()
		allowed := n.cfg.AllowUnsolicitedChunks
		capBytes := n.cfg.MaxUnsolicitedChunkBytesPerPeer
		if capBytes <= 0 {
			capBytes = DefaultMaxUnsolicitedChunkBytesPerPeer
		}
		used := n.unsolicitedBytes[peerID]
		if !allowed || (!alreadyHas && used+size > capBytes) {
			n.mu.Unlock()
			_ = pc.SendChunkError(chunkID, "unsolicited chunk rejected")
			return
		}
		reserved := false
		if !alreadyHas {
			n.unsolicitedBytes[peerID] = used + size
			reserved = true
		}
		n.mu.Unlock()

		f, err := os.Open(filePath)
		if err != nil {
			if reserved {
				n.mu.Lock()
				if n.unsolicitedBytes[peerID] >= size {
					n.unsolicitedBytes[peerID] -= size
				} else {
					n.unsolicitedBytes[peerID] = 0
				}
				n.mu.Unlock()
			}
			_ = pc.SendChunkError(chunkID, err.Error())
			return
		}

		// Stream directly from temp file into local blob store and commit
		_, putErr := n.store.Put(chunkID, f)
		_ = f.Close()
		if putErr != nil {
			if reserved {
				n.mu.Lock()
				if n.unsolicitedBytes[peerID] >= size {
					n.unsolicitedBytes[peerID] -= size
				} else {
					n.unsolicitedBytes[peerID] = 0
				}
				n.mu.Unlock()
			}
			_ = pc.SendChunkError(chunkID, putErr.Error())
			return
		}

		if reserved {
			normKey := strings.ToLower(chunkID)
			n.mu.Lock()
			n.unsolicitedOwners[normKey] = peerID
			n.unsolicitedSizes[normKey] = size
			n.mu.Unlock()
		}

		// Send DataMsgChunkAck (0x13) strictly after blobstore.Put commits
		_ = pc.SendChunkAck(chunkID)

		n.mu.RLock()
		cb := n.onChunkRecv
		n.mu.RUnlock()
		if cb != nil {
			cb(peerID, chunkID, size)
		}
	})

	pc.SetOnStreamMessage(func(data []byte) {
		if n.handleInternalStreamMessage(peerID, data) {
			return
		}

		n.mu.RLock()
		cb := n.onStreamMsg
		n.mu.RUnlock()
		if cb != nil {
			cb(peerID, data)
		}
	})
}

// ConnectPeer establishes a direct or relayed WebRTC data plane connection to a target peer.
func (n *Node) ConnectPeer(ctx context.Context, targetPeerID string) (*transport.PeerConnection, error) {
	n.mu.RLock()
	tm := n.transport
	n.mu.RUnlock()

	if tm == nil {
		return nil, errors.New("node transport not started")
	}

	pc, err := tm.ConnectPeer(ctx, targetPeerID)
	if err != nil {
		return nil, err
	}

	return pc, nil
}

// TransferChunk streams a local chunk to a remote peer over WebRTC DataChannel.
func (n *Node) TransferChunk(ctx context.Context, peerID string, chunkID string) error {
	n.mu.RLock()
	tm := n.transport
	n.mu.RUnlock()

	if tm == nil {
		return errors.New("node transport not started")
	}

	conn, ok := tm.GetConnection(peerID)
	if !ok {
		return fmt.Errorf("no active connection to peer %s", peerID)
	}

	stat, err := n.store.Stat(chunkID)
	if err != nil {
		return fmt.Errorf("chunk %s not found in local store: %w", chunkID, err)
	}

	rc, err := n.store.Get(chunkID)
	if err != nil {
		return err
	}
	defer rc.Close()

	return conn.SendChunk(ctx, chunkID, rc, stat.Size)
}

// FetchChunk requests and receives a chunk from a remote peer, verifying SHA-256 and storing it.
func (n *Node) FetchChunk(ctx context.Context, peerID string, chunkID string, expectedSize int64) error {
	n.mu.RLock()
	tm := n.transport
	n.mu.RUnlock()

	if tm == nil {
		return errors.New("node transport not started")
	}

	conn, ok := tm.GetConnection(peerID)
	if !ok {
		return fmt.Errorf("no active connection to peer %s", peerID)
	}

	// Register in-flight waiter, transmit chunk request (0x10), and stream response to temp file
	tmpPath, err := conn.FetchChunkToFile(ctx, chunkID, expectedSize)
	if err != nil {
		return fmt.Errorf("failed to fetch chunk %s: %w", chunkID, err)
	}
	defer os.Remove(tmpPath)

	f, err := os.Open(tmpPath)
	if err != nil {
		_ = conn.SendChunkError(chunkID, err.Error())
		return fmt.Errorf("failed to open fetched chunk %s: %w", chunkID, err)
	}

	// Commit to local store with SHA256 integrity check and quota accounting
	_, err = n.store.Put(chunkID, f)
	_ = f.Close()
	if err != nil {
		_ = conn.SendChunkError(chunkID, err.Error())
		return fmt.Errorf("failed to store fetched chunk %s: %w", chunkID, err)
	}

	_ = conn.SendChunkAck(chunkID)
	return nil
}

// SendStream transmits an execution log or out-of-band message across the stream DataChannel.
func (n *Node) SendStream(peerID string, data []byte) error {
	n.mu.RLock()
	tm := n.transport
	n.mu.RUnlock()

	if tm == nil {
		return errors.New("node transport not started")
	}

	conn, ok := tm.GetConnection(peerID)
	if !ok {
		return fmt.Errorf("no active connection to peer %s", peerID)
	}

	return conn.SendStreamMessage(data)
}

// handleInternalStreamMessage dispatches protocol-level messages such as remote shell execution.
func (n *Node) handleInternalStreamMessage(peerID string, data []byte) bool {
	if n.handleCodeStreamMessage(peerID, data) {
		return true
	}
	// 1. Remote Shell Request
	if bytes.HasPrefix(data, []byte(remoteshell.PrefixShellReq)) {
		req, err := remoteshell.DecodeRequest(data)
		if err != nil {
			return true
		}

		n.mu.RLock()
		enabled := n.cfg.EnableRemoteShell
		_, inAllowlist := n.shellAllowedPeers[peerID]
		_, wildcard := n.shellAllowedPeers["*"]
		exec := n.shellExecutor
		execCtx := n.ctx
		n.mu.RUnlock()

		if !enabled {
			n.sendShellErrorResponse(peerID, req.ExecID, "remote shell disabled on this node")
			return true
		}
		if !inAllowlist && !wildcard {
			n.sendShellErrorResponse(peerID, req.ExecID, "peer not in shell allowlist")
			return true
		}
		if exec == nil {
			n.sendShellErrorResponse(peerID, req.ExecID, "remote shell disabled on this node")
			return true
		}

		select {
		case n.incomingJobSlots <- struct{}{}:
		default:
			n.sendShellErrorResponse(peerID, req.ExecID, "worker overloaded: too many concurrent jobs")
			return true
		}

		go func() {
			defer func() { <-n.incomingJobSlots }()
			if execCtx == nil {
				execCtx = context.Background()
			}
			resp := exec.Execute(execCtx, req)
			respBytes, err := remoteshell.EncodeResponse(resp)
			if err != nil {
				log.Printf("[WARN] EncodeResponse shell response for %s failed: %v", peerID, err)
				return
			}
			if sendErr := n.SendStream(peerID, respBytes); sendErr != nil {
				log.Printf("[WARN] SendStream shell response to %s failed: %v", peerID, sendErr)
			}
		}()
		return true
	}

	// 2. Remote Shell Response
	if bytes.HasPrefix(data, []byte(remoteshell.PrefixShellResp)) {
		resp, err := remoteshell.DecodeResponse(data)
		if err != nil {
			return true
		}

		n.pendingExecsMu.Lock()
		pending, ok := n.pendingExecs[resp.ExecID]
		if ok && pending.peerID == peerID {
			delete(n.pendingExecs, resp.ExecID)
		} else {
			ok = false
		}
		n.pendingExecsMu.Unlock()

		if ok && pending.ch != nil {
			select {
			case pending.ch <- resp:
			default:
			}
		}
		return true
	}

	return false
}

func (n *Node) sendShellErrorResponse(peerID, execID, errMsg string) {
	errResp := remoteshell.ShellResponse{
		ExecID:   execID,
		ExitCode: -1,
		Error:    errMsg,
	}
	respBytes, err := remoteshell.EncodeResponse(errResp)
	if err != nil {
		log.Printf("[WARN] EncodeResponse shell error for %s failed: %v", peerID, err)
		return
	}
	if sendErr := n.SendStream(peerID, respBytes); sendErr != nil {
		log.Printf("[WARN] SendStream shell response to %s failed: %v", peerID, sendErr)
	}
}

// SetShellExecutor configures a custom shell executor for handling remote command execution.
func (n *Node) SetShellExecutor(exec remoteshell.Executor) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.shellExecutor = exec
}

// ExecuteRemoteCommand transmits a shell command execution request to a connected peer and awaits result.
func (n *Node) ExecuteRemoteCommand(ctx context.Context, peerID string, req remoteshell.ShellRequest) (remoteshell.ShellResponse, error) {
	if req.ExecID == "" {
		req.ExecID = "exec-" + uuid.New().String()[:8]
	}

	n.mu.RLock()
	tm := n.transport
	n.mu.RUnlock()

	if tm == nil {
		return remoteshell.ShellResponse{}, errors.New("node transport not started")
	}

	_, ok := tm.GetConnection(peerID)
	if !ok {
		return remoteshell.ShellResponse{}, fmt.Errorf("no active connection to peer %s", peerID)
	}

	respCh := make(chan remoteshell.ShellResponse, 1)

	n.pendingExecsMu.Lock()
	if n.pendingExecs == nil {
		n.pendingExecs = make(map[string]pendingShellResult)
	}
	if _, exists := n.pendingExecs[req.ExecID]; exists {
		n.pendingExecsMu.Unlock()
		return remoteshell.ShellResponse{}, fmt.Errorf("exec ID %q is already pending", req.ExecID)
	}
	n.pendingExecs[req.ExecID] = pendingShellResult{peerID: peerID, ch: respCh}
	n.pendingExecsMu.Unlock()

	defer func() {
		n.pendingExecsMu.Lock()
		delete(n.pendingExecs, req.ExecID)
		n.pendingExecsMu.Unlock()
	}()

	wireBytes, err := remoteshell.EncodeRequest(req)
	if err != nil {
		return remoteshell.ShellResponse{}, fmt.Errorf("failed to encode shell request: %w", err)
	}

	if err := n.SendStream(peerID, wireBytes); err != nil {
		return remoteshell.ShellResponse{}, fmt.Errorf("failed to send shell request to %s: %w", peerID, err)
	}

	timeout := 35 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs)*time.Millisecond + 5*time.Second
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return remoteshell.ShellResponse{
			ExecID:   req.ExecID,
			ExitCode: -1,
			Error:    ctx.Err().Error(),
		}, ctx.Err()
	case <-timer.C:
		return remoteshell.ShellResponse{
			ExecID:   req.ExecID,
			ExitCode: -1,
			Error:    "remote command execution response timed out",
		}, errors.New("remote execution timed out waiting for peer response")
	case resp := <-respCh:
		return resp, nil
	}
}

// ExecuteRemoteCommandAll executes the command across all active connected peers in parallel.
func (n *Node) ExecuteRemoteCommandAll(ctx context.Context, req remoteshell.ShellRequest) map[string]remoteshell.ShellResponse {
	peers := n.GetConnectedPeers()
	results := make(map[string]remoteshell.ShellResponse)
	if len(peers) == 0 {
		return results
	}

	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, p := range peers {
		wg.Add(1)
		go func(peerID string) {
			defer wg.Done()
			pReq := req
			pReq.ExecID = fmt.Sprintf("%s-%s", peerID, uuid.New().String()[:6])
			resp, err := n.ExecuteRemoteCommand(ctx, peerID, pReq)
			if err != nil && resp.Error == "" {
				resp.Error = err.Error()
				resp.ExitCode = -1
			}
			mu.Lock()
			results[peerID] = resp
			mu.Unlock()
		}(p)
	}

	wg.Wait()
	return results
}

// Store returns the underlying local blob store.
func (n *Node) Store() blobstore.Store {
	return n.store
}

// PutBlob writes a blob to the local substrate store.
func (n *Node) PutBlob(id string, r io.Reader) (int64, error) {
	return n.store.Put(id, r)
}

// GetBlob reads a blob from the local substrate store.
func (n *Node) GetBlob(id string) (io.ReadCloser, error) {
	return n.store.Get(id)
}

// HasBlob checks presence of a blob in the local substrate store.
func (n *Node) HasBlob(id string) bool {
	return n.store.Has(id)
}

// DeleteBlob removes a blob from the local substrate store.
func (n *Node) DeleteBlob(id string) error {
	err := n.store.Delete(id)
	if err != nil {
		return err
	}
	normKey := strings.ToLower(id)
	n.mu.Lock()
	if owner, ok := n.unsolicitedOwners[normKey]; ok {
		sz := n.unsolicitedSizes[normKey]
		delete(n.unsolicitedOwners, normKey)
		delete(n.unsolicitedSizes, normKey)
		if n.unsolicitedBytes[owner] >= sz {
			n.unsolicitedBytes[owner] -= sz
		} else {
			n.unsolicitedBytes[owner] = 0
		}
	}
	n.mu.Unlock()
	return nil
}

// StatBlob retrieves metadata for a local blob.
func (n *Node) StatBlob(id string) (blobstore.BlobInfo, error) {
	return n.store.Stat(id)
}

// ListBlobs lists all local blobs.
func (n *Node) ListBlobs() ([]blobstore.BlobInfo, error) {
	return n.store.List()
}

// VerifyBlob checks cryptographic SHA-256 integrity of a blob.
func (n *Node) VerifyBlob(id string) (bool, error) {
	return n.store.Verify(id)
}

// Scrub scans and verifies all local blobs against bitrot or tampering.
func (n *Node) Scrub() ([]string, error) {
	return n.store.Scrub()
}

// StorageUsage returns current quota and storage usage stats.
func (n *Node) StorageUsage() blobstore.StorageUsage {
	return n.store.Usage()
}

// NATReport returns the node's NAT and CGNAT classification report.
func (n *Node) NATReport() *nat.NATReport {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.natReport
}

// GetPathMetrics returns path telemetry for a connected peer.
func (n *Node) GetPathMetrics(peerID string) (instrumentation.PathMetrics, bool) {
	return n.tracker.GetMetrics(peerID)
}

// RecordPeerRTT updates the measured RTT for a peer connection in the instrumentation tracker.
func (n *Node) RecordPeerRTT(peerID string, rtt time.Duration) {
	if n.tracker != nil {
		n.tracker.RecordRTT(peerID, rtt)
	}
}

// FleetStats aggregates connection metrics across all peers.
func (n *Node) FleetStats() instrumentation.FleetNATStats {
	return n.tracker.AggregateFleetStats()
}

// Event callbacks for higher objectives (O2, O3, O4, O5).

// SetOnChunkReceived registers a callback invoked when a chunk is received from a peer.
func (n *Node) SetOnChunkReceived(fn func(peerID, chunkID string, size int64)) {
	n.mu.Lock()
	n.onChunkRecv = fn
	n.mu.Unlock()
}

func (n *Node) SetOnStreamMessage(fn func(peerID string, data []byte)) {
	n.mu.Lock()
	n.onStreamMsg = fn
	n.mu.Unlock()
}

func (n *Node) SetOnPeerConnected(fn func(peerID string)) {
	n.mu.Lock()
	n.onPeerConn = fn
	n.mu.Unlock()
}

func (n *Node) SetOnPeerDisconnected(fn func(peerID string)) {
	n.mu.Lock()
	n.onPeerDisc = fn
	n.mu.Unlock()
}

// GetConnectedPeers returns a list of peer IDs with active WebRTC connections.
func (n *Node) GetConnectedPeers() []string {
	n.mu.RLock()
	tm := n.transport
	n.mu.RUnlock()

	if tm == nil {
		return nil
	}
	return tm.ActivePeers()
}

// GetFleetNodes returns all online nodes currently registered with the coordinator.
func (n *Node) GetFleetNodes(ctx context.Context) ([]string, error) {
	n.mu.RLock()
	sig := n.signaling
	n.mu.RUnlock()

	if sig == nil {
		return nil, errors.New("signaling not connected")
	}

	nodes, err := sig.QueryPeers(ctx)
	if err != nil {
		return nil, err
	}
	if nodes != nil {
		n.mu.Lock()
		fresh := make(map[string]bool, len(nodes))
		for _, id := range nodes {
			if id != n.cfg.NodeID {
				fresh[id] = true
			}
		}
		n.fleetNodes = fresh
		n.mu.Unlock()
	}

	n.mu.RLock()
	defer n.mu.RUnlock()
	res := make([]string, 0, len(n.fleetNodes))
	for id := range n.fleetNodes {
		res = append(res, id)
	}
	return res, nil
}

// DisconnectPeer cleanly disconnects an active WebRTC peer.
func (n *Node) DisconnectPeer(peerID string) error {
	n.mu.RLock()
	tm := n.transport
	n.mu.RUnlock()

	if tm == nil {
		return errors.New("node transport not started")
	}
	return tm.DisconnectPeer(peerID)
}

// SetOnFleetPeerJoined sets callback when a new node joins the coordinator fleet.
func (n *Node) SetOnFleetPeerJoined(fn func(string)) {
	n.mu.Lock()
	n.onFleetPeerJoin = fn
	n.mu.Unlock()
}

// SetOnFleetPeerLeft sets callback when a node disconnects from the coordinator fleet.
func (n *Node) SetOnFleetPeerLeft(fn func(string)) {
	n.mu.Lock()
	n.onFleetPeerLeft = fn
	n.mu.Unlock()
}

// Close gracefully terminates all connections, closes the blobstore, and leaves the pool.
func (n *Node) Close() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.closed {
		return nil
	}
	n.closed = true
	if n.cancel != nil {
		n.cancel()
	}

	if n.transport != nil {
		_ = n.transport.Close()
	}
	if n.signaling != nil {
		_ = n.signaling.Close()
	}
	if n.store != nil {
		_ = n.store.Close()
	}
	if n.gpuManager != nil {
		_ = n.gpuManager.Close()
	}

	return nil
}

// SetRemoteShellConfig dynamically updates remote shell enablement and allowlist.
func (n *Node) SetRemoteShellConfig(enabled bool, allowlist []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.cfg.EnableRemoteShell = enabled
	cleaned := make([]string, 0, len(allowlist))
	allowedMap := make(map[string]struct{}, len(allowlist))
	for _, p := range allowlist {
		p = strings.TrimSpace(p)
		if p != "" {
			cleaned = append(cleaned, p)
			allowedMap[p] = struct{}{}
		}
	}
	n.cfg.ShellAllowlist = cleaned
	n.shellAllowedPeers = allowedMap
}

// ReconnectSignaling closes the current signaling client (if any) and connects to newURL.
func (n *Node) ReconnectSignaling(ctx context.Context, newURL string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return errors.New("node is closed")
	}

	n.reconnectSeq++
	seq := n.reconnectSeq
	oldSig := n.signaling
	n.signaling = nil
	n.fleetNodes = make(map[string]bool)

	n.cfg.SignalingURL = newURL
	_, err := n.ensureTransportLocked()
	if err != nil {
		n.mu.Unlock()
		if oldSig != nil {
			_ = oldSig.Close()
		}
		return err
	}
	n.started = true

	if newURL == "" {
		n.mu.Unlock()
		if oldSig != nil {
			_ = oldSig.Close()
		}
		n.mu.Lock()
		if !n.closed && n.reconnectSeq == seq && n.transport != nil {
			n.transport.SetSignalingClient(nil)
		}
		n.mu.Unlock()
		return nil
	}

	nodeID := n.cfg.NodeID
	privKey := n.privKey
	authToken := n.cfg.AuthToken
	n.mu.Unlock()

	if oldSig != nil {
		_ = oldSig.Close()
	}

	if err := ctx.Err(); err != nil {
		n.mu.Lock()
		if !n.closed && n.reconnectSeq == seq && n.transport != nil {
			n.transport.SetSignalingClient(nil)
		}
		n.mu.Unlock()
		return err
	}

	type dialRes struct {
		client *signaling.Client
		err    error
	}
	resCh := make(chan dialRes, 1)
	go func() {
		c, dialErr := signaling.NewClientAsyncWithKey(newURL, nodeID, privKey, n.handleSignalingEnvelope, authToken)
		resCh <- dialRes{client: c, err: dialErr}
	}()

	var sigClient *signaling.Client
	select {
	case <-ctx.Done():
		go func() {
			if res := <-resCh; res.client != nil {
				_ = res.client.Close()
			}
		}()
		n.mu.Lock()
		if !n.closed && n.reconnectSeq == seq && n.transport != nil {
			n.transport.SetSignalingClient(nil)
		}
		n.mu.Unlock()
		return ctx.Err()
	case res := <-resCh:
		sigClient = res.client
		err = res.err
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		if sigClient != nil {
			_ = sigClient.Close()
		}
		return errors.New("node is closed")
	}
	if n.reconnectSeq != seq || n.cfg.SignalingURL != newURL {
		if sigClient != nil {
			_ = sigClient.Close()
		}
		return errors.New("signaling reconnect superseded")
	}
	if sigClient != nil {
		n.signaling = sigClient
		if n.transport != nil {
			n.transport.SetSignalingClient(sigClient)
			if sigTURNs := sigClient.TURNServers(); len(sigTURNs) > 0 {
				turns := make([]transport.TURNServerConfig, 0, len(sigTURNs))
				for _, ts := range sigTURNs {
					turns = append(turns, transport.TURNServerConfig{
						URL:        ts.URL,
						Username:   ts.Username,
						Credential: ts.Credential,
					})
				}
				n.transport.SetDynamicTURNServers(turns)
			}
		}
	}
	if err != nil {
		if sigClient == nil && n.transport != nil {
			n.transport.SetSignalingClient(nil)
		}
		return fmt.Errorf("failed to connect to signaling hub: %w", err)
	}
	return nil
}

// SetAuthToken updates the coordinator cluster authentication token.
func (n *Node) SetAuthToken(token string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.cfg.AuthToken = strings.TrimSpace(token)
}

// HasAuthToken reports whether a coordinator cluster authentication token is set.
func (n *Node) HasAuthToken() bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.cfg.AuthToken != ""
}

// SetCodeAllowlist replaces the worker Docker code execution allowlist with
// a normalized map of allowed peer IDs (trimming whitespace and skipping empty entries).
func (n *Node) SetCodeAllowlist(peers ...string) {
	allowed := make(map[string]struct{}, len(peers))
	for _, p := range peers {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.codeAllowedPeers = allowed
}

// CodeAllowlist returns a sorted slice of currently allowed peer IDs.
func (n *Node) CodeAllowlist() []string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	res := make([]string, 0, len(n.codeAllowedPeers))
	for p := range n.codeAllowedPeers {
		res = append(res, p)
	}
	sort.Strings(res)
	return res
}

// CodeExecutorActive reports whether an active code executor is configured.
func (n *Node) CodeExecutorActive() bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.codeExecutor != nil
}

func loadOrCreateIdentityKey(keyPath string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(keyPath)
	if err == nil {
		if len(data) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("invalid identity key length in %s: got %d bytes", keyPath, len(data))
		}
		return ed25519.PrivateKey(data), nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyPath, priv, 0600); err != nil {
		return nil, err
	}
	return priv, nil
}
