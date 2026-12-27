// Package blobstore provides a content-addressed local disk store with SHA-256 verification and quotas.
package blobstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	ErrQuotaExceeded    = errors.New("storage quota exceeded")
	ErrBlobNotFound     = errors.New("blob not found")
	ErrChecksumMismatch = errors.New("blob checksum mismatch")
	ErrInvalidID        = errors.New("invalid blob id")
	ErrStoreClosed      = errors.New("blob store closed")
)

// BlobInfo describes metadata about a stored blob.
type BlobInfo struct {
	ID        string    `json:"id"`
	Size      int64     `json:"size"`
	ModTime   time.Time `json:"mod_time"`
	SHA256    string    `json:"sha256"`
	IsCorrupt bool      `json:"is_corrupt,omitempty"`
}

// StorageUsage represents current quota and consumption.
type StorageUsage struct {
	QuotaBytes     int64 `json:"quota_bytes"`
	AllocatedBytes int64 `json:"allocated_bytes"`
	UsedBytes      int64 `json:"used_bytes"`
	FreeBytes      int64 `json:"free_bytes"`
	BlobCount      int64 `json:"blob_count"`
}

// Config holds configuration for BlobStore.
type Config struct {
	RootDir    string
	QuotaBytes int64 // Maximum storage capacity in bytes
}

// Store defines the interface required by Objectives 2, 3, 4, and 5.
type Store interface {
	Put(id string, r io.Reader) (int64, error)
	Get(id string) (io.ReadCloser, error)
	Has(id string) bool
	Delete(id string) error
	Stat(id string) (BlobInfo, error)
	List() ([]BlobInfo, error)
	Verify(id string) (bool, error)
	Scrub() ([]string, error)
	Usage() StorageUsage
	Close() error
}

// DiskBlobStore implements Store backed by the local filesystem with quota accounting.
type DiskBlobStore struct {
	mu            sync.RWMutex
	rootDir       string
	tmpDir        string
	dataDir       string
	quotaBytes    int64
	usedBytes     int64
	reservedBytes int64
	blobs         map[string]BlobInfo
	checksums     map[string]string // persisted SHA-256 checksums for non-64-char blob IDs
	closed        bool
}

var validBlobIDRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
var validLowerBlobIDRegex = regexp.MustCompile(`^[a-z0-9_-]{1,128}$`)

// ValidateID ensures an ID conforms to the strict allowlist ^[a-zA-Z0-9_-]{1,128}$.
func ValidateID(id string) error {
	if !validBlobIDRegex.MatchString(id) {
		return ErrInvalidID
	}
	return nil
}

// NormalizeID validates a blob ID and lowercases valid 64-character hex SHA-256 IDs.
// Non-64-character IDs must already be lowercase to prevent case-collision ambiguities.
func NormalizeID(id string) (string, error) {
	if err := ValidateID(id); err != nil {
		return "", err
	}
	if len(id) == 64 && IsHex(id) {
		return strings.ToLower(id), nil
	}
	if !validLowerBlobIDRegex.MatchString(id) {
		return "", ErrInvalidID
	}
	return id, nil
}

// NewDiskBlobStore initializes a new local blob store.
func NewDiskBlobStore(cfg Config) (*DiskBlobStore, error) {
	if cfg.RootDir == "" {
		return nil, errors.New("root directory is required")
	}
	if cfg.QuotaBytes <= 0 {
		// Default to 10 GiB if unspecified
		cfg.QuotaBytes = 10 * 1024 * 1024 * 1024
	}

	dataDir := filepath.Join(cfg.RootDir, "data")
	tmpDir := filepath.Join(cfg.RootDir, "tmp")

	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create data dir: %w", err)
	}
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create tmp dir: %w", err)
	}

	// Sweep any crash-orphaned staging files left in tmpDir from prior unclean exits.
	if entries, err := os.ReadDir(tmpDir); err == nil {
		for _, entry := range entries {
			_ = os.RemoveAll(filepath.Join(tmpDir, entry.Name()))
		}
	}

	s := &DiskBlobStore{
		rootDir:    cfg.RootDir,
		dataDir:    dataDir,
		tmpDir:     tmpDir,
		quotaBytes: cfg.QuotaBytes,
		blobs:      make(map[string]BlobInfo),
		checksums:  make(map[string]string),
	}

	s.loadChecksums()

	// Scan existing files and rebuild index and usage
	if err := s.scanExisting(); err != nil {
		return nil, fmt.Errorf("failed to scan existing blobs: %w", err)
	}

	return s, nil
}

