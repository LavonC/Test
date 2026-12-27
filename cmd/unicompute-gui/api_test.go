package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/unicompute/obj1/pkg/gpu"
	"github.com/unicompute/obj1/pkg/node"
	"github.com/unicompute/obj1/pkg/signaling"
)

func setupTestServer(t *testing.T, coordinatorURL string) (*ServerState, *http.ServeMux, func()) {
	t.Helper()
	tempDir, err := os.MkdirTemp("", "gui-api-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}

	storageDir := filepath.Join(tempDir, "storage")
	_ = os.MkdirAll(storageDir, 0755)

	nCfg := node.NodeConfig{
		NodeID:       "test-gui-node",
		PoolID:       "test-pool",
		StorageDir:   storageDir,
		StorageQuota: 10 * 1024 * 1024,
		SignalingURL: coordinatorURL,
	}

	n, err := node.NewNode(nCfg)
	if err != nil {
		os.RemoveAll(tempDir)
		t.Fatalf("failed to create test node: %v", err)
	}

	s := NewServerState(n, nCfg, false, gpu.ManagerConfig{})
	s.SetActivePort(8080)
	mux := http.NewServeMux()
	s.SetupRoutes(mux)

	cleanup := func() {
		_ = n.Close()
		_ = os.RemoveAll(tempDir)
	}

	return s, mux, cleanup
}

func TestCoordinatorStatus_WithLiveCoordinator(t *testing.T) {
	// Spin up mock coordinator HTTP server
	mockCoord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"healthy","service":"unicompute-coordinator"}`))
		case "/api/nodes":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"count":2,"nodes":["node-alpha","node-beta"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCoord.Close()

	coordWSURL := "ws://" + mockCoord.Listener.Addr().String() + "/ws"
	s, mux, cleanup := setupTestServer(t, coordWSURL)
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/api/coordinator/status", nil)
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var data map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("failed to decode response JSON: %v", err)
	}

	if data["status"] != "RUNNING" {
		t.Errorf("expected status RUNNING, got %v", data["status"])
	}
	if data["fleet_count"] != float64(2) {
		t.Errorf("expected fleet_count 2, got %v", data["fleet_count"])
	}
	if data["transport"] != "WebRTC DataChannel (ICE/DTLS/SCTP)" {
		t.Errorf("expected transport 'WebRTC DataChannel (ICE/DTLS/SCTP)', got %v", data["transport"])
	}
	if _, ok := data["blob_count"]; !ok {
		t.Errorf("expected blob_count field in response")
	}
	if _, ok := data["storage_bytes"]; !ok {
		t.Errorf("expected storage_bytes field in response")
	}
	if _, ok := data["avg_rtt_ms"]; !ok {
		t.Errorf("expected avg_rtt_ms field in response")
	}
}

func TestCoordinatorStatus_AuthTokenHeader(t *testing.T) {
	var receivedAuth string
	mockCoord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"healthy","service":"unicompute-coordinator"}`))
		case "/api/nodes":
			receivedAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"count":1,"nodes":["node-auth-test"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCoord.Close()

	coordWSURL := "ws://" + mockCoord.Listener.Addr().String() + "/ws"
	s, mux, cleanup := setupTestServer(t, coordWSURL)
	defer cleanup()

	s.nodeConfig.AuthToken = "test-cluster-token-xyz"

	req := httptest.NewRequest(http.MethodGet, "/api/coordinator/status", nil)
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if receivedAuth != "Bearer test-cluster-token-xyz" {
		t.Errorf("expected Authorization 'Bearer test-cluster-token-xyz', got '%s'", receivedAuth)
	}
}

func TestCoordinatorStatus_UnreachableCoordinatorFallback(t *testing.T) {
	// Unreachable coordinator port
	unreachableURL := "ws://127.0.0.1:59999/ws"
	s, mux, cleanup := setupTestServer(t, unreachableURL)
	defer cleanup()

	start := time.Now()
	req := httptest.NewRequest(http.MethodGet, "/api/coordinator/status", nil)
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	// Ensure the handler returns fast without hanging
	if elapsed > 2500*time.Millisecond {
		t.Errorf("handleCoordinatorStatus took too long on unreachable host: %v", elapsed)
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d", rec.Code)
	}

	var data map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("failed to decode response JSON: %v", err)
	}

	if data["status"] != "DISCONNECTED" {
		t.Errorf("expected status 'DISCONNECTED' on unreachable coordinator, got %v", data["status"])
	}
	if data["fleet_count"] != float64(0) {
		t.Errorf("expected fleet_count 0, got %v", data["fleet_count"])
	}
	if data["direct_peers_count"] != float64(0) {
		t.Errorf("expected 0 direct peers, got %v", data["direct_peers_count"])
	}
	if data["relayed_peers_count"] != float64(0) {
		t.Errorf("expected 0 relayed peers, got %v", data["relayed_peers_count"])
	}
	if data["avg_rtt_ms"] != float64(0) {
		t.Errorf("expected 0 avg_rtt_ms, got %v", data["avg_rtt_ms"])
	}
}

func TestCoordinatorSettings_ValidationAndAuthToken(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()

	// 1. GET default settings
	req := httptest.NewRequest(http.MethodGet, "/api/coordinator/settings", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/coordinator/settings expected 200, got %d", rec.Code)
	}

	var getRes map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &getRes)
	if getRes["auth_token_set"] != false {
		t.Errorf("expected default auth_token_set false, got %v", getRes["auth_token_set"])
	}
	if _, hasRelay := getRes["relay_threshold"]; hasRelay {
		t.Errorf("unexpected dead relay_threshold field in /api/coordinator/settings: %v", getRes)
	}
	if _, hasJoin := getRes["join_token"]; hasJoin {
		t.Errorf("unexpected dead join_token field in /api/coordinator/settings: %v", getRes)
	}

	// 2. POST malformed JSON -> 400 Bad Request
	req = httptest.NewRequest(http.MethodPost, "/api/coordinator/settings", bytes.NewBufferString(`{invalid json`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 Bad Request for malformed JSON, got %d", rec.Code)
	}
}

func TestTasks_Endpoint(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()

	// 1. GET initial tasks: count must be 0 (no fake seed tasks)
	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tasks expected 200, got %d", rec.Code)
	}

	var res struct {
		Tasks []ClusterTask `json:"tasks"`
		Count int           `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to unmarshal tasks: %v", err)
	}
	if res.Count != 0 {
		t.Errorf("expected initial task count 0, got %d", res.Count)
	}
	if len(res.Tasks) != 0 {
		t.Errorf("expected empty tasks slice, got %d tasks", len(res.Tasks))
	}

	// 2. POST /api/tasks is disabled (GET-only) and must return 405 Method Not Allowed
	newTask := `{"class_ad": "Tier == 2", "target_match": "PC-Node-09", "stage_dag": "DAG_STAGE_TEST", "priority": "P1 HIGH", "status": "QUEUED"}`
	req = httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewBufferString(newTask))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/tasks expected 405, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Adding a task via server helper exposes it via GET /api/tasks including 0 duration_ms
	s.addTask(ClusterTask{
		JobID:       "code-test-0001",
		ClassAd:     "Tier == 2",
		TargetMatch: "PC-Node-09",
		StageDAG:    "DAG_STAGE_TEST",
		Priority:    "P1 HIGH",
		Status:      "COMPLETED",
		DurationMs:  0,
		Timestamp:   "12:00:00",
	})
	req = httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tasks expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"duration_ms":0`) {
		t.Errorf("expected explicit duration_ms:0 in JSON, got %s", rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to unmarshal tasks: %v", err)
	}
	if res.Count != 1 {
		t.Errorf("expected task count 1 after server addTask, got %d", res.Count)
	}
	if res.Tasks[0].JobID != "code-test-0001" {
		t.Errorf("expected JobID 'code-test-0001', got %v", res.Tasks[0].JobID)
	}
	if res.Tasks[0].ClassAd != "Tier == 2" {
		t.Errorf("expected ClassAd 'Tier == 2', got %v", res.Tasks[0].ClassAd)
	}
}

