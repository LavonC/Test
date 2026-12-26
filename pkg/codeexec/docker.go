package codeexec

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/unicompute/obj1/internal/capbuf"
)

const (
	managedContainerLabel = "unicompute.managed=true"
	ownerLabelKey         = "unicompute.owner"
)

// Config controls the sandbox limits. Use conservative defaults for code from
// other peers; increase these only for a fleet you trust.
type Config struct {
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
	MaxConcurrent  int
	MemoryLimit    string
	CPULimit       string
	// OwnerID scopes container labels and orphan reaping to a specific node/executor
	// instance so multiple local workers do not reap each other's containers.
	// Defaults to a random per-executor ID if unset.
	OwnerID string
	// Images optionally overrides the default container image per language
	// (keys: "c", "cpp", "python"), e.g. to pin immutable @sha256:... digests.
	Images map[string]string
	// WorkBaseDir is the parent directory for per-job bind-mounted source dirs.
	// When unset, it defaults to <UserCacheDir>/unicompute/sandbox_work (falling
	// back to <os.TempDir()>/unicompute-sandbox-work) created with 0700 perms.
	WorkBaseDir string
}

// DockerExecutor runs code in short-lived Linux containers managed by Docker.
type DockerExecutor struct {
	cfg   Config
	slots chan struct{}
}

func NewDockerExecutor(cfg Config) *DockerExecutor {
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 10 * time.Second
	}
	if cfg.MaxTimeout <= 0 || cfg.MaxTimeout > MaxTimeoutSeconds*time.Second {
		cfg.MaxTimeout = MaxTimeoutSeconds * time.Second
	}
	if cfg.DefaultTimeout > cfg.MaxTimeout {
		cfg.DefaultTimeout = cfg.MaxTimeout
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 2
	}
	if cfg.CPULimit == "" {
		cfg.CPULimit = "1.0"
	}
	cfg.OwnerID = strings.TrimSpace(cfg.OwnerID)
	if cfg.OwnerID == "" {
		var random [8]byte
		if _, err := rand.Read(random[:]); err == nil {
			cfg.OwnerID = "exec-" + hex.EncodeToString(random[:])
		} else {
			cfg.OwnerID = fmt.Sprintf("exec-%d", time.Now().UnixNano())
		}
	}
	if len(cfg.Images) > 0 {
		normalized := make(map[string]string, len(cfg.Images))
		for k, v := range cfg.Images {
			key := strings.ToLower(strings.TrimSpace(k))
			val := strings.TrimSpace(v)
			if key != "" && val != "" {
				normalized[key] = val
			}
		}
		cfg.Images = normalized
	} else {
		cfg.Images = nil
	}
	return &DockerExecutor{cfg: cfg, slots: make(chan struct{}, cfg.MaxConcurrent)}
}

// OwnerID returns the owner label value applied to containers launched by this executor.
func (e *DockerExecutor) OwnerID() string {
	return e.cfg.OwnerID
}

func (e *DockerExecutor) memoryLimitForLang(language string) string {
	if e.cfg.MemoryLimit != "" {
		return e.cfg.MemoryLimit
	}
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "c", "cpp":
		return "512m"
	default:
		return "256m"
	}
}

func (e *DockerExecutor) imageForLang(language, defaultImage string) string {
	if e.cfg.Images != nil {
		if pinned, ok := e.cfg.Images[strings.ToLower(strings.TrimSpace(language))]; ok && pinned != "" {
			return pinned
		}
	}
	return defaultImage
}

func defaultWorkBaseDir() string {
	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		return filepath.Join(cacheDir, "unicompute", "sandbox_work")
	}
	return filepath.Join(os.TempDir(), "unicompute-sandbox-work")
}

