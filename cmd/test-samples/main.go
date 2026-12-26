package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/unicompute/obj1/pkg/codeexec"
	"github.com/unicompute/obj1/pkg/gpu/hipify"
	"github.com/unicompute/obj1/pkg/gpu/onnx"
)

func main() {
	runDocker := flag.Bool("run-docker", false, "Execute code samples in live Docker containers")
	flag.Parse()

	fmt.Println("=======================================================================")
	fmt.Println(" UniCompute Standalone Samples Verification Runner")
	fmt.Println("=======================================================================")

	allPassed := true

	// 1. Test GPU Samples
	fmt.Println("\n[TEST GROUP 1] GPU Samples & HIPIFY Analysis/Translation")

	// 1.1 Portable Vector Add
	portablePath := filepath.Join("samples", "gpu", "portable_vector_add.cu")
	content, err := os.ReadFile(portablePath)
	if err != nil {
		fmt.Printf(" [FAIL] Could not read %s: %v\n", portablePath, err)
		allPassed = false
	} else {
		res := hipify.TranslateCUDAToHIP(string(content))
		if !res.Success || !res.Report.IsPortable || res.Report.SuggestedAction != "TRANSLATE_TO_HIP" {
			fmt.Printf(" [FAIL] portable_vector_add.cu failed: Success=%v, Action=%s\n", res.Success, res.Report.SuggestedAction)
			allPassed = false
		} else {
			fmt.Printf("  -> [PASS] %s: Translated to HIP C++ (%d replacements, Action=%s)\n",
				portablePath, res.ReplacementsMade, res.Report.SuggestedAction)
		}
	}

	// 1.2 Warp Reduction Blocker
	warpPath := filepath.Join("samples", "gpu", "warp_reduction.cu")
	content, err = os.ReadFile(warpPath)
	if err != nil {
		fmt.Printf(" [FAIL] Could not read %s: %v\n", warpPath, err)
		allPassed = false
	} else {
		res := hipify.TranslateCUDAToHIP(string(content))
		if res.Success || res.Report.IsPortable || res.Report.SuggestedAction != "EXECUTE_NVIDIA_ONLY" {
			fmt.Printf(" [FAIL] warp_reduction.cu should be blocked: Success=%v, Action=%s\n", res.Success, res.Report.SuggestedAction)
			allPassed = false
		} else {
			fmt.Printf("  -> [PASS] %s: Blocked on 32-thread warp assumptions (%d issues, Action=%s)\n",
				warpPath, len(res.Report.Issues), res.Report.SuggestedAction)
			for _, issue := range res.Report.Issues {
				fmt.Printf("     * Line %d: [%s] %s\n", issue.LineNumber, issue.Construct, issue.Reason)
			}
		}
	}

	// 1.3 Inline PTX Blocker
	ptxPath := filepath.Join("samples", "gpu", "inline_ptx.cu")
	content, err = os.ReadFile(ptxPath)
	if err != nil {
		fmt.Printf(" [FAIL] Could not read %s: %v\n", ptxPath, err)
		allPassed = false
	} else {
		res := hipify.TranslateCUDAToHIP(string(content))
		if res.Success || res.Report.IsPortable || res.Report.SuggestedAction != "REJECT_RECOMMEND_ONNX" {
			fmt.Printf(" [FAIL] inline_ptx.cu should be blocked: Success=%v, Action=%s\n", res.Success, res.Report.SuggestedAction)
			allPassed = false
		} else {
			fmt.Printf("  -> [PASS] %s: Blocked on inline PTX assembly (%d issues, Action=%s)\n",
				ptxPath, len(res.Report.Issues), res.Report.SuggestedAction)
			for _, issue := range res.Report.Issues {
				fmt.Printf("     * Line %d: [%s] %s\n", issue.LineNumber, issue.Construct, issue.Reason)
			}
		}
	}

	// 1.4 Shared Memory Matrix Transpose (Portable)
	transposePath := filepath.Join("samples", "gpu", "matrix_transpose.cu")
	content, err = os.ReadFile(transposePath)
	if err != nil {
		fmt.Printf(" [FAIL] Could not read %s: %v\n", transposePath, err)
		allPassed = false
	} else {
		res := hipify.TranslateCUDAToHIP(string(content))
		if !res.Success || !res.Report.IsPortable || res.Report.SuggestedAction != "TRANSLATE_TO_HIP" {
			fmt.Printf(" [FAIL] matrix_transpose.cu failed: Success=%v, Portable=%v, Action=%s\n", res.Success, res.Report.IsPortable, res.Report.SuggestedAction)
			allPassed = false
		} else {
			fmt.Printf("  -> [PASS] %s: Translated to HIP C++ (%d replacements, Action=%s)\n",
				transposePath, res.ReplacementsMade, res.Report.SuggestedAction)
		}
	}

	// 1.5 Test Model JSON Capsule & Checkpoint
	fmt.Println("\n[TEST GROUP 2] Model Capsule & Checkpoint Serialization")
	modelPath := filepath.Join("samples", "gpu", "test_model.json")
	modelBytes, err := os.ReadFile(modelPath)
	if err != nil {
		fmt.Printf(" [FAIL] Could not read %s: %v\n", modelPath, err)
		allPassed = false
	} else {
		var modelMap map[string]any
		if err := json.Unmarshal(modelBytes, &modelMap); err != nil {
			fmt.Printf(" [FAIL] Could not parse %s as JSON: %v\n", modelPath, err)
			allPassed = false
		} else {
			fmt.Printf("  -> [PASS] %s: Valid JSON capsule parsed. Model: %v, Layer: %v, InputShape: %v\n",
				modelPath, modelMap["model_name"], modelMap["layer_type"], modelMap["input_shape"])

			// Test saving and loading a checkpoint
			tmpDir, err := os.MkdirTemp("", "sample-onnx-test-*")
			if err != nil {
				fmt.Printf(" [FAIL] Could not create temp dir: %v\n", err)
				allPassed = false
			} else {
				defer os.RemoveAll(tmpDir)
				ckptPath := filepath.Join(tmpDir, "sample_checkpoint.ckpt")
				ckpt := onnx.Checkpoint{
					JobID:        "test-job-sample",
					Step:         10,
					Loss:         0.42,
					LearningRate: 0.001,
					Weights: map[string][]float32{
						"w1": {0.1, 0.2, -0.3, 0.4},
						"b1": {0.01, 0.02},
					},
				}
				hashHex, err := onnx.SaveCheckpoint(ckpt, ckptPath)
				if err != nil {
					fmt.Printf(" [FAIL] SaveCheckpoint failed: %v\n", err)
					allPassed = false
				} else {
					fmt.Printf("  -> [PASS] Checkpoint saved: Step=%d, SHA256=%s\n", ckpt.Step, hashHex[:16]+"...")

					loaded, err := onnx.LoadCheckpoint(ckptPath)
					if err != nil || loaded.SHA256Checksum != hashHex {
						fmt.Printf(" [FAIL] LoadCheckpoint failed or hash mismatch: %v\n", err)
						allPassed = false
					} else {
						fmt.Println("  -> [PASS] Checkpoint integrity verified successfully.")
					}
				}
			}
		}
	}

	// 2. Test Code Execution Protocol Encapsulation on Objective 2 Samples
	if !*runDocker {
		fmt.Println("\n[TEST GROUP 3] Container Code Execution (Wire Protocol Round-Trip Only)")
	} else {
		fmt.Println("\n[TEST GROUP 3] Container Code Execution (Live Docker Execution)")
	}

	var dockerExec *codeexec.DockerExecutor
	if *runDocker {
		if _, err := exec.LookPath("docker"); err != nil {
			fmt.Printf(" [FAIL] docker CLI binary not found on PATH: %v\n", err)
			allPassed = false
		} else {
			dockerExec = codeexec.NewDockerExecutor(codeexec.Config{MaxConcurrent: 2})
		}
	}

	codeSamples := []struct {
		name      string
		lang      string
		path      string
		stdinPath string
		timeout   int
	}{
		{"calc.py", "python", filepath.Join("samples", "python", "calc.py"), filepath.Join("samples", "python", "input.txt"), 10},
		{"hello.c", "c", filepath.Join("samples", "c", "hello.c"), "", 10},
		{"fib.cpp", "cpp", filepath.Join("samples", "cpp", "fib.cpp"), "", 10},
		{"system_info.c", "c", filepath.Join("samples", "c", "system_info.c"), "", 10},
		{"matrix_multiply.py", "python", filepath.Join("samples", "python", "matrix_multiply.py"), "", 10},
		{"timeout_test.py", "python", filepath.Join("samples", "security", "timeout_test.py"), "", 3},
		{"network_leak_test.py", "python", filepath.Join("samples", "security", "network_leak_test.py"), "", 10},
		{"mem_limit_test.py", "python", filepath.Join("samples", "security", "mem_limit_test.py"), "", 10},
	}

	for _, sample := range codeSamples {
		src, err := os.ReadFile(sample.path)
		if err != nil {
			fmt.Printf(" [FAIL] Could not read %s: %v\n", sample.path, err)
			allPassed = false
			continue
		}

		var stdinText string
		if sample.stdinPath != "" {
			stdinBytes, err := os.ReadFile(sample.stdinPath)
			if err != nil {
				fmt.Printf(" [FAIL] Could not read stdin %s for %s: %v\n", sample.stdinPath, sample.name, err)
				allPassed = false
				continue
			}
			stdinText = string(stdinBytes)
		}

		req := codeexec.Request{
			JobID:          "verify-" + sample.name,
			Language:       sample.lang,
			Source:         string(src),
			Stdin:          stdinText,
			TimeoutSeconds: sample.timeout,
		}

		encoded, err := codeexec.EncodeRequest(req)
		if err != nil {
			fmt.Printf(" [FAIL] EncodeRequest failed for %s: %v\n", sample.name, err)
			allPassed = false
			continue
		}

		decoded, err := codeexec.DecodeRequest(encoded)
		if err != nil {
			fmt.Printf(" [FAIL] DecodeRequest failed for %s: %v\n", sample.name, err)
			allPassed = false
			continue
		}

		if decoded.JobID != req.JobID || decoded.Language != strings.ToLower(req.Language) || decoded.Source != req.Source || decoded.Stdin != req.Stdin {
			fmt.Printf(" [FAIL] Round-trip mismatch for %s\n", sample.name)
			allPassed = false
			continue
		}

		if *runDocker {
			if dockerExec == nil {
				fmt.Printf(" [FAIL] %s (%s): Docker unavailable for -run-docker execution\n", sample.name, sample.lang)
				allPassed = false
				continue
			}
			res := dockerExec.Execute(context.Background(), req)
			ok, reason := evaluateDockerSample(sample.name, res)
			if ok {
				fmt.Printf("  -> [PASS] %s (%s, %d bytes): Live container execution verified (exit=%d, timedOut=%v, time=%dms)\n",
					sample.name, sample.lang, len(src), res.ExitCode, res.TimedOut, res.DurationMs)
			} else {
				fmt.Printf("  -> [FAIL] %s (%s, %d bytes): %s (exit=%d, timedOut=%v, time=%dms, err=%q)\n",
					sample.name, sample.lang, len(src), reason, res.ExitCode, res.TimedOut, res.DurationMs, res.Error)
				allPassed = false
			}
		} else {
			fmt.Printf("  -> [PASS] %s (%s, %d bytes): Wire protocol encode/decode verified.\n",
				sample.name, sample.lang, len(src))
		}
	}

	fmt.Println("\n=======================================================================")
	if allPassed {
		fmt.Println(" [SUCCESS] All standalone sample verifications passed!")
	} else {
		fmt.Println(" [FAILURE] One or more standalone sample verifications failed.")
		os.Exit(1)
	}
	fmt.Println("=======================================================================")
}