func TestAPI_SecurityAuthAndOrigin(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()

	// 1. Missing Authorization header returns 401 Unauthorized
	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for missing token, got %d", rec.Code)
	}

	// 2. Invalid Bearer token returns 401 Unauthorized
	req = httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for invalid token, got %d", rec.Code)
	}

	// 3. POST with Content-Type: text/plain returns 415 Unsupported Media Type
	req = httptest.NewRequest(http.MethodPost, "/api/coordinator/settings", bytes.NewBufferString(`{"auth_token": "abc"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("expected 415 Unsupported Media Type for text/plain, got %d", rec.Code)
	}

	// 4. Request with forbidden external Origin returns 403 Forbidden
	req = httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", "http://evil.com")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for external origin, got %d", rec.Code)
	}

	// 5. Request with matching loopback Origin succeeds
	req = httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", "http://127.0.0.1:8080")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 OK for valid origin, got %d", rec.Code)
	}

	// 6. Unauthenticated POST to /api/shell/exec returns 401 Unauthorized (GUI RCE blocked)
	req = httptest.NewRequest(http.MethodPost, "/api/shell/exec", bytes.NewBufferString(`{"command":"whoami"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized on unauthenticated /api/shell/exec, got %d", rec.Code)
	}

	// 7. Mutating POST to /api/shell/exec with Content-Type: text/plain returns 415 Unsupported Media Type
	req = httptest.NewRequest(http.MethodPost, "/api/shell/exec", bytes.NewBufferString(`{"command":"whoami"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("expected 415 Unsupported Media Type on /api/shell/exec with text/plain, got %d", rec.Code)
	}
}

func TestStorageCAS_PutAndGet(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()
	testPayload := "hello unicompute storage verification cas content"

	// 1. POST /api/storage/put
	putBody, _ := json.Marshal(map[string]string{"content": testPayload})
	req := httptest.NewRequest(http.MethodPost, "/api/storage/put", bytes.NewReader(putBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/storage/put expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var putRes map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &putRes); err != nil {
		t.Fatalf("failed to decode put response: %v", err)
	}

	blobID, ok := putRes["blob_id"].(string)
	if !ok || len(blobID) != 64 {
		t.Fatalf("expected 64-char hex SHA-256 blob_id, got %v", putRes["blob_id"])
	}

	// 2. GET /api/storage/get?id=<blobID>
	req = httptest.NewRequest(http.MethodGet, "/api/storage/get?id="+blobID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/storage/get expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var getRes map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &getRes); err != nil {
		t.Fatalf("failed to decode get response: %v", err)
	}

	if getRes["blob_id"] != blobID {
		t.Errorf("expected blob_id %s, got %v", blobID, getRes["blob_id"])
	}
	if getRes["content"] != testPayload {
		t.Errorf("expected content %q, got %q", testPayload, getRes["content"])
	}
	if getRes["verified"] != true {
		t.Errorf("expected verified == true, got %v", getRes["verified"])
	}
	if getRes["valid"] != true {
		t.Errorf("expected valid == true, got %v", getRes["valid"])
	}
	if getRes["truncated"] != false {
		t.Errorf("expected truncated == false for small blob, got %v", getRes["truncated"])
	}

	// 3. Large blob (> 512 KiB) sets truncated: true and caps preview at 512 KiB
	oversized := bytes.Repeat([]byte("A"), 512*1024+128)
	hBig := sha256.Sum256(oversized)
	bigID := hex.EncodeToString(hBig[:])
	if _, err := s.node.PutBlob(bigID, bytes.NewReader(oversized)); err != nil {
		t.Fatalf("PutBlob oversized failed: %v", err)
	}
	reqBig := httptest.NewRequest(http.MethodGet, "/api/storage/get?id="+bigID, nil)
	reqBig.Header.Set("Authorization", "Bearer "+token)
	recBig := httptest.NewRecorder()
	mux.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusOK {
		t.Fatalf("GET oversized blob expected 200, got %d: %s", recBig.Code, recBig.Body.String())
	}
	var bigRes map[string]any
	if err := json.Unmarshal(recBig.Body.Bytes(), &bigRes); err != nil {
		t.Fatalf("failed to decode oversized get response: %v", err)
	}
	if bigRes["truncated"] != true {
		t.Errorf("expected truncated == true for >512 KiB blob, got %v", bigRes["truncated"])
	}
	if bigRes["size_bytes"] != float64(512*1024+128) {
		t.Errorf("expected size_bytes == %d, got %v", 512*1024+128, bigRes["size_bytes"])
	}
	if bigRes["preview_bytes"] != float64(512*1024) {
		t.Errorf("expected preview_bytes == %d, got %v", 512*1024, bigRes["preview_bytes"])
	}
	if bigRes["encoding"] != "utf-8" {
		t.Errorf("expected encoding == utf-8 for ASCII blob, got %v", bigRes["encoding"])
	}

	// 4. Binary blob returns encoding: "base64" and exact decoded content
	binaryPayload := []byte{0x00, 0x01, 0x7f, 0x80, 0xfe, 0xff}
	b64In := base64.StdEncoding.EncodeToString(binaryPayload)
	binPutBody, _ := json.Marshal(map[string]string{"content": b64In, "encoding": "base64"})
	reqBinPut := httptest.NewRequest(http.MethodPost, "/api/storage/put", bytes.NewReader(binPutBody))
	reqBinPut.Header.Set("Authorization", "Bearer "+token)
	reqBinPut.Header.Set("Content-Type", "application/json")
	recBinPut := httptest.NewRecorder()
	mux.ServeHTTP(recBinPut, reqBinPut)
	if recBinPut.Code != http.StatusOK {
		t.Fatalf("PUT binary blob expected 200, got %d: %s", recBinPut.Code, recBinPut.Body.String())
	}
	var binPutRes map[string]any
	_ = json.Unmarshal(recBinPut.Body.Bytes(), &binPutRes)
	binID, _ := binPutRes["blob_id"].(string)

	reqBinGet := httptest.NewRequest(http.MethodGet, "/api/storage/get?id="+binID, nil)
	reqBinGet.Header.Set("Authorization", "Bearer "+token)
	recBinGet := httptest.NewRecorder()
	mux.ServeHTTP(recBinGet, reqBinGet)
	if recBinGet.Code != http.StatusOK {
		t.Fatalf("GET binary blob expected 200, got %d: %s", recBinGet.Code, recBinGet.Body.String())
	}
	var binGetRes map[string]any
	_ = json.Unmarshal(recBinGet.Body.Bytes(), &binGetRes)
	if binGetRes["encoding"] != "base64" {
		t.Errorf("expected encoding == base64 for binary blob, got %v", binGetRes["encoding"])
	}
	if binGetRes["content"] != b64In {
		t.Errorf("expected base64 content %q, got %v", b64In, binGetRes["content"])
	}
	if binGetRes["size_bytes"] != float64(len(binaryPayload)) {
		t.Errorf("expected size_bytes == %d, got %v", len(binaryPayload), binGetRes["size_bytes"])
	}
	if binGetRes["preview_bytes"] != float64(len(binaryPayload)) {
		t.Errorf("expected preview_bytes == %d, got %v", len(binaryPayload), binGetRes["preview_bytes"])
	}
}

func TestAPI_LocalShellBlockedByDefault(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()
	reqBody := `{"peer_id":"local","command":"echo hi"}`

	req := httptest.NewRequest(http.MethodPost, "/api/shell/exec", bytes.NewBufferString(reqBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden when EnableRemoteShell is false, got %d: %s", rec.Code, rec.Body.String())
	}

	var res map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to parse response JSON: %v", err)
	}

	expectedErr := "local shell execution is disabled (start with -enable-local-shell to opt in)"
	if res["error"] != expectedErr {
		t.Errorf("expected error %q, got %v", expectedErr, res["error"])
	}
}

func TestAPI_OriginAllowRemoteGUI(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()

	// 1. allowRemoteGUI == false: non-loopback Origin matching r.Host is rejected with 403 Forbidden
	s.SetAllowRemoteGUI(false)

	req1 := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req1.Host = "192.168.1.50:23080"
	req1.Header.Set("Origin", "http://192.168.1.50:23080")
	req1.Header.Set("Authorization", "Bearer "+token)
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, req1)

	if rec1.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden when allowRemoteGUI == false for non-loopback Origin, got %d: %s", rec1.Code, rec1.Body.String())
	}

	// 2. allowRemoteGUI == true: non-loopback Origin matching r.Host is accepted (200 OK)
	s.SetAllowRemoteGUI(true)

	req2 := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req2.Host = "192.168.1.50:23080"
	req2.Header.Set("Origin", "http://192.168.1.50:23080")
	req2.Header.Set("Authorization", "Bearer "+token)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK when allowRemoteGUI == true for same-origin non-loopback Origin, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestAPI_CoordinatorAuthToken_NeverEchoed(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()
	secretAuthToken := "super-secret-cluster-auth-key-999"

	// 1. POST /api/coordinator/settings with auth_token
	postBody, _ := json.Marshal(map[string]any{
		"auth_token": secretAuthToken,
	})
	reqPost := httptest.NewRequest(http.MethodPost, "/api/coordinator/settings", bytes.NewReader(postBody))
	reqPost.Header.Set("Authorization", "Bearer "+token)
	reqPost.Header.Set("Content-Type", "application/json")
	recPost := httptest.NewRecorder()
	mux.ServeHTTP(recPost, reqPost)

	if recPost.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 on POST /api/coordinator/settings, got %d: %s", recPost.Code, recPost.Body.String())
	}

	postRespStr := recPost.Body.String()
	if strings.Contains(postRespStr, secretAuthToken) {
		t.Fatalf("security violation: raw auth_token was echoed in POST response: %s", postRespStr)
	}

	var postData map[string]any
	if err := json.Unmarshal(recPost.Body.Bytes(), &postData); err != nil {
		t.Fatalf("failed to decode POST response: %v", err)
	}
	if postData["auth_token_set"] != true {
		t.Errorf("expected auth_token_set: true in POST response, got %v", postData["auth_token_set"])
	}

	// 2. GET /api/coordinator/settings: verify auth_token_set: true and no raw token
	reqGet := httptest.NewRequest(http.MethodGet, "/api/coordinator/settings", nil)
	reqGet.Header.Set("Authorization", "Bearer "+token)
	recGet := httptest.NewRecorder()
	mux.ServeHTTP(recGet, reqGet)

	if recGet.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 on GET /api/coordinator/settings, got %d: %s", recGet.Code, recGet.Body.String())
	}

	getRespStr := recGet.Body.String()
	if strings.Contains(getRespStr, secretAuthToken) {
		t.Fatalf("security violation: raw auth_token was echoed in GET response: %s", getRespStr)
	}

	var getData map[string]any
	if err := json.Unmarshal(recGet.Body.Bytes(), &getData); err != nil {
		t.Fatalf("failed to decode GET response: %v", err)
	}
	if getData["auth_token_set"] != true {
		t.Errorf("expected auth_token_set: true in GET response, got %v", getData["auth_token_set"])
	}

	// 3. Clear token
	clearBody, _ := json.Marshal(map[string]any{
		"clear_auth_token": true,
	})
	reqClear := httptest.NewRequest(http.MethodPost, "/api/coordinator/settings", bytes.NewReader(clearBody))
	reqClear.Header.Set("Authorization", "Bearer "+token)
	reqClear.Header.Set("Content-Type", "application/json")
	recClear := httptest.NewRecorder()
	mux.ServeHTTP(recClear, reqClear)

	if recClear.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 on clear token, got %d: %s", recClear.Code, recClear.Body.String())
	}

	var clearData map[string]any
	if err := json.Unmarshal(recClear.Body.Bytes(), &clearData); err != nil {
		t.Fatalf("failed to decode clear response: %v", err)
	}
	if clearData["auth_token_set"] != false {
		t.Errorf("expected auth_token_set: false after clear, got %v", clearData["auth_token_set"])
	}
}

func TestAPI_WorkerAllowlist_GetAndSet(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()

	// 1. Unauthenticated request must return 401
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/worker/settings", nil)
	unauthRec := httptest.NewRecorder()
	mux.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized without Bearer token, got %d", unauthRec.Code)
	}

	// 2. Initial GET returns empty allowlist and wildcard_allowed: false
	getReq := httptest.NewRequest(http.MethodGet, "/api/worker/settings", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", getRec.Code, getRec.Body.String())
	}
	var initData struct {
		CodeAllowlist   []string `json:"code_allowlist"`
		DockerActive    bool     `json:"docker_active"`
		WildcardAllowed bool     `json:"wildcard_allowed"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &initData); err != nil {
		t.Fatalf("failed to decode JSON: %v", err)
	}
	if len(initData.CodeAllowlist) != 0 {
		t.Errorf("expected empty initial allowlist, got %v", initData.CodeAllowlist)
	}
	if initData.WildcardAllowed {
		t.Errorf("expected wildcard_allowed: false initially")
	}

	// 3. Valid POST /api/worker/settings
	validBody, _ := json.Marshal(map[string]any{
		"code_allowlist": []string{"peer-b", "peer-a"},
	})
	postReq := httptest.NewRequest(http.MethodPost, "/api/worker/settings", bytes.NewReader(validBody))
	postReq.Header.Set("Authorization", "Bearer "+token)
	postReq.Header.Set("Content-Type", "application/json")
	postRec := httptest.NewRecorder()
	mux.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on POST, got %d: %s", postRec.Code, postRec.Body.String())
	}

	// Verify node.CodeAllowlist() is updated and sorted
	allowed := s.node.CodeAllowlist()
	if len(allowed) != 2 || allowed[0] != "peer-a" || allowed[1] != "peer-b" {
		t.Errorf("expected sorted [peer-a, peer-b], got %v", allowed)
	}

	// 4. Wildcard POST
	wildBody, _ := json.Marshal(map[string]any{
		"code_allowlist": []string{"*"},
	})
	wildReq := httptest.NewRequest(http.MethodPost, "/api/worker/settings", bytes.NewReader(wildBody))
	wildReq.Header.Set("Authorization", "Bearer "+token)
	wildReq.Header.Set("Content-Type", "application/json")
	wildRec := httptest.NewRecorder()
	mux.ServeHTTP(wildRec, wildReq)
	if wildRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on wildcard POST, got %d: %s", wildRec.Code, wildRec.Body.String())
	}
	var wildData struct {
		CodeAllowlist   []string `json:"code_allowlist"`
		WildcardAllowed bool     `json:"wildcard_allowed"`
	}
	if err := json.Unmarshal(wildRec.Body.Bytes(), &wildData); err != nil {
		t.Fatalf("failed to decode wildcard response: %v", err)
	}
	if !wildData.WildcardAllowed {
		t.Errorf("expected wildcard_allowed: true")
	}

	// 5. Rejects invalid payload (non-array, nil)
	badReq := httptest.NewRequest(http.MethodPost, "/api/worker/settings", strings.NewReader(`{"code_allowlist": "not-an-array"}`))
	badReq.Header.Set("Authorization", "Bearer "+token)
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 Bad Request on invalid payload, got %d", badRec.Code)
	}

	// 6. Rejects oversized entry (> 128 chars)
	longEntry := strings.Repeat("x", 129)
	oversizedBody, _ := json.Marshal(map[string]any{
		"code_allowlist": []string{longEntry},
	})
	overReq := httptest.NewRequest(http.MethodPost, "/api/worker/settings", bytes.NewReader(oversizedBody))
	overReq.Header.Set("Authorization", "Bearer "+token)
	overReq.Header.Set("Content-Type", "application/json")
	overRec := httptest.NewRecorder()
	mux.ServeHTTP(overRec, overReq)
	if overRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 Bad Request on oversized entry, got %d", overRec.Code)
	}

	// 7. Rejects oversized list (> 100 entries)
	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = "peer"
	}
	tooManyBody, _ := json.Marshal(map[string]any{
		"code_allowlist": tooMany,
	})
	tooManyReq := httptest.NewRequest(http.MethodPost, "/api/worker/settings", bytes.NewReader(tooManyBody))
	tooManyReq.Header.Set("Authorization", "Bearer "+token)
	tooManyReq.Header.Set("Content-Type", "application/json")
	tooManyRec := httptest.NewRecorder()
	mux.ServeHTTP(tooManyRec, tooManyReq)
	if tooManyRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 Bad Request on >100 entries, got %d", tooManyRec.Code)
	}
}