func (s *DiskBlobStore) checksumsPath() string {
	return filepath.Join(s.rootDir, "checksums.json")
}

func (s *DiskBlobStore) loadChecksums() {
	data, err := os.ReadFile(s.checksumsPath())
	if err != nil {
		return
	}
	var loaded map[string]string
	if err := json.Unmarshal(data, &loaded); err != nil {
		return
	}
	for id, sum := range loaded {
		if norm, err := NormalizeID(id); err == nil && len(sum) == 64 && IsHex(sum) {
			s.checksums[norm] = strings.ToLower(sum)
		}
	}
}

func (s *DiskBlobStore) saveChecksumsLocked() error {
	data, err := json.MarshalIndent(s.checksums, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.rootDir, "checksums-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.checksumsPath()); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (s *DiskBlobStore) scanExisting() error {
	return filepath.WalkDir(s.dataDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		id, err := NormalizeID(d.Name())
		if err != nil {
			return nil
		}
		// Accept sharded path data/<id[:2]>/<id[2:4]>/<id> or legacy flat path data/<id>
		if path != s.shardedBlobPath(id) && path != s.flatBlobPath(id) {
			return nil
		}
		if _, exists := s.blobs[id]; exists {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}

		sha := ""
		if len(id) == 64 && isHex(id) {
			sha = id
		} else if persisted, ok := s.checksums[id]; ok && persisted != "" {
			sha = persisted
		} else {
			f, err := os.Open(path)
			if err == nil {
				hasher := sha256.New()
				if _, err := io.Copy(hasher, f); err == nil {
					sha = hex.EncodeToString(hasher.Sum(nil))
				}
				_ = f.Close()
			}
		}

		s.blobs[id] = BlobInfo{
			ID:      id,
			Size:    info.Size(),
			ModTime: info.ModTime(),
			SHA256:  sha,
		}
		s.usedBytes += info.Size()
		return nil
	})
}

func (s *DiskBlobStore) shardedBlobPath(id string) string {
	if len(id) >= 4 {
		return filepath.Join(s.dataDir, id[:2], id[2:4], id)
	}
	return filepath.Join(s.dataDir, id)
}

func (s *DiskBlobStore) flatBlobPath(id string) string {
	return filepath.Join(s.dataDir, id)
}

func (s *DiskBlobStore) resolveBlobPath(id string) string {
	sharded := s.shardedBlobPath(id)
	if _, err := os.Stat(sharded); err == nil {
		return sharded
	}
	flat := s.flatBlobPath(id)
	if _, err := os.Stat(flat); err == nil {
		return flat
	}
	return sharded
}

