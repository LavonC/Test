package codeexec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRequestRoundTrip(t *testing.T) {
	want := Request{
		JobID:          "job-1",
		Language:       "CPP",
		Source:         "#include <iostream>\nint main(){ std::cout << \"ok\"; }",
		Stdin:          "sample input\n",
		TimeoutSeconds: 5,
	}
	wire, err := EncodeRequest(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeRequest(wire)
	if err != nil {
		t.Fatal(err)
	}
	if got.Language != "cpp" || got.Source != want.Source || got.Stdin != want.Stdin || got.JobID != want.JobID {
		t.Fatalf("round-trip mismatch: %#v", got)
	}
}

func TestRejectOversizeSource(t *testing.T) {
	req := Request{JobID: "job-2", Language: "python", Source: strings.Repeat("x", MaxSourceBytes+1)}
	if _, err := EncodeRequest(req); err == nil {
		t.Fatal("expected oversized source to be rejected")
	}
}

func TestResponseRoundTrip(t *testing.T) {
	want := Response{JobID: "job-3", Language: "python", Stdout: "hello\n", ExitCode: 0, DurationMs: 42}
	wire, err := EncodeResponse(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeResponse(wire)
	if err != nil {
		t.Fatal(err)
	}
	if got.JobID != want.JobID || got.Stdout != want.Stdout || got.ExitCode != want.ExitCode {
		t.Fatalf("round-trip mismatch: %#v", got)
	}
}

func TestDockerSandboxSecurityAndCppConfig(t *testing.T) {
	exec := NewDockerExecutor(Config{})
	if exec.cfg.MemoryLimit != "" {
		t.Fatalf("expected unset MemoryLimit override to remain empty, got %q", exec.cfg.MemoryLimit)
	}
	if exec.OwnerID() == "" {
		t.Fatalf("expected unset OwnerID to default to a random non-empty ID")
	}
	exec2 := NewDockerExecutor(Config{})
	if exec.OwnerID() == exec2.OwnerID() {
		t.Fatalf("expected distinct random OwnerIDs for separate executors, both got %q", exec.OwnerID())
	}

	srcName, image, cmd := languageRuntime("cpp")
	if srcName != "main.cpp" || image != "gcc:14" {
		t.Fatalf("unexpected cpp runtime: %q, %q", srcName, image)
	}
	if strings.Contains(cmd, "-O2") || !strings.Contains(cmd, "-O1") {
		t.Fatalf("expected C++ compile command to use -O1 instead of -O2, got %q", cmd)
	}

	args := exec.buildDockerArgsForLang("cpp", "test-container", "/tmp/work", image, cmd)
	joined := strings.Join(args, " ")

	required := []string{
		"--pull=never",
		"--label unicompute.managed=true",
		"--label unicompute.owner=" + exec.OwnerID(),
		"--network none",
		"--memory 512m",
		"--memory-swap 512m",
		"--cap-drop ALL",
		"--read-only",
		"--tmpfs /tmp:rw,exec,nosuid,nodev,size=64m",
		"--user 65534:65534",
		"--security-opt no-new-privileges:true",
	}
	for _, flag := range required {
		if !strings.Contains(joined, flag) {
			t.Errorf("expected docker args to contain %q; got %q", flag, joined)
		}
	}

	cArgs := exec.buildDockerArgsForLang("c", "test-c", "/tmp/work", "gcc:14", "gcc")
	cJoined := strings.Join(cArgs, " ")
	for _, flag := range []string{"--memory 512m", "--memory-swap 512m", "--pull=never", "--label unicompute.managed=true"} {
		if !strings.Contains(cJoined, flag) {
			t.Errorf("expected c docker args to contain %q; got %q", flag, cJoined)
		}
	}

	pySrc, pyImg, pyCmd := languageRuntime("python")
	if pySrc != "main.py" || pyImg != "python:3.13-slim" {
		t.Fatalf("unexpected python runtime: %q, %q", pySrc, pyImg)
	}
	pyArgs := exec.buildDockerArgsForLang("python", "test-py", "/tmp/work", pyImg, pyCmd)
	pyJoined := strings.Join(pyArgs, " ")
	for _, flag := range []string{
		"--pull=never",
		"--label unicompute.managed=true",
		"--memory 256m",
		"--memory-swap 256m",
		"--ipc none",
		"--tmpfs /tmp:rw,noexec,nosuid,nodev,size=64m",
	} {
		if !strings.Contains(pyJoined, flag) {
			t.Errorf("expected python docker args to contain %q; got %q", flag, pyJoined)
		}
	}

	overrideExec := NewDockerExecutor(Config{
		MemoryLimit: "128m",
		OwnerID:     "node-alpha",
		Images: map[string]string{
			"CPP": "gcc@sha256:deadbeef",
		},
	})
	overrideArgs := strings.Join(overrideExec.buildDockerArgsForLang("cpp", "test-ovr", "/tmp/work", image, cmd), " ")
	if !strings.Contains(overrideArgs, "--memory 128m") || !strings.Contains(overrideArgs, "--memory-swap 128m") {
		t.Errorf("expected explicit MemoryLimit override 128m, got %q", overrideArgs)
	}
	if !strings.Contains(overrideArgs, "--label unicompute.owner=node-alpha") {
		t.Errorf("expected explicit owner label unicompute.owner=node-alpha, got %q", overrideArgs)
	}
	if gotImg := overrideExec.imageForLang("cpp", image); gotImg != "gcc@sha256:deadbeef" {
		t.Errorf("expected pinned image override, got %q", gotImg)
	}
	if gotImg := overrideExec.imageForLang("python", pyImg); gotImg != pyImg {
		t.Errorf("expected unpinned language to keep default image %q, got %q", pyImg, gotImg)
	}
}

func TestDetectDockerInfraError(t *testing.T) {
	cases := []struct {
		name     string
		exitCode int
		stderr   string
		wantHit  bool
	}{
		{"exit 125 unable to find image", 125, "Unable to find image 'gcc:14' locally", true},
		{"exit 125 cannot connect", 125, "Cannot connect to the Docker daemon at unix:///var/run/docker.sock", true},
		{"exit 125 no such image", 125, "Error response from daemon: No such image: gcc:14", true},
		{"exit 126 permission denied", 126, "docker: permission denied while trying to connect", true},
		{"exit 127 unable to find image", 127, "Unable to find image 'python:3.13-slim' locally", true},
		{"exit 127 normal user command not found", 127, "sh: foo: command not found", false},
		{"exit 1 user error with text", 1, "Unable to find image in user output", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := detectDockerInfraError(tc.exitCode, tc.stderr)
			if tc.wantHit && got == "" {
				t.Fatalf("expected infra error diagnostic for exit=%d stderr=%q", tc.exitCode, tc.stderr)
			}
			if !tc.wantHit && got != "" {
				t.Fatalf("unexpected infra error diagnostic for exit=%d stderr=%q: %q", tc.exitCode, tc.stderr, got)
			}
		})
	}
}

func TestDefaultWorkBaseDir(t *testing.T) {
	dir := defaultWorkBaseDir()
	if dir == "" {
		t.Fatal("expected non-empty default work base dir")
	}
	if !strings.Contains(dir, "unicompute") {
		t.Fatalf("expected default work base dir to contain 'unicompute', got %q", dir)
	}
}

func installFakeDocker(t *testing.T) (logPath string) {
	t.Helper()
	binDir := t.TempDir()
	srcDir := t.TempDir()
	logPath = filepath.Join(t.TempDir(), "docker-calls.log")
	stateDir := t.TempDir()

	src := `package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func main() {
	logPath := os.Getenv("FAKE_DOCKER_LOG")
	stateDir := os.Getenv("FAKE_DOCKER_STATE")
	args := os.Args[1:]
	f, _ := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if f != nil {
		fmt.Fprintln(f, strings.Join(args, " "))
		f.Close()
	}
	mode := os.Getenv("FAKE_DOCKER_MODE")
	if len(args) >= 1 && args[0] == "ps" {
		switch mode {
		case "ps-error":
			fmt.Fprintln(os.Stderr, "Cannot connect to the Docker daemon")
			os.Exit(1)
		case "ps-empty":
			return
		default:
			fmt.Println("cid-1")
			fmt.Println("cid-2")
			return
		}
	}
	if len(args) >= 2 && args[0] == "rm" && args[1] == "-f" {
		countFile := filepath.Join(stateDir, "rm-count")
		b, _ := os.ReadFile(countFile)
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		n++
		_ = os.WriteFile(countFile, []byte(strconv.Itoa(n)), 0600)
		switch mode {
		case "rm-retry-ok":
			if n == 1 {
				fmt.Fprintln(os.Stderr, "daemon busy")
				os.Exit(1)
			}
			return
		case "rm-missing":
			fmt.Fprintln(os.Stderr, "Error response from daemon: No such container: "+strings.Join(args[2:], " "))
			os.Exit(1)
		default:
			return
		}
	}
	if len(args) >= 1 && args[0] == "run" {
		switch mode {
		case "run-missing-image":
			fmt.Fprintln(os.Stderr, "Unable to find image 'gcc@sha256:deadbeef' locally")
			os.Exit(125)
		case "run-user-exit1":
			fmt.Fprintln(os.Stderr, "syntax error")
			os.Exit(1)
		default:
			return
		}
	}
}
`
	srcPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(srcPath, []byte(src), 0600); err != nil {
		t.Fatalf("write fake docker source: %v", err)
	}
	binName := "docker"
	if runtime.GOOS == "windows" {
		binName = "docker.exe"
	}
	binPath := filepath.Join(binDir, binName)
	cmd := exec.Command("go", "build", "-o", binPath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake docker failed: %v\n%s", err, out)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER_LOG", logPath)
	t.Setenv("FAKE_DOCKER_STATE", stateDir)
	return logPath
}

func TestFakeDocker_ReapAndRetryAndInfraError(t *testing.T) {
	logPath := installFakeDocker(t)

	readLog := func() string {
		b, _ := os.ReadFile(logPath)
		return string(b)
	}
	resetLog := func() {
		_ = os.Remove(logPath)
		_ = os.Remove(filepath.Join(os.Getenv("FAKE_DOCKER_STATE"), "rm-count"))
	}

	t.Run("reap removes labeled containers", func(t *testing.T) {
		resetLog()
		t.Setenv("FAKE_DOCKER_MODE", "ps-two")
		if err := ReapOrphanedContainers(context.Background(), "node-1"); err != nil {
			t.Fatalf("ReapOrphanedContainers failed: %v", err)
		}
		got := readLog()
		if !strings.Contains(got, "ps -aq --filter label=unicompute.managed=true --filter label=unicompute.owner=node-1") {
			t.Fatalf("expected owner-scoped labeled ps call, got:\n%s", got)
		}
		if !strings.Contains(got, "rm -f cid-1 cid-2") {
			t.Fatalf("expected rm -f cid-1 cid-2 call, got:\n%s", got)
		}
	})

	t.Run("reap rejects empty ownerID", func(t *testing.T) {
		resetLog()
		if err := ReapOrphanedContainers(context.Background(), "   "); err == nil {
			t.Fatalf("expected error when ownerID is empty")
		}
		if readLog() != "" {
			t.Fatalf("expected docker not to be called when ownerID is empty, got:\n%s", readLog())
		}
	})

	t.Run("reap empty skips rm", func(t *testing.T) {
		resetLog()
		t.Setenv("FAKE_DOCKER_MODE", "ps-empty")
		if err := ReapOrphanedContainers(context.Background(), "node-1"); err != nil {
			t.Fatalf("ReapOrphanedContainers empty failed: %v", err)
		}
		if strings.Contains(readLog(), "rm -f") {
			t.Fatalf("expected no rm -f when no orphans exist, got:\n%s", readLog())
		}
	})

	t.Run("reap propagates ps error", func(t *testing.T) {
		resetLog()
		t.Setenv("FAKE_DOCKER_MODE", "ps-error")
		err := ReapOrphanedContainers(context.Background(), "node-1")
		if err == nil || !strings.Contains(err.Error(), "Cannot connect to the Docker daemon") {
			t.Fatalf("expected ps daemon error, got: %v", err)
		}
	})

	t.Run("execute exit 125 populates infra diagnostic and pinned args", func(t *testing.T) {
		resetLog()
		t.Setenv("FAKE_DOCKER_MODE", "run-missing-image")
		e := NewDockerExecutor(Config{
			WorkBaseDir: t.TempDir(),
			Images:      map[string]string{"cpp": "gcc@sha256:deadbeef"},
		})
		resp := e.Execute(context.Background(), Request{
			JobID:    "job-infra",
			Language: "cpp",
			Source:   "int main(){}",
		})
		if resp.ExitCode != 125 {
			t.Fatalf("expected exit code 125, got %d (err=%q)", resp.ExitCode, resp.Error)
		}
		if !strings.Contains(resp.Error, "docker infrastructure error (exit 125)") {
			t.Fatalf("expected infra diagnostic in resp.Error, got %q", resp.Error)
		}
		got := readLog()
		for _, want := range []string{"--pull=never", "--label unicompute.managed=true", "--memory 512m", "gcc@sha256:deadbeef"} {
			if !strings.Contains(got, want) {
				t.Fatalf("expected docker run args to contain %q, got:\n%s", want, got)
			}
		}
	})

	t.Run("removeContainerWithRetry retries once on transient error", func(t *testing.T) {
		resetLog()
		t.Setenv("FAKE_DOCKER_MODE", "rm-retry-ok")
		removeContainerWithRetry("c-transient", true)
		calls := strings.Count(readLog(), "rm -f c-transient")
		if calls != 2 {
			t.Fatalf("expected exactly 2 rm -f calls (initial + 1 retry), got %d:\n%s", calls, readLog())
		}
	})

	t.Run("removeContainerWithRetry skips retry on no such container when allowMissing", func(t *testing.T) {
		resetLog()
		t.Setenv("FAKE_DOCKER_MODE", "rm-missing")
		removeContainerWithRetry("c-gone", true)
		calls := strings.Count(readLog(), "rm -f c-gone")
		if calls != 1 {
			t.Fatalf("expected 1 rm -f call without retry for missing container, got %d:\n%s", calls, readLog())
		}
	})

	t.Run("removeContainerWithRetry retries on no such container when not allowMissing", func(t *testing.T) {
		resetLog()
		t.Setenv("FAKE_DOCKER_MODE", "rm-missing")
		removeContainerWithRetry("c-timeout", false)
		calls := strings.Count(readLog(), "rm -f c-timeout")
		if calls != 2 {
			t.Fatalf("expected 2 rm -f calls on timeout/cancel path, got %d:\n%s", calls, readLog())
		}
	})
}