func TestCoordinatorStatus_401AuthRequired(t *testing.T) {
	// Mock coordinator where /health returns 200 OK, but /api/nodes returns 401 Unauthorized
	mockCoord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"healthy","service":"unicompute-coordinator"}`))
		case "/api/nodes":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized: cluster auth token required"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCoord.Close()

	coordWSURL := "ws://" + mockCoord.Listener.Addr().String() + "/ws"
	s, mux, cleanup := setupTestServer(t, coordWSURL)
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/api/coordinator/status", nil)
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var data map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("failed to decode response JSON: %v", err)
	}

	if data["status"] != "AUTH_REQUIRED" {
		t.Errorf("expected status 'AUTH_REQUIRED' on 401, got %v", data["status"])
	}
	if data["auth_required"] != true {
		t.Errorf("expected auth_required: true on 401, got %v", data["auth_required"])
	}
}

func TestAPI_CoordinatorConnect_WithAuthToken(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()
	secret := "connect-secret-token-777"

	postBody, _ := json.Marshal(map[string]any{
		"url":        "ws://127.0.0.1:9090/ws",
		"auth_token": secret,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/coordinator/connect", bytes.NewReader(postBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}

	respStr := rec.Body.String()
	if strings.Contains(respStr, secret) {
		t.Fatalf("security violation: raw auth_token echoed in /api/coordinator/connect response: %s", respStr)
	}

	var respData map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &respData); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if respData["auth_token_set"] != true {
		t.Errorf("expected auth_token_set: true, got %v", respData["auth_token_set"])
	}
	if !s.node.HasAuthToken() {
		t.Errorf("expected node.HasAuthToken() == true after connect")
	}
	if errMsg, ok := respData["reconnect_error"].(string); !ok || errMsg == "" {
		t.Errorf("expected non-empty reconnect_error when coordinator is unreachable, got %v", respData["reconnect_error"])
	}
}

func TestAPI_CoordinatorSettings_ReconnectErrorReturnedAndTokenNeverEchoed(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:59998/ws")
	defer cleanup()

	token := s.SessionToken()
	secret := "settings-reconnect-secret-42"

	postBody, _ := json.Marshal(map[string]any{
		"auth_token": secret,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/coordinator/settings", bytes.NewReader(postBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}

	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("security violation: raw auth_token echoed in /api/coordinator/settings response")
	}

	var respData map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &respData); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if errMsg, ok := respData["reconnect_error"].(string); !ok || errMsg == "" {
		t.Errorf("expected non-empty reconnect_error when ReconnectSignaling fails, got %v", respData["reconnect_error"])
	}
}

func TestAPI_MethodEnforcementAndQueryTokenRestriction(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()

	// 1. GET on POST-only endpoints must return 405 Method Not Allowed
	postOnlyPaths := []string{
		"/api/storage/scrub",
		"/api/shell/exec",
		"/api/code/run",
		"/api/gpu/run",
		"/api/gpu/hipify",
		"/api/storage/put",
		"/api/storage/del",
		"/api/coordinator/connect",
		"/api/peer/connect",
		"/api/peer/disconnect",
		"/api/peer/ping",
		"/api/peer/stream",
	}
	for _, p := range postOnlyPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s expected 405 Method Not Allowed, got %d", p, rec.Code)
		}
	}

	// 2. POST on GET-only endpoints must return 405 Method Not Allowed
	getOnlyPaths := []string{
		"/api/status",
		"/api/coordinator/status",
		"/api/fleet",
		"/api/peers",
		"/api/gpu",
		"/api/storage/blobs",
		"/api/storage/get",
		"/api/samples",
		"/api/events",
	}
	for _, p := range getOnlyPaths {
		req := httptest.NewRequest(http.MethodPost, p, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s expected 405 Method Not Allowed, got %d", p, rec.Code)
		}
	}

	// 3. Query-string ?token= must be rejected with 401 on REST endpoints
	req := httptest.NewRequest(http.MethodGet, "/api/status?token="+token, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /api/status?token=<valid> expected 401 Unauthorized, got %d", rec.Code)
	}
}

func TestAPI_LocalShellExecUsesSharedConcurrencyLimit(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	s.SetLocalShellEnabled(true)

	cmdStr := "sleep 0.4"
	if runtime.GOOS == "windows" {
		cmdStr = "Start-Sleep -Milliseconds 400"
	}

	token := s.SessionToken()
	var wg sync.WaitGroup
	busyCount := 0
	var busyMu sync.Mutex

	for range 4 {
		wg.Go(func() {
			payload, _ := json.Marshal(map[string]string{
				"peer_id": "local",
				"command": cmdStr,
			})
			req := httptest.NewRequest(http.MethodPost, "/api/shell/exec", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if strings.Contains(rec.Body.String(), "worker shell busy") {
				busyMu.Lock()
				busyCount++
				busyMu.Unlock()
			}
		})
	}
	wg.Wait()

	if busyCount == 0 {
		t.Fatalf("expected concurrent local /api/shell/exec requests > 2 to trigger shared 'worker shell busy' limit")
	}
}

func TestAPI_CoordinatorConnect_RejectsInvalidSchemesAndHosts(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()
	badURLs := []string{
		"http://127.0.0.1:8080/ws",
		"https://127.0.0.1:8080/ws",
		"file:///etc/passwd",
		"ws:///no-host",
		"wss://",
		"://missing-scheme",
	}

	for _, bad := range badURLs {
		body, _ := json.Marshal(map[string]string{"url": bad})
		req := httptest.NewRequest(http.MethodPost, "/api/coordinator/connect", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /api/coordinator/connect with %q expected 400 Bad Request, got %d (%s)", bad, rec.Code, rec.Body.String())
		}
	}
}

func TestAPI_CoordinatorStatus_DoesNotLeakAuthTokenOnRedirect(t *testing.T) {
	var leakedAuth string
	var secondServerHit bool
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondServerHit = true
		leakedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"count":0,"nodes":[]}`))
	}))
	defer evilTarget.Close()

	mockCoord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"healthy"}`))
		case "/api/nodes":
			http.Redirect(w, r, evilTarget.URL+"/steal", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCoord.Close()

	coordWSURL := "ws://" + mockCoord.Listener.Addr().String() + "/ws"
	s, mux, cleanup := setupTestServer(t, coordWSURL)
	defer cleanup()

	s.mu.Lock()
	s.nodeConfig.AuthToken = "top-secret-cluster-token-123"
	s.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/api/coordinator/status", nil)
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if secondServerHit {
		t.Errorf("expected cross-host redirect to be refused without hitting target server")
	}
	if leakedAuth != "" {
		t.Fatalf("security violation: AuthToken leaked across redirect: %q", leakedAuth)
	}

	// Also verify same-host 302 redirect strips Authorization header
	var sameHostRedirectAuth string
	var sameHostRedirectHit bool
	sameHostCoord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"healthy"}`))
		case "/api/nodes":
			http.Redirect(w, r, "/redirected-nodes", http.StatusFound)
		case "/redirected-nodes":
			sameHostRedirectHit = true
			sameHostRedirectAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"count":0,"nodes":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer sameHostCoord.Close()

	s2, mux2, cleanup2 := setupTestServer(t, "ws://"+sameHostCoord.Listener.Addr().String()+"/ws")
	defer cleanup2()
	s2.mu.Lock()
	s2.nodeConfig.AuthToken = "top-secret-cluster-token-123"
	s2.mu.Unlock()

	reqSame := httptest.NewRequest(http.MethodGet, "/api/coordinator/status", nil)
	reqSame.Header.Set("Authorization", "Bearer "+s2.SessionToken())
	recSame := httptest.NewRecorder()
	mux2.ServeHTTP(recSame, reqSame)
	if recSame.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 on same-host redirect, got %d", recSame.Code)
	}
	if !sameHostRedirectHit {
		t.Errorf("expected same-host redirect target to be reached")
	}
	if sameHostRedirectAuth != "" {
		t.Fatalf("security violation: AuthToken leaked on same-host 302 redirect: %q", sameHostRedirectAuth)
	}
}

