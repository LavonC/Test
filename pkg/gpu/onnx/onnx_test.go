package onnx

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unicompute/obj1/pkg/blobstore"
)

func TestCheckpoint_SaveLoadAndIntegrity(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "onnx-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	ckptPath := filepath.Join(tmpDir, "model_checkpoint.ckpt")

	original := Checkpoint{
		JobID:        "job-12345",
		ModelHash:    "deadbeefcafebabe",
		Step:         100,
		Epoch:        2,
		Loss:         0.4523,
		LearningRate: 0.001,
		Weights: map[string][]float32{
			"layer1.weight": {0.1, -0.2, 0.5, 0.8},
			"layer1.bias":   {0.01, 0.02},
		},
		OptimizerState: map[string][]float32{
			"m.layer1.weight": {0.001, 0.002, 0.003, 0.004},
		},
	}

	hash, err := SaveCheckpoint(original, ckptPath)
	if err != nil {
		t.Fatalf("SaveCheckpoint failed: %v", err)
	}
	if hash == "" {
		t.Fatal("Expected non-empty SHA-256 hash")
	}

	loaded, err := LoadCheckpoint(ckptPath)
	if err != nil {
		t.Fatalf("LoadCheckpoint failed: %v", err)
	}

	if loaded.JobID != original.JobID || loaded.Step != original.Step || len(loaded.Weights) != 2 {
		t.Errorf("Loaded checkpoint does not match original: %+v", loaded)
	}

	// Test tampering detection
	data, _ := os.ReadFile(ckptPath)
	// Mutate one byte in data without updating checksum
	corrupted := append([]byte(nil), data...)
	for i := 0; i < len(corrupted)-10; i++ {
		if corrupted[i] == '1' && corrupted[i+1] == '0' && corrupted[i+2] == '0' {
			corrupted[i] = '9' // Change step 100 to 900
			break
		}
	}
	_ = os.WriteFile(ckptPath, corrupted, 0644)

	_, err = LoadCheckpoint(ckptPath)
	if err == nil {
		t.Error("Expected integrity check error on corrupted checkpoint, got nil")
	}
}

