// Package hipify analyzes CUDA C++ source code for AMD/HIP portability and performs safe translations.
package hipify

import (
	"bufio"
	"io"
	"regexp"
	"strings"
)

// IssueSeverity indicates how severely an incompatibility affects cross-vendor execution.
type IssueSeverity string

const (
	SeverityError   IssueSeverity = "ERROR"   // Kernel cannot execute correctly on AMD
	SeverityWarning IssueSeverity = "WARNING" // Potential performance or behavior difference
	SeverityInfo    IssueSeverity = "INFO"    // Informational translation note
)

// SuggestedAction recommends the next step for the task capsule.
type SuggestedAction string

const (
	ActionExecuteNVIDIA          SuggestedAction = "EXECUTE_NVIDIA_ONLY"
	ActionTranslateHIP           SuggestedAction = "TRANSLATE_TO_HIP"
	ActionRejectRecommendingONNX SuggestedAction = "REJECT_RECOMMEND_ONNX"
)

// CompatibilityIssue describes a detected non-portable pattern in the CUDA kernel.
type CompatibilityIssue struct {
	LineNumber  int           `json:"line_number"`
	Construct   string        `json:"construct"`
	Severity    IssueSeverity `json:"severity"`
	Reason      string        `json:"reason"`
	Remediation string        `json:"remediation"`
}

// CompatibilityReport summarizes the portability analysis of a CUDA C++ source file.
type CompatibilityReport struct {
	IsPortable         bool                 `json:"is_portable"`
	TargetAMDSupported bool                 `json:"target_amd_supported"`
	SuggestedAction    SuggestedAction      `json:"suggested_action"`
	TotalLines         int                  `json:"total_lines"`
	Issues             []CompatibilityIssue `json:"issues"`
	HasWarpAssumptions bool                 `json:"has_warp_assumptions"`
	HasInlinePTX       bool                 `json:"has_inline_ptx"`
	HasProprietaryLibs bool                 `json:"has_proprietary_libs"`
	HasDynamicLaunch   bool                 `json:"has_dynamic_launch"`
}

var (
	// Warp-level 32-thread intrinsics and patterns
	reWarpSync   = regexp.MustCompile(`\b(__shfl_sync|__shfl_up_sync|__shfl_down_sync|__shfl_xor_sync|__any_sync|__all_sync|__ballot_sync|__activemask|__syncwarp)\b`)
	reLegacyWarp = regexp.MustCompile(`\b(__shfl|__shfl_up|__shfl_down|__shfl_xor|__ballot|__any|__all)\s*\(`)
	reWarpMask   = regexp.MustCompile(`0x[fF]{8}\b`)
	reWarpMod    = regexp.MustCompile(`threadIdx\.[xyz]\s*%\s*32`)

	// Inline PTX assembly
	reInlinePTX = regexp.MustCompile(`\b(asm\s+volatile\b|asm\s*\(|__asm__\b|__asm\b)`)

	// Proprietary CUDA libraries
	reProprietaryLib = regexp.MustCompile(`\b(cudnn\.h|cublas_v2\.h|cublasLt\.h|cufft\.h|cusolverDn\.h|cusparse\.h|nvjpeg\.h|tensorrt|nvinfer\.h|curand_kernel\.h)\b`)

	// Kernel launch syntax (used to detect dynamic parallelism inside device code)
	reKernelLaunch    = regexp.MustCompile(`<<<\s*[^>]+,\s*[^>]+>>>`)
	reDeviceQualifier = regexp.MustCompile(`\b(__device__|__global__)\b`)
)