// Put writes data atomically from reader to store. If id matches a SHA256 hex string,
// it validates that the content hash matches id.
func (s *DiskBlobStore) Put(id string, r io.Reader) (int64, error) {
	normID, err := NormalizeID(id)
	if err != nil {
		return 0, err
	}
	id = normID

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, ErrStoreClosed
	}

	// If already present, return existing size without duplicating
	if existing, ok := s.blobs[id]; ok {
		s.mu.Unlock()
		return existing.Size, nil
	}
	s.mu.Unlock()

	// Write to temporary file first for atomic commit
	tmpFile, err := os.CreateTemp(s.tmpDir, "upload-*")
	if err != nil {
		return 0, fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()

	var myReserved int64
	releaseReservation := func() {
		if myReserved > 0 {
			s.mu.Lock()
			s.reservedBytes -= myReserved
			if s.reservedBytes < 0 {
				s.reservedBytes = 0
			}
			myReserved = 0
			s.mu.Unlock()
		}
	}
	defer releaseReservation()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	hasher := sha256.New()
	writer := io.MultiWriter(tmpFile, hasher)

	// Stream in bounded chunks, reserving staging bytes against quota headroom under s.mu
	// so concurrent Put calls cannot spike tmp/ past available quota.
	buf := make([]byte, 32*1024)
	var written int64
	for {
		nr, readErr := r.Read(buf)
		if nr > 0 {
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				_ = tmpFile.Close()
				return 0, ErrStoreClosed
			}
			avail := max(s.quotaBytes-s.usedBytes-s.reservedBytes, 0)
			if int64(nr) > avail {
				s.mu.Unlock()
				_ = tmpFile.Close()
				return 0, fmt.Errorf("%w: input exceeds available quota headroom (%d bytes)", ErrQuotaExceeded, avail)
			}
			s.reservedBytes += int64(nr)
			myReserved += int64(nr)
			s.mu.Unlock()

			if _, wErr := writer.Write(buf[:nr]); wErr != nil {
				_ = tmpFile.Close()
				return 0, fmt.Errorf("failed during write: %w", wErr)
			}
			written += int64(nr)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = tmpFile.Close()
			return 0, fmt.Errorf("failed during write: %w", readErr)
		}
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return 0, fmt.Errorf("failed to sync temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return 0, fmt.Errorf("failed to close temp file: %w", err)
	}

	calculatedHash := hex.EncodeToString(hasher.Sum(nil))

	s.mu.Lock()
	defer s.mu.Unlock()

	if myReserved > 0 {
		s.reservedBytes -= myReserved
		if s.reservedBytes < 0 {
			s.reservedBytes = 0
		}
		myReserved = 0
	}

	if s.closed {
		return 0, ErrStoreClosed
	}

	// Re-check under lock in case another goroutine committed the same blob ID concurrently
	if existing, ok := s.blobs[id]; ok {
		return existing.Size, nil
	}

	// Verify quota
	if s.usedBytes+written > s.quotaBytes {
		return 0, fmt.Errorf("%w: current %d + new %d > limit %d", ErrQuotaExceeded, s.usedBytes, written, s.quotaBytes)
	}

	// If ID looks like a SHA256 hash (64 hex characters), verify content-addressing
	if len(id) == 64 && isHex(id) {
		if calculatedHash != strings.ToLower(id) {
			return 0, fmt.Errorf("%w: expected %s, got %s", ErrChecksumMismatch, id, calculatedHash)
		}
	}

	targetPath := s.shardedBlobPath(id)
	if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
		return 0, fmt.Errorf("failed to create shard directory: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return 0, fmt.Errorf("failed to commit blob: %w", err)
	}

	info := BlobInfo{
		ID:      id,
		Size:    written,
		ModTime: time.Now(),
		SHA256:  calculatedHash,
	}
	s.blobs[id] = info
	s.usedBytes += written
	if len(id) != 64 || !isHex(id) {
		s.checksums[id] = calculatedHash
		if err := s.saveChecksumsLocked(); err != nil {
			delete(s.checksums, id)
			s.usedBytes -= written
			if s.usedBytes < 0 {
				s.usedBytes = 0
			}
			delete(s.blobs, id)
			_ = os.Remove(targetPath)
			return 0, fmt.Errorf("failed to persist checksums: %w", err)
		}
	}

	return written, nil
}

// Get returns a reader for the requested blob ID.
func (s *DiskBlobStore) Get(id string) (io.ReadCloser, error) {
	normID, err := NormalizeID(id)
	if err != nil {
		return nil, err
	}
	id = normID

	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return nil, ErrStoreClosed
	}

	if _, ok := s.blobs[id]; !ok {
		return nil, ErrBlobNotFound
	}

	file, err := os.Open(s.resolveBlobPath(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrBlobNotFound
		}
		return nil, err
	}
	return file, nil
}

// Has checks if a blob exists in store.
func (s *DiskBlobStore) Has(id string) bool {
	normID, err := NormalizeID(id)
	if err != nil {
		return false
	}
	id = normID

	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return false
	}
	_, ok := s.blobs[id]
	return ok
}