// Execute compiles/runs one job inside a constrained container. The Docker host
// itself is still part of the trusted computing base; this is not a VM boundary.
func (e *DockerExecutor) Execute(parent context.Context, req Request) Response {
	started := time.Now()
	resp := Response{JobID: req.JobID, Language: strings.ToLower(strings.TrimSpace(req.Language)), ExitCode: -1}
	if err := ValidateRequest(req); err != nil {
		resp.Error = err.Error()
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}

	timeout := e.cfg.DefaultTimeout
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}
	if timeout > e.cfg.MaxTimeout {
		timeout = e.cfg.MaxTimeout
	}
	jobCtx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	// Bound concurrent containers and include queue waiting in the job timeout.
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-jobCtx.Done():
		resp.TimedOut = errors.Is(jobCtx.Err(), context.DeadlineExceeded)
		resp.Error = "timed out waiting for an available worker slot"
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}

	isDefaultWorkBase := e.cfg.WorkBaseDir == ""
	workBaseDir := e.cfg.WorkBaseDir
	if isDefaultWorkBase {
		workBaseDir = defaultWorkBaseDir()
	}
	if err := os.MkdirAll(workBaseDir, 0700); err != nil {
		resp.Error = fmt.Sprintf("create sandbox work base directory: %v", err)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}
	if isDefaultWorkBase {
		if err := os.Chmod(workBaseDir, 0700); err != nil {
			resp.Error = fmt.Sprintf("set sandbox work base directory permissions: %v", err)
			resp.DurationMs = time.Since(started).Milliseconds()
			return resp
		}
	}
	workDir, err := os.MkdirTemp(workBaseDir, "unicompute-codejob-*")
	if err != nil {
		resp.Error = fmt.Sprintf("create temporary source directory: %v", err)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}
	defer os.RemoveAll(workDir)

	sourceName, image, command := languageRuntime(req.Language)
	if sourceName == "" {
		resp.Error = "unsupported language"
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}
	image = e.imageForLang(req.Language, image)
	sourcePath := filepath.Join(workDir, sourceName)
	if err := os.WriteFile(sourcePath, []byte(req.Source), 0644); err != nil {
		resp.Error = fmt.Sprintf("write source file: %v", err)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}
	// Docker runs as an unprivileged UID, so make the bind-mounted source
	// directory traversable and the source file readable before mounting it RO.
	if err := os.Chmod(workDir, 0755); err != nil {
		resp.Error = fmt.Sprintf("set source directory permissions: %v", err)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}
	if err := os.Chmod(sourcePath, 0644); err != nil {
		resp.Error = fmt.Sprintf("set source file permissions: %v", err)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		resp.Error = fmt.Sprintf("resolve source directory: %v", err)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}
	absDir, err = filepath.EvalSymlinks(absDir)
	if err != nil {
		resp.Error = fmt.Sprintf("resolve source directory symlinks: %v", err)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}

	containerName, err := randomContainerName()
	if err != nil {
		resp.Error = fmt.Sprintf("generate container name: %v", err)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}
	args := e.buildDockerArgsForLang(req.Language, containerName, absDir, image, command)
	cmd := exec.CommandContext(jobCtx, "docker", args...)
	cmd.Stdin = strings.NewReader(req.Stdin)
	stdout := capbuf.New(MaxOutputBytes)
	stderr := capbuf.New(MaxOutputBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	if runErr != nil {
		// A timeout or failure can terminate the Docker CLI before it removes the container.
		// Explicitly remove this uniquely named job container with a short independent
		// context (retrying once on failure) so timed-out programs do not leak resources.
		removeContainerWithRetry(containerName, jobCtx.Err() == nil)
	}

	resp.Stdout = stdout.String()
	resp.Stderr = stderr.String()
	resp.OutputTruncated = stdout.Truncated() || stderr.Truncated()
	if runErr != nil {
		if errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
			resp.TimedOut = true
			resp.Error = fmt.Sprintf("execution exceeded %s timeout", timeout)
		} else if errors.Is(jobCtx.Err(), context.Canceled) {
			resp.Error = "execution canceled"
		} else {
			if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
				resp.ExitCode = exitErr.ExitCode()
				if diag := detectDockerInfraError(resp.ExitCode, resp.Stderr); diag != "" {
					resp.Error = diag
				}
			} else {
				resp.Error = fmt.Sprintf("could not run Docker job (is Docker installed and running, and is the image available?): %v", runErr)
			}
		}
	} else {
		resp.ExitCode = 0
	}
	resp.DurationMs = time.Since(started).Milliseconds()
	return resp
}

func removeContainerWithRetry(containerName string, allowMissing bool) {
	removeOnce := func() error {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		out, err := exec.CommandContext(cleanupCtx, "docker", "rm", "-f", containerName).CombinedOutput()
		if err != nil {
			trimmed := strings.TrimSpace(string(out))
			if allowMissing && strings.Contains(strings.ToLower(trimmed), "no such container") {
				return nil
			}
			if trimmed != "" {
				return fmt.Errorf("%w: %s", err, trimmed)
			}
			return err
		}
		return nil
	}
	if err := removeOnce(); err != nil {
		log.Printf("[WARN] docker rm -f %s failed (retrying once after 200ms): %v", containerName, err)
		time.Sleep(200 * time.Millisecond)
		if retryErr := removeOnce(); retryErr != nil {
			log.Printf("[WARN] docker rm -f %s retry failed: %v", containerName, retryErr)
		}
	}
}