// stripCommentsForLine removes // line comments and /* ... */ block comments from a line
// while preserving multi-line block comment state across lines and ignoring comment markers
// inside double-quoted string literals and single-quoted character literals.
func stripCommentsForLine(line string, inBlockComment bool) (string, bool) {
	var out strings.Builder
	out.Grow(len(line))
	inString := false
	inChar := false
	escaped := false

	for i := 0; i < len(line); i++ {
		if inBlockComment {
			if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
				inBlockComment = false
				i++
				out.WriteByte(' ')
			}
			continue
		}

		ch := line[i]
		if inString {
			out.WriteByte(ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		if inChar {
			out.WriteByte(ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '\'' {
				inChar = false
			}
			continue
		}

		if ch == '"' {
			inString = true
			out.WriteByte(ch)
			continue
		}
		if ch == '\'' {
			inChar = true
			out.WriteByte(ch)
			continue
		}

		if i+1 < len(line) && ch == '/' && line[i+1] == '/' {
			break
		}
		if i+1 < len(line) && ch == '/' && line[i+1] == '*' {
			inBlockComment = true
			i++
			out.WriteByte(' ')
			continue
		}

		out.WriteByte(ch)
	}

	return out.String(), inBlockComment
}

// stripStringAndCharLiterals blanks the contents of string and character literals
// so structural scanning for braces and semicolons ignores literals like printf("{").
func stripStringAndCharLiterals(line string) string {
	var out strings.Builder
	out.Grow(len(line))
	inString := false
	inChar := false
	escaped := false

	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		if inChar {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '\'' {
				inChar = false
			}
			continue
		}
		if ch == '"' {
			inString = true
			out.WriteByte(' ')
			continue
		}
		if ch == '\'' {
			inChar = true
			out.WriteByte(' ')
			continue
		}
		out.WriteByte(ch)
	}

	return out.String()
}

// AnalyzeCUDASource performs static analysis on CUDA C++ code to check portability to AMD GPUs.
func AnalyzeCUDASource(source string) CompatibilityReport {
	report := CompatibilityReport{
		IsPortable:         true,
		TargetAMDSupported: true,
		SuggestedAction:    ActionTranslateHIP,
		Issues:             make([]CompatibilityIssue, 0),
	}

	reader := bufio.NewReader(strings.NewReader(source))
	lineNum := 0
	inBlockComment := false
	inDeviceFunc := false
	deviceBraceDepth := 0
	deviceBraceSeen := false

	for {
		rawLine, err := reader.ReadString('\n')
		if err == io.EOF && len(rawLine) == 0 {
			break
		}
		rawLine = strings.TrimRight(rawLine, "\r\n")
		lineNum++

		line, nextBlockComment := stripCommentsForLine(rawLine, inBlockComment)
		inBlockComment = nextBlockComment
		trimmed := strings.TrimSpace(line)

		// Skip empty/comment-only lines
		if trimmed != "" {
			codeNoLiterals := stripStringAndCharLiterals(line)

			// Track device / global function contexts
			if reDeviceQualifier.MatchString(codeNoLiterals) {
				inDeviceFunc = true
				deviceBraceSeen = false
				deviceBraceDepth = 0
			}

			if inDeviceFunc {
				openCount := strings.Count(codeNoLiterals, "{")
				closeCount := strings.Count(codeNoLiterals, "}")
				if openCount > 0 {
					deviceBraceSeen = true
				}
				deviceBraceDepth += openCount - closeCount
			}

			// 1. Check for Warp-level intrinsics and 32-thread assumptions
			hasWarpIntrinsic := false
			if match := reWarpSync.FindString(codeNoLiterals); match != "" {
				hasWarpIntrinsic = true
				report.HasWarpAssumptions = true
				report.TargetAMDSupported = false
				report.Issues = append(report.Issues, CompatibilityIssue{
					LineNumber:  lineNum,
					Construct:   match,
					Severity:    SeverityError,
					Reason:      "NVIDIA 32-thread warp intrinsic does not map safely to AMD CDNA/GCN 64-thread wavefronts (while RDNA supports Wave32/Wave64, hardcoding 32-thread assumptions breaks CDNA/Wave64 execution).",
					Remediation: "Use vendor-neutral ONNX Runtime graph export or rewrite with cooperative_groups / warpSize-aware intrinsics.",
				})
			} else if match := reLegacyWarp.FindString(codeNoLiterals); match != "" {
				hasWarpIntrinsic = true
				report.HasWarpAssumptions = true
				report.TargetAMDSupported = false
				report.Issues = append(report.Issues, CompatibilityIssue{
					LineNumber:  lineNum,
					Construct:   strings.TrimSpace(strings.TrimSuffix(match, "(")),
					Severity:    SeverityError,
					Reason:      "Legacy NVIDIA 32-thread warp intrinsic breaks on AMD CDNA/GCN 64-thread wavefronts (RDNA supports Wave32/Wave64, so hardcoding 32-thread assumptions breaks CDNA/Wave64 execution).",
					Remediation: "Use vendor-neutral ONNX Runtime graph export or rewrite with warpSize-aware cooperative_groups.",
				})
			}

			if match := reWarpMask.FindString(codeNoLiterals); match != "" && !hasWarpIntrinsic {
				report.Issues = append(report.Issues, CompatibilityIssue{
					LineNumber:  lineNum,
					Construct:   match,
					Severity:    SeverityWarning,
					Reason:      "Standalone 0xffffffff literal may be a 32-bit warp mask (which breaks AMD CDNA/GCN 64-thread wavefronts; RDNA supports Wave32/Wave64) or an ordinary bitmask/hash constant/sentinel.",
					Remediation: "Confirm this constant is not used as a warp mask; replace hardcoded 32-bit warp masks with warpSize-aware logic or export to portable ONNX.",
				})
			}

			if match := reWarpMod.FindString(codeNoLiterals); match != "" {
				report.HasWarpAssumptions = true
				report.TargetAMDSupported = false
				report.Issues = append(report.Issues, CompatibilityIssue{
					LineNumber:  lineNum,
					Construct:   match,
					Severity:    SeverityError,
					Reason:      "Hardcoded modulo 32 indexing assumes 32-thread warps, causing out-of-bounds or race conditions on AMD CDNA/GCN 64-thread wavefronts (RDNA supports Wave32/Wave64, so hardcoding 32 breaks CDNA/Wave64 execution).",
					Remediation: "Index using warpSize variable or export model to portable ONNX capsule.",
				})
			}

			// 2. Check for Inline PTX assembly
			if match := reInlinePTX.FindString(codeNoLiterals); match != "" {
				report.HasInlinePTX = true
				report.TargetAMDSupported = false
				report.Issues = append(report.Issues, CompatibilityIssue{
					LineNumber:  lineNum,
					Construct:   match,
					Severity:    SeverityError,
					Reason:      "NVIDIA Parallel Thread Execution (PTX) assembly cannot be compiled by AMD ROCm/HIP compiler.",
					Remediation: "Replace inline PTX with portable C++ math intrinsics or export to ONNX.",
				})
			}

			// 3. Check for Proprietary CUDA closed-source headers
			if match := reProprietaryLib.FindString(line); match != "" {
				report.HasProprietaryLibs = true
				report.TargetAMDSupported = false
				report.Issues = append(report.Issues, CompatibilityIssue{
					LineNumber:  lineNum,
					Construct:   match,
					Severity:    SeverityError,
					Reason:      "Proprietary NVIDIA library header cannot be linked on AMD or non-CUDA systems.",
					Remediation: "Use rocBLAS / MIOpen or export computation to ONNX DirectML capsule.",
				})
			}

			// 4. Check for Dynamic Parallelism
			if inDeviceFunc && reKernelLaunch.MatchString(codeNoLiterals) {
				report.HasDynamicLaunch = true
				report.Issues = append(report.Issues, CompatibilityIssue{
					LineNumber:  lineNum,
					Construct:   "<<<...>>>",
					Severity:    SeverityWarning,
					Reason:      "Dynamic parallelism (kernel launching kernel) has vendor-specific runtime overhead on ROCm.",
					Remediation: "Launch child kernels from host or flatten execution into single multi-pass grid.",
				})
			}

			// Avoid forward-declaration bleed into subsequent host code (e.g. main()).
			if inDeviceFunc && !deviceBraceSeen && strings.Contains(codeNoLiterals, ";") {
				inDeviceFunc = false
				deviceBraceSeen = false
				deviceBraceDepth = 0
			} else if inDeviceFunc && deviceBraceSeen && deviceBraceDepth <= 0 {
				inDeviceFunc = false
				deviceBraceSeen = false
				deviceBraceDepth = 0
			}
		}

		if err == io.EOF {
			break
		}
	}

	report.TotalLines = lineNum

	if len(report.Issues) > 0 {
		report.IsPortable = false
		for _, issue := range report.Issues {
			if issue.Severity == SeverityError {
				report.TargetAMDSupported = false
				report.SuggestedAction = ActionRejectRecommendingONNX
				break
			}
		}
	}

	if !report.TargetAMDSupported {
		if !report.HasInlinePTX && !report.HasProprietaryLibs && report.HasWarpAssumptions {
			report.SuggestedAction = ActionExecuteNVIDIA
		}
	}

	return report
}