func TestStorageCAS_FullLifecycleAndValidation(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()
	payload := "full-lifecycle-cas-payload-12345"

	// 1. Validation: missing content, malformed JSON, invalid base64/encoding must return 400
	badPutBodies := []string{``, `{}`, `{invalid`, `{"content":"!!!","encoding":"base64"}`, `{"content":"x","encoding":"hex"}`}
	for _, b := range badPutBodies {
		req := httptest.NewRequest(http.MethodPost, "/api/storage/put", strings.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /api/storage/put with %q expected 400, got %d", b, rec.Code)
		}
	}

	// Empty string "" blob is allowed
	emptyReq := httptest.NewRequest(http.MethodPost, "/api/storage/put", strings.NewReader(`{"content":""}`))
	emptyReq.Header.Set("Authorization", "Bearer "+token)
	emptyReq.Header.Set("Content-Type", "application/json")
	emptyRec := httptest.NewRecorder()
	mux.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("POST /api/storage/put with empty string expected 200, got %d: %s", emptyRec.Code, emptyRec.Body.String())
	}
	var emptyPutRes map[string]any
	_ = json.Unmarshal(emptyRec.Body.Bytes(), &emptyPutRes)
	if emptyPutRes["size_bytes"] != float64(0) {
		t.Errorf("expected empty blob size_bytes 0, got %v", emptyPutRes["size_bytes"])
	}

	reqMissingID := httptest.NewRequest(http.MethodGet, "/api/storage/get", nil)
	reqMissingID.Header.Set("Authorization", "Bearer "+token)
	recMissingID := httptest.NewRecorder()
	mux.ServeHTTP(recMissingID, reqMissingID)
	if recMissingID.Code != http.StatusBadRequest {
		t.Errorf("GET /api/storage/get without id expected 400, got %d", recMissingID.Code)
	}

	for _, b := range []string{`{}`, `{"blob_id":""}`, `{invalid`} {
		req := httptest.NewRequest(http.MethodPost, "/api/storage/del", strings.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /api/storage/del with %q expected 400, got %d", b, rec.Code)
		}
	}

	// 2. PUT
	putBody, _ := json.Marshal(map[string]string{"content": payload})
	putReq := httptest.NewRequest(http.MethodPost, "/api/storage/put", bytes.NewReader(putBody))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putReq.Header.Set("Content-Type", "application/json")
	putRec := httptest.NewRecorder()
	mux.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT expected 200, got %d: %s", putRec.Code, putRec.Body.String())
	}
	var putRes map[string]any
	_ = json.Unmarshal(putRec.Body.Bytes(), &putRes)
	blobID, _ := putRes["blob_id"].(string)
	if len(blobID) != 64 {
		t.Fatalf("expected 64-char hex blob_id, got %q", blobID)
	}

	// 3. BLOBS list
	listReq := httptest.NewRequest(http.MethodGet, "/api/storage/blobs", nil)
	listReq.Header.Set("Authorization", "Bearer "+token)
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/storage/blobs expected 200, got %d", listRec.Code)
	}
	var listRes struct {
		Blobs []struct {
			ID   string `json:"id"`
			Size int64  `json:"size"`
		} `json:"blobs"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listRes)
	found := false
	for _, b := range listRes.Blobs {
		if b.ID == blobID && b.Size == int64(len(payload)) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected blob %s in /api/storage/blobs list, got %+v", blobID, listRes.Blobs)
	}

	// 4. GET
	getReq := httptest.NewRequest(http.MethodGet, "/api/storage/get?id="+blobID, nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/storage/get expected 200, got %d", getRec.Code)
	}
	var getRes map[string]any
	_ = json.Unmarshal(getRec.Body.Bytes(), &getRes)
	if getRes["content"] != payload || getRes["verified"] != true {
		t.Fatalf("unexpected GET response: %+v", getRes)
	}

	// 5. SCRUB
	scrubReq := httptest.NewRequest(http.MethodPost, "/api/storage/scrub", strings.NewReader(`{}`))
	scrubReq.Header.Set("Authorization", "Bearer "+token)
	scrubReq.Header.Set("Content-Type", "application/json")
	scrubRec := httptest.NewRecorder()
	mux.ServeHTTP(scrubRec, scrubReq)
	if scrubRec.Code != http.StatusOK {
		t.Fatalf("POST /api/storage/scrub expected 200, got %d", scrubRec.Code)
	}
	var scrubRes struct {
		Status    string   `json:"status"`
		Corrupted []string `json:"corrupted"`
	}
	_ = json.Unmarshal(scrubRec.Body.Bytes(), &scrubRes)
	if scrubRes.Status != "complete" || len(scrubRes.Corrupted) != 0 {
		t.Fatalf("expected clean scrub, got %+v", scrubRes)
	}

	// 6. DEL
	delBody, _ := json.Marshal(map[string]string{"blob_id": blobID})
	delReq := httptest.NewRequest(http.MethodPost, "/api/storage/del", bytes.NewReader(delBody))
	delReq.Header.Set("Authorization", "Bearer "+token)
	delReq.Header.Set("Content-Type", "application/json")
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("POST /api/storage/del expected 200, got %d: %s", delRec.Code, delRec.Body.String())
	}

	// 7. Confirm 404 on subsequent GET
	afterDelReq := httptest.NewRequest(http.MethodGet, "/api/storage/get?id="+blobID, nil)
	afterDelReq.Header.Set("Authorization", "Bearer "+token)
	afterDelRec := httptest.NewRecorder()
	mux.ServeHTTP(afterDelRec, afterDelReq)
	if afterDelRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d: %s", afterDelRec.Code, afterDelRec.Body.String())
	}
}

func TestGPU_HipifyAndRun(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	if err := s.node.EnableGPU(gpu.ManagerConfig{
		StorageDir:         filepath.Join(t.TempDir(), "gpu"),
		IgnoreBattery:      true,
		IgnoreUserActivity: true,
	}); err != nil {
		t.Fatalf("EnableGPU failed: %v", err)
	}

	token := s.SessionToken()

	// 1. HIPIFY empty source -> 400
	emptyReq := httptest.NewRequest(http.MethodPost, "/api/gpu/hipify", strings.NewReader(`{"source":""}`))
	emptyReq.Header.Set("Authorization", "Bearer "+token)
	emptyReq.Header.Set("Content-Type", "application/json")
	emptyRec := httptest.NewRecorder()
	mux.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 on empty hipify source, got %d", emptyRec.Code)
	}

	// 2. HIPIFY portable CUDA
	portableBody, _ := json.Marshal(map[string]string{
		"source": "__global__ void add(float *a) { cudaMalloc(&a, 16); cudaFree(a); }",
	})
	portReq := httptest.NewRequest(http.MethodPost, "/api/gpu/hipify", bytes.NewReader(portableBody))
	portReq.Header.Set("Authorization", "Bearer "+token)
	portReq.Header.Set("Content-Type", "application/json")
	portRec := httptest.NewRecorder()
	mux.ServeHTTP(portRec, portReq)
	if portRec.Code != http.StatusOK {
		t.Fatalf("portable hipify expected 200, got %d", portRec.Code)
	}
	var portRes map[string]any
	_ = json.Unmarshal(portRec.Body.Bytes(), &portRes)
	if portRes["success"] != true {
		t.Errorf("expected portable hipify success=true, got %v", portRes)
	}
	if ts, _ := portRes["translated_source"].(string); !strings.Contains(ts, "hipMalloc") {
		t.Errorf("expected translated_source to contain hipMalloc, got %q", ts)
	}

	// 3. HIPIFY warp blocker
	warpBody, _ := json.Marshal(map[string]string{
		"source": "__global__ void w(int *o) { o[0] = __shfl_down_sync(0xffffffff, 1, 1); }",
	})
	warpReq := httptest.NewRequest(http.MethodPost, "/api/gpu/hipify", bytes.NewReader(warpBody))
	warpReq.Header.Set("Authorization", "Bearer "+token)
	warpReq.Header.Set("Content-Type", "application/json")
	warpRec := httptest.NewRecorder()
	mux.ServeHTTP(warpRec, warpReq)
	if warpRec.Code != http.StatusOK {
		t.Fatalf("warp hipify expected 200, got %d", warpRec.Code)
	}
	var warpRes struct {
		Success bool `json:"success"`
		Report  struct {
			HasWarpAssumptions bool `json:"has_warp_assumptions"`
		} `json:"report"`
	}
	_ = json.Unmarshal(warpRec.Body.Bytes(), &warpRes)
	if warpRes.Success || !warpRes.Report.HasWarpAssumptions {
		t.Errorf("expected warp blocker to fail translation and flag has_warp_assumptions, got %+v", warpRes)
	}

	// 4. HIPIFY inline PTX asm("...")
	ptxBody, _ := json.Marshal(map[string]string{
		"source": "__device__ int p() { int x; asm(\"mov.u32 %0, 1;\" : \"=r\"(x)); return x; }",
	})
	ptxReq := httptest.NewRequest(http.MethodPost, "/api/gpu/hipify", bytes.NewReader(ptxBody))
	ptxReq.Header.Set("Authorization", "Bearer "+token)
	ptxReq.Header.Set("Content-Type", "application/json")
	ptxRec := httptest.NewRecorder()
	mux.ServeHTTP(ptxRec, ptxReq)
	if ptxRec.Code != http.StatusOK {
		t.Fatalf("ptx hipify expected 200, got %d", ptxRec.Code)
	}
	var ptxRes struct {
		Success bool `json:"success"`
		Report  struct {
			HasInlinePTX bool `json:"has_inline_ptx"`
		} `json:"report"`
	}
	_ = json.Unmarshal(ptxRec.Body.Bytes(), &ptxRes)
	if ptxRes.Success || !ptxRes.Report.HasInlinePTX {
		t.Errorf("expected inline PTX asm(\"...\") to fail translation and flag has_inline_ptx, got %+v", ptxRes)
	}

	// 5. GPU Run rejects invalid task_type -> 400 Bad Request
	for _, badType := range []string{"", "gemm", "matmul"} {
		badBody, _ := json.Marshal(map[string]any{
			"task_type": badType,
			"batches":   5,
		})
		badReq := httptest.NewRequest(http.MethodPost, "/api/gpu/run", bytes.NewReader(badBody))
		badReq.Header.Set("Authorization", "Bearer "+token)
		badReq.Header.Set("Content-Type", "application/json")
		badRec := httptest.NewRecorder()
		mux.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Errorf("POST /api/gpu/run with task_type=%q expected 400, got %d: %s", badType, badRec.Code, badRec.Body.String())
		}
	}

	// 6. GPU Run for inference & training -> simulated: true + task recorded in GET /api/tasks
	for _, taskType := range []string{"inference", "training"} {
		runBody, _ := json.Marshal(map[string]any{
			"task_type": taskType,
			"batches":   5,
		})
		runReq := httptest.NewRequest(http.MethodPost, "/api/gpu/run", bytes.NewReader(runBody))
		runReq.Header.Set("Authorization", "Bearer "+token)
		runReq.Header.Set("Content-Type", "application/json")
		runRec := httptest.NewRecorder()
		mux.ServeHTTP(runRec, runReq)
		if runRec.Code != http.StatusOK {
			t.Fatalf("POST /api/gpu/run (%s) expected 200, got %d: %s", taskType, runRec.Code, runRec.Body.String())
		}
		var runRes map[string]any
		_ = json.Unmarshal(runRec.Body.Bytes(), &runRes)
		if runRes["simulated"] != true {
			t.Errorf("expected simulated=true for %s, got %v", taskType, runRes["simulated"])
		}
		if runRes["status"] != "completed" {
			t.Errorf("expected status=completed for %s, got %v", taskType, runRes["status"])
		}
	}

	tasksReq := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	tasksReq.Header.Set("Authorization", "Bearer "+token)
	tasksRec := httptest.NewRecorder()
	mux.ServeHTTP(tasksRec, tasksReq)
	var tasksRes struct {
		Tasks []ClusterTask `json:"tasks"`
		Count int           `json:"count"`
	}
	_ = json.Unmarshal(tasksRec.Body.Bytes(), &tasksRes)
	if tasksRes.Count != 2 {
		t.Fatalf("expected 2 GPU tasks recorded in GET /api/tasks, got %d", tasksRes.Count)
	}
	seenInf, seenTrain := false, false
	for _, task := range tasksRes.Tasks {
		if strings.Contains(task.ClassAd, `"inference"`) {
			seenInf = true
		}
		if strings.Contains(task.ClassAd, `"training"`) {
			seenTrain = true
		}
	}
	if !seenInf || !seenTrain {
		t.Errorf("expected both inference and training tasks in /api/tasks, got %+v", tasksRes.Tasks)
	}
}

func TestCodeRun_ValidationAndNoDockerFallback(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()

	// 1. Empty source / invalid JSON / out-of-range timeout -> 400
	for _, b := range []string{
		`{"language":"python","source":""}`,
		`{bad`,
		`{"language":"python","source":"print(1)","timeout":31}`,
		`{"language":"python","source":"print(1)","timeout":-5}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/code/run", strings.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /api/code/run with %q expected 400, got %d", b, rec.Code)
		}
	}

	// 2. Local execution with Docker disabled -> 503 structured error JSON + FAILED (NO_DOCKER) task
	runBody := `{"peer_id":"local","language":"python","source":"print('hello')"}`
	req := httptest.NewRequest(http.MethodPost, "/api/code/run", strings.NewReader(runBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable structured error JSON, got %d: %s", rec.Code, rec.Body.String())
	}

	var res map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to decode JSON: %v", err)
	}
	if res["exit_code"] != float64(-1) {
		t.Errorf("expected exit_code -1, got %v", res["exit_code"])
	}
	if errMsg, _ := res["error"].(string); !strings.Contains(errMsg, "Docker") {
		t.Errorf("expected structured Docker error message, got %q", errMsg)
	}

	tasksReq := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	tasksReq.Header.Set("Authorization", "Bearer "+token)
	tasksRec := httptest.NewRecorder()
	mux.ServeHTTP(tasksRec, tasksReq)
	var tasksRes struct {
		Tasks []ClusterTask `json:"tasks"`
	}
	_ = json.Unmarshal(tasksRec.Body.Bytes(), &tasksRes)
	if len(tasksRes.Tasks) != 1 || tasksRes.Tasks[0].Status != "FAILED (NO_DOCKER)" {
		t.Fatalf("expected 1 task with status FAILED (NO_DOCKER), got %+v", tasksRes.Tasks)
	}
}