// Delete removes a blob from store and reclaims quota.
func (s *DiskBlobStore) Delete(id string) error {
	normID, err := NormalizeID(id)
	if err != nil {
		return err
	}
	id = normID

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return ErrStoreClosed
	}

	info, ok := s.blobs[id]
	if !ok {
		return ErrBlobNotFound
	}

	shardedPath := s.shardedBlobPath(id)
	if err := os.Remove(shardedPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	flatPath := s.flatBlobPath(id)
	if flatPath != shardedPath {
		if err := os.Remove(flatPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}

	s.usedBytes -= info.Size
	if s.usedBytes < 0 {
		s.usedBytes = 0
	}
	delete(s.blobs, id)
	if _, ok := s.checksums[id]; ok {
		delete(s.checksums, id)
		if err := s.saveChecksumsLocked(); err != nil {
			log.Printf("[WARN] blobstore failed to persist checksums after deleting %s: %v", id, err)
		}
	}
	return nil
}

// Stat returns metadata about a stored blob.
func (s *DiskBlobStore) Stat(id string) (BlobInfo, error) {
	normID, err := NormalizeID(id)
	if err != nil {
		return BlobInfo{}, err
	}
	id = normID

	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return BlobInfo{}, ErrStoreClosed
	}

	info, ok := s.blobs[id]
	if !ok {
		return BlobInfo{}, ErrBlobNotFound
	}
	return info, nil
}

// List returns all stored blobs.
func (s *DiskBlobStore) List() ([]BlobInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return nil, ErrStoreClosed
	}

	list := make([]BlobInfo, 0, len(s.blobs))
	for _, b := range s.blobs {
		list = append(list, b)
	}
	return list, nil
}

// Verify checks the cryptographic integrity of a stored blob against its SHA-256 hash.
func (s *DiskBlobStore) Verify(id string) (bool, error) {
	normID, err := NormalizeID(id)
	if err != nil {
		return false, err
	}

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return false, ErrStoreClosed
	}

	info, ok := s.blobs[normID]
	if !ok {
		s.mu.RUnlock()
		return false, ErrBlobNotFound
	}
	blobPath := s.resolveBlobPath(normID)
	s.mu.RUnlock()

	f, err := os.Open(blobPath)
	if err != nil {
		return false, err
	}
	defer f.Close()

	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return false, err
	}

	computed := hex.EncodeToString(hasher.Sum(nil))
	if info.SHA256 != "" && computed != info.SHA256 {
		return false, nil
	}
	if len(normID) == 64 && isHex(normID) && computed != normID {
		return false, nil
	}
	if info.SHA256 == "" && len(normID) != 64 {
		return false, nil
	}
	return true, nil
}

// Scrub scans and verifies all stored blobs, flags any corrupted files,
// and returns the slice of corrupted blob IDs.
func (s *DiskBlobStore) Scrub() ([]string, error) {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, ErrStoreClosed
	}
	ids := make([]string, 0, len(s.blobs))
	for id := range s.blobs {
		ids = append(ids, id)
	}
	s.mu.RUnlock()

	var corruptIDs []string
	for _, id := range ids {
		valid, err := s.Verify(id)
		if err != nil && (errors.Is(err, ErrBlobNotFound) || (os.IsNotExist(err) && !s.Has(id))) {
			continue
		}
		if err != nil || !valid {
			s.mu.Lock()
			if info, ok := s.blobs[id]; ok {
				info.IsCorrupt = true
				s.blobs[id] = info
			}
			s.mu.Unlock()
			corruptIDs = append(corruptIDs, id)
		}
	}
	return corruptIDs, nil
}

// Usage returns storage consumption and quota statistics.
func (s *DiskBlobStore) Usage() StorageUsage {
	s.mu.RLock()
	defer s.mu.RUnlock()

	free := max(s.quotaBytes-s.usedBytes, 0)

	return StorageUsage{
		QuotaBytes:     s.quotaBytes,
		AllocatedBytes: s.quotaBytes,
		UsedBytes:      s.usedBytes,
		FreeBytes:      free,
		BlobCount:      int64(len(s.blobs)),
	}
}

// Close closes the blob store and cleans up temporary files.
func (s *DiskBlobStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	_ = os.RemoveAll(s.tmpDir)
	return nil
}

// IsHex reports whether s consists exclusively of ASCII hexadecimal characters.
func IsHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func isHex(s string) bool {
	return IsHex(s)
}