func detectDockerInfraError(exitCode int, stderr string) string {
	if exitCode != 125 && exitCode != 126 && exitCode != 127 {
		return ""
	}
	lower := strings.ToLower(stderr)
	indicators := []string{
		"unable to find image",
		"cannot connect to the docker daemon",
		"no such image",
		"permission denied",
	}
	for _, ind := range indicators {
		if strings.Contains(lower, ind) {
			detail := strings.TrimSpace(stderr)
			if len(detail) > 512 {
				detail = detail[:512] + "..."
			}
			return fmt.Sprintf("docker infrastructure error (exit %d): %s", exitCode, detail)
		}
	}
	return ""
}

func (e *DockerExecutor) buildDockerArgsForLang(language, containerName, absDir, image, command string) []string {
	memLimit := e.memoryLimitForLang(language)
	tmpfsMount := "/tmp:rw,noexec,nosuid,nodev,size=64m"
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "c", "cpp":
		tmpfsMount = "/tmp:rw,exec,nosuid,nodev,size=64m"
	}
	return []string{
		"run", "--rm", "-i",
		"--pull=never",
		"--label", managedContainerLabel,
		"--label", ownerLabelKey + "=" + e.cfg.OwnerID,
		"--name", containerName,
		"--network", "none",
		"--ipc", "none",
		"--memory", memLimit,
		"--memory-swap", memLimit,
		"--cpus", e.cfg.CPULimit,
		"--pids-limit", "64",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true",
		"--read-only",
		"--tmpfs", tmpfsMount,
		"--ulimit", "fsize=16777216:16777216",
		"--mount", "type=bind,source=" + absDir + ",target=/src,readonly",
		"--workdir", "/tmp",
		"--env", "HOME=/tmp",
		"--env", "TMPDIR=/tmp",
		"--user", "65534:65534",
		image,
		"sh", "-lc", command,
	}
}

func randomContainerName() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return "unicompute-job-" + hex.EncodeToString(random[:]), nil
}

func languageRuntime(language string) (sourceName, image, command string) {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "c":
		return "main.c", "gcc:14", "gcc -std=c17 -O1 -pipe /src/main.c -o /tmp/program && /tmp/program"
	case "cpp":
		return "main.cpp", "gcc:14", "g++ -std=c++17 -O1 -pipe /src/main.cpp -o /tmp/program && /tmp/program"
	case "python":
		return "main.py", "python:3.13-slim", "python -I -B /src/main.py"
	default:
		return "", "", ""
	}
}

// CheckDocker reports whether the Docker CLI can reach a Docker daemon.
func CheckDocker(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if len(bytes.TrimSpace(out)) > 0 {
			return fmt.Errorf("docker is not ready: %s", strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("docker is not ready: %w", err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return fmt.Errorf("docker returned an empty server version")
	}
	return nil
}

// ReapOrphanedContainers removes any leftover containers carrying both
// unicompute.managed=true and unicompute.owner=<ownerID>.
func ReapOrphanedContainers(ctx context.Context, ownerID string) error {
	ownerID = strings.TrimSpace(ownerID)
	if ownerID == "" {
		return errors.New("ownerID is required to reap orphaned containers")
	}
	listCmd := exec.CommandContext(
		ctx, "docker", "ps", "-aq",
		"--filter", "label="+managedContainerLabel,
		"--filter", "label="+ownerLabelKey+"="+ownerID,
	)
	var stderr bytes.Buffer
	listCmd.Stderr = &stderr
	out, err := listCmd.Output()
	if err != nil {
		if trimmed := strings.TrimSpace(stderr.String()); trimmed != "" {
			return fmt.Errorf("list orphaned containers: %s", trimmed)
		}
		return fmt.Errorf("list orphaned containers: %w", err)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil
	}
	args := append([]string{"rm", "-f"}, ids...)
	rmOut, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		if trimmed := strings.TrimSpace(string(rmOut)); trimmed != "" {
			return fmt.Errorf("remove orphaned containers: %s", trimmed)
		}
		return fmt.Errorf("remove orphaned containers: %w", err)
	}
	return nil
}