func TestEventsWS_AuthOriginAndLiveBroadcast(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	srv := httptest.NewServer(mux)
	defer srv.Close()
	s.SetActivePort(0) // allow dynamic httptest server loopback port

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/events"

	// 1. Unauthorized upgrade -> 401
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil {
		t.Fatalf("expected unauthorized /api/events upgrade to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got resp=%v err=%v", resp, err)
	}

	// 2. Foreign Origin -> 403
	evilHdr := http.Header{"Origin": {"http://evil.example.com"}}
	_, resp2, err2 := websocket.DefaultDialer.Dial(wsURL+"?token="+s.SessionToken(), evilHdr)
	if err2 == nil {
		t.Fatalf("expected foreign Origin /api/events upgrade to fail")
	}
	if resp2 == nil || resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden, got resp=%v err=%v", resp2, err2)
	}

	// 3. Valid ?token=<sessionToken> upgrade receives live Broadcast JSON event
	conn, _, err := websocket.DefaultDialer.Dial(wsURL+"?token="+s.SessionToken(), nil)
	if err != nil {
		t.Fatalf("valid /api/events WebSocket dial failed: %v", err)
	}
	defer conn.Close()

	s.Broadcast("ws_live_test", "peer-ws-1", "hello live ws", map[string]string{"key": "val"})

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var got EventMessage
	if err := conn.ReadJSON(&got); err != nil {
		t.Fatalf("ReadJSON failed: %v", err)
	}
	if got.Type != "ws_live_test" || got.PeerID != "peer-ws-1" || got.Message != "hello live ws" {
		t.Fatalf("unexpected WebSocket event received: %+v", got)
	}
}