func TestTrainingLoop_PreemptionAndCheckpointResumption(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "onnx-train-*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	ckptPath := filepath.Join(tmpDir, "updated_checkpoint.ckpt")

	initialCkpt := Checkpoint{
		JobID:     "job-training-test",
		ModelHash: "hash-model-v1",
		Step:      0,
		Loss:      2.0,
		Weights: map[string][]float32{
			"w": {0.5, 0.5},
		},
	}

	engine := NewSessionEngine(ModelConfig{BatchSize: 16}, initialCkpt)

	// Simulate watchdog preemption after 20ms
	go func() {
		time.Sleep(20 * time.Millisecond)
		engine.TriggerPreempt("Student started 3D game (GPU contention)")
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result, err := engine.RunTrainingLoop(ctx, 1000, 5, ckptPath)
	if err != nil {
		t.Fatalf("RunTrainingLoop returned unexpected error: %v", err)
	}

	if !result.Preempted {
		t.Fatal("Expected training loop to be preempted by simulated watchdog")
	}
	if result.TotalSteps <= 0 {
		t.Errorf("Expected preempted result TotalSteps > 0, got %d", result.TotalSteps)
	}
	if result.FinalLoss >= 2.0 {
		t.Errorf("Expected preempted result FinalLoss < 2.0, got %f", result.FinalLoss)
	}
	if result.PreemptReason != "Student started 3D game (GPU contention)" {
		t.Errorf("Unexpected preempt reason: %s", result.PreemptReason)
	}

	// Verify that checkpoint was written and can be loaded
	resumedCkpt, err := LoadCheckpoint(ckptPath)
	if err != nil {
		t.Fatalf("Failed to load saved preemption checkpoint: %v", err)
	}

	if resumedCkpt.Step <= 0 {
		t.Errorf("Expected resumed checkpoint step > 0, got %d", resumedCkpt.Step)
	}

	// Resuming on a second engine (simulating migration to next laptop)
	secondEngine := NewSessionEngine(ModelConfig{BatchSize: 16}, resumedCkpt)
	secondResult, err := secondEngine.RunTrainingLoop(context.Background(), 10, 5, ckptPath)
	if err != nil {
		t.Fatalf("Second engine failed: %v", err)
	}

	if secondResult.TotalSteps <= resumedCkpt.Step {
		t.Errorf("Expected second engine to advance beyond step %d, got %d", resumedCkpt.Step, secondResult.TotalSteps)
	}
	if secondResult.CurrentEpoch != resumedCkpt.Epoch+2 {
		t.Errorf("Expected epoch to advance by 2 (10 batches / checkpointEvery 5), got %d (from %d)", secondResult.CurrentEpoch, resumedCkpt.Epoch)
	}
}

func TestCheckpointReader_BlobStorePutAndRoundTrip(t *testing.T) {
	store, err := blobstore.NewDiskBlobStore(blobstore.Config{
		RootDir:    t.TempDir(),
		QuotaBytes: 10 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("NewDiskBlobStore failed: %v", err)
	}
	defer store.Close()

	ckpt := Checkpoint{
		JobID:        "job-blob-test",
		ModelHash:    "abc123",
		Step:         7,
		Epoch:        1,
		Loss:         0.5,
		LearningRate: 0.01,
		Weights:      map[string][]float32{"w": {1.0, 2.0}},
	}

	r, blobCID, err := CheckpointReader(ckpt)
	if err != nil {
		t.Fatalf("CheckpointReader failed: %v", err)
	}

	if _, err := store.Put(blobCID, r); err != nil {
		t.Fatalf("blobstore.Put failed with CheckpointReader CID %s: %v", blobCID, err)
	}

	rc, err := store.Get(blobCID)
	if err != nil {
		t.Fatalf("blobstore.Get failed: %v", err)
	}
	defer rc.Close()

	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}

	loaded, err := DeserializeCheckpoint(data)
	if err != nil {
		t.Fatalf("DeserializeCheckpoint failed: %v", err)
	}
	if loaded.JobID != ckpt.JobID || loaded.Step != ckpt.Step {
		t.Fatalf("loaded checkpoint mismatch: %+v", loaded)
	}

	// Verify SaveCheckpoint still returns inner SHA256Checksum matching loaded.SHA256Checksum.
	ckptPath := filepath.Join(t.TempDir(), "ckpt.json")
	innerHash, err := SaveCheckpoint(ckpt, ckptPath)
	if err != nil {
		t.Fatalf("SaveCheckpoint failed: %v", err)
	}
	fromDisk, err := LoadCheckpoint(ckptPath)
	if err != nil {
		t.Fatalf("LoadCheckpoint failed: %v", err)
	}
	if fromDisk.SHA256Checksum != innerHash {
		t.Fatalf("expected inner checksum %q, got %q", innerHash, fromDisk.SHA256Checksum)
	}
}

func TestExecuteInference_RespectsCanceledContext(t *testing.T) {
	engine := NewSessionEngine(ModelConfig{}, Checkpoint{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := engine.ExecuteInference(ctx, map[string][]float32{"x": {1.0, 2.0}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestRunTrainingLoop_PropagatesFlushCheckpointErrors(t *testing.T) {
	// Create a regular file so using it as the parent directory deterministically fails MkdirAll.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	badCkptPath := filepath.Join(blocker, "nested", "ckpt.json")

	// 1. Periodic checkpoint failure must be returned and keep progress fields accurate.
	eng1 := NewSessionEngine(ModelConfig{BatchSize: 4}, Checkpoint{Step: 2, Epoch: 1, Loss: 1.5})
	res1, err1 := eng1.RunTrainingLoop(context.Background(), 6, 3, badCkptPath)
	if err1 == nil || !strings.Contains(err1.Error(), "failed to flush periodic checkpoint") {
		t.Fatalf("expected periodic flush error, got err=%v", err1)
	}
	if res1.TotalSteps != 5 || res1.CurrentEpoch != 2 {
		t.Fatalf("expected progress at step 5 / epoch 2, got step=%d epoch=%d", res1.TotalSteps, res1.CurrentEpoch)
	}

	// 2. Final checkpoint failure (checkpointEvery > totalBatches) must preserve final step/epoch.
	eng2 := NewSessionEngine(ModelConfig{BatchSize: 4}, Checkpoint{Step: 0, Epoch: 0, Loss: 1.0})
	res2, err2 := eng2.RunTrainingLoop(context.Background(), 2, 10, badCkptPath)
	if err2 == nil {
		t.Fatalf("expected final flush error, got nil")
	}
	if res2.TotalSteps != 2 {
		t.Fatalf("expected final step=2 preserved on final flush error, got %d", res2.TotalSteps)
	}

	// 3. Cancel-time checkpoint failure must wrap ctx.Err() and report flush failure.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	eng3 := NewSessionEngine(ModelConfig{BatchSize: 4}, Checkpoint{Step: 1, Epoch: 0, Loss: 1.0})
	res3, err3 := eng3.RunTrainingLoop(ctx, 10, 5, badCkptPath)
	if !errors.Is(err3, context.Canceled) || !strings.Contains(err3.Error(), "checkpoint flush failed") {
		t.Fatalf("expected wrapped context.Canceled with flush failure, got err=%v", err3)
	}
	if !res3.Preempted || res3.CheckpointPath != "" {
		t.Fatalf("expected preempted=true and empty CheckpointPath on flush failure, got %+v", res3)
	}
}