func evaluateDockerSample(name string, res codeexec.Response) (bool, string) {
	switch name {
	case "calc.py":
		if res.ExitCode == 0 && strings.Contains(res.Stdout, "Records Processed : 32") {
			return true, ""
		}
		return false, "expected ExitCode==0 and stdout containing 'Records Processed : 32'"
	case "hello.c", "fib.cpp", "system_info.c", "matrix_multiply.py":
		if res.ExitCode == 0 && res.Error == "" {
			return true, ""
		}
		return false, "expected ExitCode==0 and empty Error"
	case "timeout_test.py":
		if res.TimedOut && res.ExitCode != 0 {
			return true, ""
		}
		return false, "expected TimedOut==true and ExitCode!=0"
	case "network_leak_test.py":
		if res.ExitCode == 0 && strings.Contains(res.Stdout, "AIR-GAP VERIFICATION PASSED") {
			return true, ""
		}
		return false, "expected ExitCode==0 and stdout containing 'AIR-GAP VERIFICATION PASSED'"
	case "mem_limit_test.py":
		if res.ExitCode == 137 || strings.Contains(res.Stdout, "MEMORY CAPPING ENFORCED") {
			return true, ""
		}
		return false, "expected ExitCode==137 or stdout containing 'MEMORY CAPPING ENFORCED'"
	default:
		return false, "no live Docker assertion defined for sample"
	}
}