func TestWebAssets_NoInlineXSSAndValidJS(t *testing.T) {
	subFS, err := fs.Sub(embeddedWebFS, "web")
	if err != nil {
		t.Fatalf("fs.Sub(embeddedWebFS, web) failed: %v", err)
	}

	htmlBytes, err := fs.ReadFile(subFS, "index.html")
	if err != nil {
		t.Fatalf("failed to read embedded web/index.html: %v", err)
	}
	htmlContent := string(htmlBytes)

	// 1. Check all local <script src="..."> and <link href="..."> assets exist in embeddedWebFS
	reSrc := regexp.MustCompile(`(?i)<script[^>]+src=["']([^"']+)["']`)
	reHref := regexp.MustCompile(`(?i)<link[^>]+href=["']([^"']+)["']`)
	referencedLocal := make(map[string]bool)

	checkLocalAsset := func(rawRef string) {
		if strings.HasPrefix(rawRef, "http://") || strings.HasPrefix(rawRef, "https://") || strings.HasPrefix(rawRef, "//") {
			t.Errorf("external CDN/network asset %q forbidden in offline web/index.html", rawRef)
			return
		}
		clean := strings.TrimPrefix(rawRef, "/")
		if clean == "" {
			return
		}
		if _, statErr := fs.Stat(subFS, clean); statErr != nil {
			t.Errorf("index.html references local asset %q which is missing from embeddedWebFS: %v", rawRef, statErr)
		}
		referencedLocal[clean] = true
	}

	for _, m := range reSrc.FindAllStringSubmatch(htmlContent, -1) {
		checkLocalAsset(m[1])
	}
	for _, m := range reHref.FindAllStringSubmatch(htmlContent, -1) {
		checkLocalAsset(m[1])
	}

	// 2. Scan all embedded .html and .js files for inline onclick="...${ interpolation (XSS regression)
	// and verify no unreferenced JS/CSS dead assets exist in web/
	reInlineXSS := regexp.MustCompile(`(?i)on[a-z]+\s*=\s*["'][^"']*\$\{`)
	err = fs.WalkDir(subFS, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		if strings.HasSuffix(p, ".js") || strings.HasSuffix(p, ".css") {
			if !referencedLocal[p] {
				t.Errorf("unreferenced dead frontend asset %q found in embeddedWebFS", p)
			}
		}
		if strings.HasSuffix(p, ".html") || strings.HasSuffix(p, ".js") {
			data, readErr := fs.ReadFile(subFS, p)
			if readErr != nil {
				return readErr
			}
			if match := reInlineXSS.FindString(string(data)); match != "" {
				t.Errorf("inline event handler template interpolation detected in %s: %q", p, match)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir embeddedWebFS failed: %v", err)
	}
}

func TestAPI_FleetNodesCacheDeduplicatesStatusAndFleet(t *testing.T) {
	var hits atomic.Int32
	mockCoord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/nodes" {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"count":1,"nodes":["peer-cached-1"]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockCoord.Close()

	coordWSURL := "ws://" + mockCoord.Listener.Addr().String() + "/ws"
	s, mux, cleanup := setupTestServer(t, coordWSURL)
	defer cleanup()

	startCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.node.Start(startCtx); err != nil {
		t.Logf("node start note (expected if no ws): %v", err)
	}

	token := s.SessionToken()
	hitsBefore := hits.Load()

	// Issue /api/status followed immediately by /api/fleet
	req1 := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req1.Header.Set("Authorization", "Bearer "+token)
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET /api/status expected 200, got %d", rec1.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/fleet", nil)
	req2.Header.Set("Authorization", "Bearer "+token)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /api/fleet expected 200, got %d", rec2.Code)
	}

	if gotHits := hits.Load() - hitsBefore; gotHits != 1 {
		t.Fatalf("expected 3s fleet cache to issue exactly 1 coordinator /api/nodes request across /api/status + /api/fleet, got %d", gotHits)
	}
}

func TestHandleSamples_ExecutableRelativeFallback(t *testing.T) {
	base := t.TempDir()

	// 1. CWD has no samples; fallback to ../samples relative to executable
	cwdEmpty := filepath.Join(base, "cwd-empty")
	_ = os.MkdirAll(cwdEmpty, 0755)
	parentSamples := filepath.Join(base, "samples")
	_ = os.MkdirAll(parentSamples, 0755)
	binDir := filepath.Join(base, "bin")
	_ = os.MkdirAll(binDir, 0755)
	exeInBin := filepath.Join(binDir, "unicompute-gui")

	if got := resolveSamplesDir(cwdEmpty, exeInBin); got != parentSamples {
		t.Fatalf("expected fallback to %q, got %q", parentSamples, got)
	}

	// 2. If ../samples does not exist, fallback to exeDir/samples
	isolatedRoot := filepath.Join(base, "isolated")
	exeSubDir := filepath.Join(isolatedRoot, "app")
	exeSamples := filepath.Join(exeSubDir, "samples")
	_ = os.MkdirAll(exeSamples, 0755)
	exeInApp := filepath.Join(exeSubDir, "unicompute-gui")
	if got := resolveSamplesDir(cwdEmpty, exeInApp); got != exeSamples {
		t.Fatalf("expected fallback to %q, got %q", exeSamples, got)
	}

	// 3. CWD samples takes precedence over executable fallback
	cwdWithSamples := filepath.Join(base, "cwd-with-samples")
	cwdSamples := filepath.Join(cwdWithSamples, "samples")
	_ = os.MkdirAll(cwdSamples, 0755)
	if got := resolveSamplesDir(cwdWithSamples, exeInBin); got != cwdSamples {
		t.Fatalf("expected CWD samples %q to win, got %q", cwdSamples, got)
	}
}

func TestAPI_OriginEmptyPortBypassRejected(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()
	s.SetActivePort(8080)

	for _, origin := range []string{
		"http://localhost",
		"http://127.0.0.1",
		"https://localhost",
		"http://localhost:80",
		"javascript://localhost:8080",
		"ftp://localhost:8080",
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.Header.Set("Authorization", "Bearer "+s.SessionToken())
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403 Forbidden for Origin %q when activePort=8080, got %d", origin, rec.Code)
		}
	}

	// Uppercase loopback hostname with matching port should be accepted
	okReq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	okReq.Header.Set("Authorization", "Bearer "+s.SessionToken())
	okReq.Header.Set("Origin", "http://LOCALHOST:8080")
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Errorf("expected 200 OK for Origin http://LOCALHOST:8080 when activePort=8080, got %d", okRec.Code)
	}
}

func TestAuthBootstrap_OneTimeCookieAndCSRF(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	// 1. Forbidden Origin on /auth/bootstrap -> 403
	code := s.IssueBootstrapCode()
	badOriginReq := httptest.NewRequest(http.MethodGet, "/auth/bootstrap?code="+code, nil)
	badOriginReq.Header.Set("Origin", "http://evil.example.com")
	badOriginRec := httptest.NewRecorder()
	mux.ServeHTTP(badOriginRec, badOriginReq)
	if badOriginRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for foreign origin on /auth/bootstrap, got %d", badOriginRec.Code)
	}

	// 2. Valid code sets HttpOnly SameSite=Strict Path=/ cookie uc_session and redirects 303 to /
	req := httptest.NewRequest(http.MethodGet, "/auth/bootstrap?code="+code, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 See Other, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Errorf("expected redirect Location '/', got %q", loc)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("expected Cache-Control 'no-store', got %q", cc)
	}
	if rp := rec.Header().Get("Referrer-Policy"); rp != "no-referrer" {
		t.Errorf("expected Referrer-Policy 'no-referrer', got %q", rp)
	}
	var sessionCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatalf("expected %s cookie to be set", sessionCookieName)
	}
	if !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteStrictMode || sessionCookie.Path != "/" {
		t.Errorf("unexpected cookie attributes: %+v", sessionCookie)
	}

	// 3. Reused code rejected with 401
	reuseReq := httptest.NewRequest(http.MethodGet, "/auth/bootstrap?code="+code, nil)
	reuseRec := httptest.NewRecorder()
	mux.ServeHTTP(reuseRec, reuseReq)
	if reuseRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for reused bootstrap code, got %d", reuseRec.Code)
	}

	// 4. Expired code rejected with 401
	expiredCode := s.IssueBootstrapCode()
	s.bootstrapMu.Lock()
	s.bootstrapCodes[expiredCode] = time.Now().Add(-1 * time.Second)
	s.bootstrapMu.Unlock()
	expReq := httptest.NewRequest(http.MethodGet, "/auth/bootstrap?code="+expiredCode, nil)
	expRec := httptest.NewRecorder()
	mux.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired bootstrap code, got %d", expRec.Code)
	}

	// 5. Cookie authenticates REST API, while still enforcing Origin and Content-Type CSRF defenses
	okReq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	okReq.AddCookie(sessionCookie)
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 with uc_session cookie, got %d", okRec.Code)
	}

	csrfOriginReq := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"class_ad":"x"}`))
	csrfOriginReq.AddCookie(sessionCookie)
	csrfOriginReq.Header.Set("Origin", "http://localhost")
	csrfOriginReq.Header.Set("Content-Type", "application/json")
	csrfOriginRec := httptest.NewRecorder()
	mux.ServeHTTP(csrfOriginRec, csrfOriginReq)
	if csrfOriginRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF origin check with cookie, got %d", csrfOriginRec.Code)
	}

	csrfCTReq := httptest.NewRequest(http.MethodPost, "/api/coordinator/settings", strings.NewReader(`{}`))
	csrfCTReq.AddCookie(sessionCookie)
	csrfCTReq.Header.Set("Content-Type", "text/plain")
	csrfCTRec := httptest.NewRecorder()
	mux.ServeHTTP(csrfCTRec, csrfCTReq)
	if csrfCTRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 Content-Type check with cookie, got %d", csrfCTRec.Code)
	}

	// 6. Cookie authenticates /api/events WebSocket upgrade
	srv := httptest.NewServer(mux)
	defer srv.Close()
	s.SetActivePort(0)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/events"
	wsHdr := http.Header{"Cookie": {sessionCookie.Name + "=" + sessionCookie.Value}}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, wsHdr)
	if err != nil {
		t.Fatalf("expected /api/events WS upgrade with uc_session cookie to succeed: %v", err)
	}
	_ = conn.Close()
}

func TestTasks_MonotonicJobIDsNoCollision(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()
	if err := s.node.EnableGPU(gpu.ManagerConfig{
		StorageDir:         filepath.Join(t.TempDir(), "gpu"),
		IgnoreBattery:      true,
		IgnoreUserActivity: true,
	}); err != nil {
		t.Fatalf("EnableGPU failed: %v", err)
	}

	token := s.SessionToken()
	const perHandler = 25
	const total = perHandler * 2
	seen := make(map[string]bool)
	var seenMu sync.Mutex
	var wg sync.WaitGroup

	for range perHandler {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, "/api/code/run", strings.NewReader(`{"peer_id":"local","language":"python","source":"print(1)"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			var resp struct {
				JobID string `json:"job_id"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusServiceUnavailable || !strings.HasPrefix(resp.JobID, "code-") {
				t.Errorf("unexpected /api/code/run response (status=%d): %s", rec.Code, rec.Body.String())
				return
			}
			seenMu.Lock()
			if seen[resp.JobID] {
				t.Errorf("duplicate JobID detected: %s", resp.JobID)
			}
			seen[resp.JobID] = true
			seenMu.Unlock()
		})
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, "/api/gpu/run", strings.NewReader(`{"task_type":"inference","batches":1}`))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			var resp struct {
				JobID string `json:"job_id"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK || !strings.HasPrefix(resp.JobID, "gpu-job-") {
				t.Errorf("unexpected /api/gpu/run response (status=%d): %s", rec.Code, rec.Body.String())
				return
			}
			seenMu.Lock()
			if seen[resp.JobID] {
				t.Errorf("duplicate JobID detected: %s", resp.JobID)
			}
			seen[resp.JobID] = true
			seenMu.Unlock()
		})
	}
	wg.Wait()
	if len(seen) != total {
		t.Fatalf("expected %d unique JobIDs, got %d", total, len(seen))
	}

	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tasks expected 200, got %d", rec.Code)
	}
	var res struct {
		Tasks []ClusterTask `json:"tasks"`
		Count int           `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to decode /api/tasks: %v", err)
	}
	if res.Count != total {
		t.Fatalf("expected %d recorded tasks, got %d", total, res.Count)
	}
	for _, task := range res.Tasks {
		if !seen[task.JobID] {
			t.Errorf("unexpected JobID in /api/tasks: %q", task.JobID)
		}
	}
}

func TestGPURun_BatchesValidationAndSimulatedFields(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()
	if err := s.node.EnableGPU(gpu.ManagerConfig{
		StorageDir:         filepath.Join(t.TempDir(), "gpu"),
		IgnoreBattery:      true,
		IgnoreUserActivity: true,
	}); err != nil {
		t.Fatalf("EnableGPU failed: %v", err)
	}
	token := s.SessionToken()

	for _, badBatches := range []int{-1, 501} {
		body, _ := json.Marshal(map[string]any{"task_type": "training", "batches": badBatches})
		req := httptest.NewRequest(http.MethodPost, "/api/gpu/run", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for batches=%d, got %d", badBatches, rec.Code)
		}
	}

	body, _ := json.Marshal(map[string]any{"title": "Test Train", "task_type": "training", "batches": 3})
	req := httptest.NewRequest(http.MethodPost, "/api/gpu/run", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	s.tasksMu.RLock()
	if len(s.tasks) != 1 {
		s.tasksMu.RUnlock()
		t.Fatalf("expected 1 task, got %d", len(s.tasks))
	}
	task := s.tasks[0]
	s.tasksMu.RUnlock()
	if !task.Simulated || task.Title != "Test Train" || task.Status != "COMPLETED" || task.ExitCode == nil {
		t.Errorf("unexpected GPU ClusterTask fields: %+v", task)
	}
}

func TestCoordinatorStatus_DegradedAndURLParsing(t *testing.T) {
	if got := coordinatorHTTPBaseURL("wss://example.com:8443/ws?foo=bar"); got != "https://example.com:8443" {
		t.Errorf("unexpected coordinatorHTTPBaseURL: %q", got)
	}
	if got := coordinatorHTTPBaseURL("ws://127.0.0.1:8080/prefix/ws"); got != "http://127.0.0.1:8080/prefix" {
		t.Errorf("unexpected coordinatorHTTPBaseURL with prefix: %q", got)
	}
	if got := coordinatorHTTPBaseURL("wss://example.com:8443/ws/"); got != "https://example.com:8443" {
		t.Errorf("unexpected coordinatorHTTPBaseURL with trailing slash: %q", got)
	}

	mockCoord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"healthy"}`))
		case "/api/nodes":
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer mockCoord.Close()

	s, mux, cleanup := setupTestServer(t, "ws://"+mockCoord.Listener.Addr().String()+"/ws")
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/api/coordinator/status", nil)
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var data map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &data)
	if data["status"] != "DEGRADED" {
		t.Errorf("expected DEGRADED for 500 /api/nodes, got %v", data["status"])
	}
	if _, hasThrottled := data["throttled_count"]; hasThrottled {
		t.Errorf("expected fake throttled_count field to be removed")
	}
	if _, hasUnknown := data["unknown_peers_count"]; !hasUnknown {
		t.Errorf("expected unknown_peers_count field in response")
	}
}

func TestHandleSamples_RelativeSecurityClassificationAndExtraExts(t *testing.T) {
	base := t.TempDir()
	// Put samples inside a parent directory containing "security" to verify full path is NOT matched
	root := filepath.Join(base, "my-security-workspace")
	pyDir := filepath.Join(root, "samples", "python")
	secDir := filepath.Join(root, "samples", "security")
	gpuDir := filepath.Join(root, "samples", "gpu")
	for _, d := range []string{pyDir, secDir, gpuDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(pyDir, "normal.py"), []byte("print(1)"), 0644)
	_ = os.WriteFile(filepath.Join(pyDir, "input.txt"), []byte("hello"), 0644)
	_ = os.WriteFile(filepath.Join(secDir, "leak.py"), []byte("pass"), 0644)
	_ = os.WriteFile(filepath.Join(gpuDir, "model.json"), []byte("{}"), 0644)

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/api/samples", nil)
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/samples failed: %d", rec.Code)
	}
	var res struct {
		Samples []struct {
			Name     string `json:"name"`
			Category string `json:"category"`
			Language string `json:"language"`
		} `json:"samples"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]string)
	for _, item := range res.Samples {
		byName[item.Name] = item.Category
	}
	if byName["normal.py"] != "Python Container (O2)" {
		t.Errorf("expected normal.py category 'Python Container (O2)', got %q", byName["normal.py"])
	}
	if byName["leak.py"] != "Security (O2)" {
		t.Errorf("expected leak.py category 'Security (O2)', got %q", byName["leak.py"])
	}
	if byName["input.txt"] != "Sample Data" {
		t.Errorf("expected input.txt category 'Sample Data', got %q", byName["input.txt"])
	}
	if byName["model.json"] != "GPU Model (O3)" {
		t.Errorf("expected model.json category 'GPU Model (O3)', got %q", byName["model.json"])
	}
}

func TestEventsWS_BacklogDedupAndNonBlockingBroadcast(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	srv := httptest.NewServer(mux)
	defer srv.Close()
	s.SetActivePort(0)

	s.Broadcast("backlog_1", "", "first", nil)
	s.Broadcast("backlog_2", "", "second", nil)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/events?token=" + s.SessionToken()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	s.Broadcast("live_3", "", "third", nil)

	var seqs []uint64
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for range 3 {
		var evt EventMessage
		if err := conn.ReadJSON(&evt); err != nil {
			t.Fatalf("ReadJSON failed: %v", err)
		}
		seqs = append(seqs, evt.Seq)
	}
	if !(seqs[0] < seqs[1] && seqs[1] < seqs[2]) {
		t.Fatalf("expected strictly increasing unique event Seq values, got %v", seqs)
	}

	// Non-blocking broadcast evicts stalled client with full send buffer using a separate disposable connection
	stalledConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("stalled dial failed: %v", err)
	}
	defer stalledConn.Close()

	done := make(chan struct{})
	s.wsMu.Lock()
	stalled := &wsClient{conn: stalledConn, send: make(chan EventMessage, 1)}
	stalled.send <- EventMessage{Seq: 999}
	s.wsClients[stalled] = true
	s.wsMu.Unlock()

	go func() {
		s.Broadcast("overflow_test", "", "should not block", nil)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("Broadcast blocked on stalled WebSocket client")
	}
	if !stalled.closed.Load() {
		t.Fatal("expected stalled client to be marked closed and evicted")
	}
}

func TestWorkerSettings_UpdatesLazyDockerAllowlist(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()
	s.SetCodeExecConfig(true, []string{"*"})

	body := `{"code_allowlist":["peer-trusted-1"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/worker/settings", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/worker/settings expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	s.mu.RLock()
	got := append([]string(nil), s.codeExecAllowlist...)
	s.mu.RUnlock()
	if len(got) != 1 || got[0] != "peer-trusted-1" {
		t.Fatalf("expected lazy Docker allowlist to update to [peer-trusted-1], got %v", got)
	}
}

func TestCoordinatorStatus_NullNodesNormalizedToEmptySlice(t *testing.T) {
	mockCoord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"healthy"}`))
		case "/api/nodes":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"count":0,"nodes":null}`))
		}
	}))
	defer mockCoord.Close()

	s, mux, cleanup := setupTestServer(t, "ws://"+mockCoord.Listener.Addr().String()+"/ws")
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/api/coordinator/status", nil)
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var data map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &data)
	nodes, ok := data["node_ids"].([]any)
	if !ok || len(nodes) != 0 {
		t.Fatalf("expected node_ids to be empty JSON array [], got %#v", data["node_ids"])
	}
}

func TestCodeRun_RemoteConnectFailureReturns502(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:1/ws")
	defer cleanup()

	body := `{"peer_id":"peer-unreachable","language":"python","source":"print(1)","timeout":5}`
	req := httptest.NewRequest(http.MethodPost, "/api/code/run", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway on P2P auto-connect failure, got %d: %s", rec.Code, rec.Body.String())
	}
	var res map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("expected JSON body, got error: %v", err)
	}
	if res["job_id"] == "" || res["error"] == "" {
		t.Errorf("expected structured job_id and error in 502 body, got %v", res)
	}
}

func TestFavicon_ReturnsNoContent(t *testing.T) {
	_, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("GET /favicon.ico expected 204, got %d", rec.Code)
	}

	reqHead := httptest.NewRequest(http.MethodHead, "/favicon.ico", nil)
	recHead := httptest.NewRecorder()
	mux.ServeHTTP(recHead, reqHead)
	if recHead.Code != http.StatusNoContent {
		t.Fatalf("HEAD /favicon.ico expected 204, got %d", recHead.Code)
	}

	reqPost := httptest.NewRequest(http.MethodPost, "/favicon.ico", nil)
	recPost := httptest.NewRecorder()
	mux.ServeHTTP(recPost, reqPost)
	if recPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /favicon.ico expected 405, got %d", recPost.Code)
	}

	subFS, err := fs.Sub(embeddedWebFS, "web")
	if err != nil {
		t.Fatalf("fs.Sub(embeddedWebFS, web) failed: %v", err)
	}
	mux.Handle("/", http.FileServer(http.FS(subFS)))
	reqSVG := httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)
	recSVG := httptest.NewRecorder()
	mux.ServeHTTP(recSVG, reqSVG)
	if recSVG.Code != http.StatusOK {
		t.Fatalf("GET /favicon.svg expected 200, got %d", recSVG.Code)
	}
	if ct := recSVG.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Fatalf("GET /favicon.svg expected image/svg+xml Content-Type, got %q", ct)
	}
}

func TestShellExec_RemoteConnectFailureReturns502(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:1/ws")
	defer cleanup()

	body := `{"peer_id":"peer-unreachable","command":"echo hi"}`
	req := httptest.NewRequest(http.MethodPost, "/api/shell/exec", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway on shell auto-connect failure, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPeerStream_MessageTooLargeReturns413(t *testing.T) {
	hub, err := signaling.NewHub("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewHub failed: %v", err)
	}
	defer hub.Close()

	s, mux, cleanup := setupTestServer(t, hub.URL())
	defer cleanup()

	peerNode, err := node.NewNode(node.NodeConfig{
		NodeID:       "gui-stream-peer",
		PoolID:       "test-pool",
		StorageDir:   t.TempDir(),
		StorageQuota: 10 * 1024 * 1024,
		SignalingURL: hub.URL(),
	})
	if err != nil {
		t.Fatalf("NewNode peer failed: %v", err)
	}
	defer peerNode.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.node.Start(ctx); err != nil {
		t.Fatalf("s.node.Start failed: %v", err)
	}
	if err := peerNode.Start(ctx); err != nil {
		t.Fatalf("peerNode.Start failed: %v", err)
	}
	if _, err := s.node.ConnectPeer(ctx, "gui-stream-peer"); err != nil {
		t.Fatalf("ConnectPeer failed: %v", err)
	}

	payload, _ := json.Marshal(map[string]string{
		"peer_id": "gui-stream-peer",
		"message": strings.Repeat("x", 61*1024),
	})
	req := httptest.NewRequest(http.MethodPost, "/api/peer/stream", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+s.SessionToken())
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Request Entity Too Large for oversized stream message, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAPI_RejectsWhitespaceOnlyInputsWith400(t *testing.T) {
	s, mux, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	token := s.SessionToken()
	cases := []struct {
		name string
		path string
		body string
	}{
		{"shell exec whitespace command", "/api/shell/exec", `{"peer_id":"local","command":"   "}`},
		{"code run whitespace source", "/api/code/run", `{"peer_id":"local","language":"python","source":" \t\n "}`},
		{"gpu hipify whitespace source", "/api/gpu/hipify", `{"source":"   "}`},
		{"storage del whitespace blob_id", "/api/storage/del", `{"blob_id":"   "}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST %s with %s expected 400 Bad Request, got %d: %s", tc.path, tc.body, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestBootstrapCode_WithTTL(t *testing.T) {
	s, _, cleanup := setupTestServer(t, "ws://127.0.0.1:8080/ws")
	defer cleanup()

	before := time.Now()
	code := s.IssueBootstrapCodeWithTTL(headlessBootstrapCodeTTL)
	after := time.Now()

	s.bootstrapMu.Lock()
	exp, ok := s.bootstrapCodes[code]
	s.bootstrapMu.Unlock()
	if !ok {
		t.Fatal("expected issued headless bootstrap code to be stored")
	}
	if exp.Before(before.Add(headlessBootstrapCodeTTL)) || exp.After(after.Add(headlessBootstrapCodeTTL)) {
		t.Fatalf("unexpected headless bootstrap expiry %v (expected around %v + %v)", exp, before, headlessBootstrapCodeTTL)
	}

	for _, badTTL := range []time.Duration{0, -5 * time.Second} {
		b := time.Now()
		c := s.IssueBootstrapCodeWithTTL(badTTL)
		a := time.Now()
		s.bootstrapMu.Lock()
		gotExp, exists := s.bootstrapCodes[c]
		s.bootstrapMu.Unlock()
		if !exists {
			t.Fatalf("expected bootstrap code for ttl=%v to be stored", badTTL)
		}
		if gotExp.Before(b.Add(bootstrapCodeTTL)) || gotExp.After(a.Add(bootstrapCodeTTL)) {
			t.Fatalf("expected ttl=%v to fall back to %v, got expiry %v", badTTL, bootstrapCodeTTL, gotExp)
		}
	}
}
