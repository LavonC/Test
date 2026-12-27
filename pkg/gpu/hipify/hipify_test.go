package hipify

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAnalyzeCUDASource_PortableKernel(t *testing.T) {
	portableSource := `
#include <cuda_runtime.h>
#include <stdio.h>

__global__ void vectorAdd(const float *a, const float *b, float *c, int n) {
    int i = blockDim.x * blockIdx.x + threadIdx.x;
    if (i < n) {
        c[i] = a[i] + b[i];
    }
}

int main() {
    float *d_a, *d_b, *d_c;
    cudaMalloc(&d_a, 1024 * sizeof(float));
    cudaFree(d_a);
    return 0;
}
`
	report := AnalyzeCUDASource(portableSource)
	if !report.IsPortable {
		t.Errorf("Expected kernel to be portable, got false with %d issues", len(report.Issues))
	}
	if !report.TargetAMDSupported {
		t.Errorf("Expected AMD support to be true")
	}

	result := TranslateCUDAToHIP(portableSource)
	if !result.Success {
		t.Fatalf("Expected translation to succeed: %s", result.Error)
	}
	if !strings.Contains(result.TranslatedSource, "hipMalloc") {
		t.Errorf("Expected hipMalloc in translated source")
	}
	if !strings.Contains(result.TranslatedSource, "hipFree") {
		t.Errorf("Expected hipFree in translated source")
	}
	if exe := FindHipifyClang(); exe != "" && result.Engine != "hipify-clang.exe" && result.Engine != "hipify-clang" {
		t.Errorf("Expected hipify-clang engine when binary is present (%s), got %q", exe, result.Engine)
	}
}

func TestAnalyzeCUDASource_WarpSyncIncompatibility(t *testing.T) {
	warpSource := `
__global__ void warpReduce(float *d_out, float *d_in) {
    int lane = threadIdx.x % 32;
    float val = d_in[threadIdx.x];
    for (int offset = 16; offset > 0; offset /= 2) {
        val += __shfl_down_sync(0xffffffff, val, offset);
    }
    if (lane == 0) d_out[blockIdx.x] = val;
}
`
	report := AnalyzeCUDASource(warpSource)
	if report.TargetAMDSupported {
		t.Errorf("Expected TargetAMDSupported to be false due to __shfl_down_sync and modulo 32")
	}
	if !report.HasWarpAssumptions {
		t.Errorf("Expected HasWarpAssumptions to be true")
	}

	result := TranslateCUDAToHIP(warpSource)
	if result.Success {
		t.Errorf("Expected translation to be rejected due to warp blocker")
	}
}

func TestAnalyzeCUDASource_InlinePTXIncompatibility(t *testing.T) {
	ptxSource := `
__device__ unsigned int getSmId() {
    unsigned int smid;
    asm volatile("mov.u32 %0, %smid;" : "=r"(smid));
    return smid;
}
`
	report := AnalyzeCUDASource(ptxSource)
	if report.TargetAMDSupported {
		t.Errorf("Expected TargetAMDSupported to be false due to inline PTX")
	}
	if !report.HasInlinePTX {
		t.Errorf("Expected HasInlinePTX to be true")
	}
}

func TestAnalyzeCUDASource_HostKernelLaunchNotDynamicParallelism(t *testing.T) {
	source := `
__global__ void myKernel(float *d_out) {
    int idx = threadIdx.x;
    d_out[idx] = 1.0f;
}

int main() {
    float *d_out;
    cudaMalloc(&d_out, 128 * sizeof(float));
    myKernel<<<1, 128>>>(d_out);
    cudaDeviceSynchronize();
    cudaFree(d_out);
    return 0;
}
`
	report := AnalyzeCUDASource(source)
	if report.HasDynamicLaunch {
		t.Errorf("Expected HasDynamicLaunch to be false for host kernel launch in main()")
	}
	if !report.TargetAMDSupported {
		t.Errorf("Expected TargetAMDSupported to be true for clean host kernel launch")
	}
}

func TestAnalyzeCUDASource_DeviceKernelLaunchDetectedAsDynamicParallelism(t *testing.T) {
	source := `
__global__ void childKernel() {
    // child work
}

__global__ void parentKernel() {
    childKernel<<<1, 16>>>();
}
`
	report := AnalyzeCUDASource(source)
	if !report.HasDynamicLaunch {
		t.Errorf("Expected HasDynamicLaunch to be true when kernel launched inside parentKernel")
	}
}

func TestAnalyzeCUDASource_InlinePTXWithoutVolatile(t *testing.T) {
	source := `
__device__ unsigned int getLane() {
    unsigned int lane;
    asm("mov.u32 %0, %%laneid;" : "=r"(lane));
    return lane;
}
`
	report := AnalyzeCUDASource(source)
	if !report.HasInlinePTX {
		t.Errorf("Expected HasInlinePTX to be true for asm(...) without volatile")
	}
	if report.TargetAMDSupported {
		t.Errorf("Expected TargetAMDSupported to be false for inline asm(...)")
	}
}

func TestAnalyzeCUDASource_MultilineBlockCommentsIgnored(t *testing.T) {
	source := `
/*
   Multi-line comment mentioning non-portable constructs:
   __shfl_down_sync(0xffffffff, val, 1);
   asm("mov.u32 %0, %smid;" : "=r"(smid));
   #include <cudnn.h>
   threadIdx.x % 32
*/
__global__ void cleanKernel(float *x) {
    /* inline block comment with asm("nop;") */
    int idx = blockIdx.x * blockDim.x + threadIdx.x;
    x[idx] *= 2.0f;
}
`
	report := AnalyzeCUDASource(source)
	if !report.IsPortable {
		t.Errorf("Expected commented constructs not to trigger issues, got %+v", report.Issues)
	}
	if !report.TargetAMDSupported {
		t.Errorf("Expected TargetAMDSupported to be true")
	}
	if report.HasInlinePTX || report.HasWarpAssumptions || report.HasProprietaryLibs {
		t.Errorf("Expected all blocker flags false, got ptx=%v warp=%v libs=%v",
			report.HasInlinePTX, report.HasWarpAssumptions, report.HasProprietaryLibs)
	}
}

func TestTranslateCUDAToHIP_RecordsWarningWhenHipifyClangFails(t *testing.T) {
	tmpDir := t.TempDir()
	fakeExe := filepath.Join(tmpDir, "hipify-clang")
	content := "#!/bin/sh\necho 'simulated failure' >&2\nexit 1\n"
	if runtime.GOOS == "windows" {
		fakeExe = filepath.Join(tmpDir, "hipify-clang.bat")
		content = "@echo off\r\necho simulated failure 1>&2\r\nexit /b 1\r\n"
	}
	if err := os.WriteFile(fakeExe, []byte(content), 0755); err != nil {
		t.Fatalf("failed to write fake hipify binary: %v", err)
	}
	t.Setenv("HIPIFY_CLANG_PATH", fakeExe)

	res := TranslateCUDAToHIP("__global__ void k(float *a) { cudaDeviceSynchronize(); }")
	if !res.Success {
		t.Fatalf("expected builtin fallback translation to succeed, got error: %s", res.Error)
	}
	if res.Engine != "builtin-fallback" {
		t.Errorf("expected builtin-fallback engine, got %q", res.Engine)
	}
	if res.Warning == "" {
		t.Errorf("expected non-empty Warning when hipify-clang fails")
	}
}

func TestFindHipifyClang_HonorsEnvPath(t *testing.T) {
	tmpDir := t.TempDir()
	customExe := filepath.Join(tmpDir, "custom-hipify-clang")
	if runtime.GOOS == "windows" {
		customExe += ".exe"
	}
	if err := os.WriteFile(customExe, []byte("stub"), 0755); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	t.Setenv("HIPIFY_CLANG_PATH", customExe)
	if got := FindHipifyClang(); got != customExe {
		t.Fatalf("FindHipifyClang() = %q, want %q from HIPIFY_CLANG_PATH", got, customExe)
	}

	// Directory path in HIPIFY_CLANG_PATH must NOT be returned
	t.Setenv("HIPIFY_CLANG_PATH", tmpDir)
	if got := FindHipifyClang(); got == tmpDir {
		t.Fatalf("FindHipifyClang() should ignore directory path %q", tmpDir)
	}
}

func TestAnalyzeCUDASource_ForwardDeclarationBeforeMain(t *testing.T) {
	source := `
__global__ void vecAdd(float *a, float *b, float *c);

int main() {
    float *a = nullptr, *b = nullptr, *c = nullptr;
    vecAdd<<<1, 64>>>(a, b, c);
    return 0;
}

__global__ void vecAdd(float *a, float *b, float *c) {
    int i = threadIdx.x;
    c[i] = a[i] + b[i];
}
`
	report := AnalyzeCUDASource(source)
	if report.HasDynamicLaunch {
		t.Fatalf("expected forward declaration not to bleed into main() launch; issues=%+v", report.Issues)
	}
}

func TestAnalyzeCUDASource_CharLiteralDoubleQuoteAndStringBraces(t *testing.T) {
	source := `
__global__ void kernelWithLiterals(float *x) {
    char q = '"';
    char sq = '\'';
    if (q == '"' && sq == '\'') {
        printf("{");
    }
    x[threadIdx.x] = 1.0f;
}

int main() {
    float *x = nullptr;
    kernelWithLiterals<<<1, 32>>>(x);
    return 0;
}
`
	report := AnalyzeCUDASource(source)
	if report.HasDynamicLaunch {
		t.Fatalf("expected braces inside strings and '\"' char literals not to corrupt deviceBraceDepth; issues=%+v", report.Issues)
	}
	if !report.IsPortable || !report.TargetAMDSupported {
		t.Fatalf("expected clean portability report, got %+v", report)
	}
}

func TestAnalyzeCUDASource_AdditionalBlockers(t *testing.T) {
	cases := []struct {
		name        string
		src         string
		wantPTX     bool
		wantWarp    bool
		wantLib     bool
		wantRDNA    bool
		wantWarning bool
	}{
		{
			name:    "__asm__",
			src:     `__device__ void f() { __asm__("nop;"); }`,
			wantPTX: true,
		},
		{
			name:    "__asm",
			src:     `__device__ void f() { __asm("nop;"); }`,
			wantPTX: true,
		},
		{
			name:     "__syncwarp",
			src:      `__global__ void k() { __syncwarp(); }`,
			wantWarp: true,
			wantRDNA: true,
		},
		{
			name:     "legacy __shfl_down",
			src:      `__global__ void k(float v) { v = __shfl_down(v, 1); }`,
			wantWarp: true,
			wantRDNA: true,
		},
		{
			name:        "32-bit full warp mask",
			src:         `__global__ void k() { unsigned m = 0xFFFFFFFF; (void)m; }`,
			wantWarning: true,
			wantRDNA:    true,
		},
		{
			name:    "cublasLt.h",
			src:     `#include <cublasLt.h>`,
			wantLib: true,
		},
		{
			name:    "cufft.h",
			src:     `#include <cufft.h>`,
			wantLib: true,
		},
		{
			name:    "cusolverDn.h",
			src:     `#include <cusolverDn.h>`,
			wantLib: true,
		},
		{
			name:    "cusparse.h",
			src:     `#include <cusparse.h>`,
			wantLib: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := AnalyzeCUDASource(tc.src)
			if tc.wantWarning {
				if !rep.TargetAMDSupported {
					t.Fatalf("expected TargetAMDSupported=true for warning-only case %s", tc.name)
				}
				if rep.IsPortable {
					t.Fatalf("expected IsPortable=false when warning emitted for %s", tc.name)
				}
				foundWarn := false
				for _, iss := range rep.Issues {
					if iss.Severity == SeverityWarning {
						foundWarn = true
						break
					}
				}
				if !foundWarn {
					t.Fatalf("expected SeverityWarning issue for %s, got %+v", tc.name, rep.Issues)
				}
			} else if rep.TargetAMDSupported {
				t.Fatalf("expected TargetAMDSupported=false for %s", tc.name)
			}
			if rep.HasInlinePTX != tc.wantPTX || rep.HasWarpAssumptions != tc.wantWarp || rep.HasProprietaryLibs != tc.wantLib {
				t.Fatalf("unexpected flags for %s: ptx=%v warp=%v lib=%v", tc.name, rep.HasInlinePTX, rep.HasWarpAssumptions, rep.HasProprietaryLibs)
			}
			if tc.wantRDNA {
				found := false
				for _, iss := range rep.Issues {
					if strings.Contains(iss.Reason, "CDNA") && strings.Contains(iss.Reason, "RDNA") {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("expected warp reason to mention AMD CDNA and RDNA accuracy, got %+v", rep.Issues)
				}
			}
		})
	}
}

func TestAnalyzeCUDASource_LongLineOver64KiB(t *testing.T) {
	longComment := "// " + strings.Repeat("a", 80*1024) + "\n"
	source := longComment + "__global__ void k() { __syncwarp(); }\n"
	rep := AnalyzeCUDASource(source)
	if !rep.HasWarpAssumptions || rep.TotalLines != 2 {
		t.Fatalf("expected >64KiB line handled cleanly with line 2 analyzed, got lines=%d warp=%v", rep.TotalLines, rep.HasWarpAssumptions)
	}
}

func TestTranslateCUDAToHIP_RejectsPartialOutputWhenHipifyClangFails(t *testing.T) {
	tmpDir := t.TempDir()
	var fakeExe, content string
	if runtime.GOOS == "windows" {
		fakeExe = filepath.Join(tmpDir, "hipify-clang.bat")
		// Script parses -o <outPath> argument, writes partial output, then exits 1.
		content = "@echo off\r\n" +
			"setlocal enabledelayedexpansion\r\n" +
			"set OUT=\r\n" +
			":loop\r\n" +
			"if \"%~1\"==\"\" goto done\r\n" +
			"if \"%~1\"==\"-o\" (\r\n" +
			"  set OUT=%~2\r\n" +
			"  shift\r\n" +
			")\r\n" +
			"shift\r\n" +
			"goto loop\r\n" +
			":done\r\n" +
			"if not \"%OUT%\"==\"\" echo PARTIAL_BROKEN_HIP>\"%OUT%\"\r\n" +
			"echo simulated partial crash 1>&2\r\n" +
			"exit /b 1\r\n"
	} else {
		fakeExe = filepath.Join(tmpDir, "hipify-clang")
		content = "#!/bin/sh\n" +
			"out=\"\"\n" +
			"while [ $# -gt 0 ]; do\n" +
			"  if [ \"$1\" = \"-o\" ]; then out=\"$2\"; shift 2; else shift; fi\n" +
			"done\n" +
			"if [ -n \"$out\" ]; then echo PARTIAL_BROKEN_HIP > \"$out\"; fi\n" +
			"echo 'simulated partial crash' >&2\n" +
			"exit 1\n"
	}
	if err := os.WriteFile(fakeExe, []byte(content), 0755); err != nil {
		t.Fatalf("write fake hipify-clang: %v", err)
	}
	t.Setenv("HIPIFY_CLANG_PATH", fakeExe)

	res := TranslateCUDAToHIP("__global__ void k(float *a) { cudaDeviceSynchronize(); }")
	if !res.Success {
		t.Fatalf("expected fallback success, got err: %s", res.Error)
	}
	if res.Engine != "builtin-fallback" {
		t.Fatalf("expected builtin-fallback when hipify-clang exited non-zero, got %q", res.Engine)
	}
	if strings.Contains(res.TranslatedSource, "PARTIAL_BROKEN_HIP") {
		t.Fatalf("partial output from failed hipify-clang must NEVER be returned: %s", res.TranslatedSource)
	}
	if res.Warning == "" {
		t.Fatalf("expected warning recording hipify-clang failure")
	}
}

func TestTranslateBuiltin_PreservesCommentsStringsAndPrefixedIdentifiers(t *testing.T) {
	source := `#include <cuda_runtime.h>
// Remember to call cudaMalloc and cudaFree carefully.
/* Legacy note: cudaMemcpy(dst, src, n, cudaMemcpyHostToDevice) */
void my_cudaMalloc_helper(void **p) {
    char q = '"';
    (void)q;
    const char *msg = "cudaMalloc failed";
    (void)msg;
    cudaMalloc(p, 16);
    cudaFree(*p);
}
`
	got, count := translateBuiltin(source)
	if count != 3 {
		t.Errorf("expected exactly 3 replacements (include, cudaMalloc, cudaFree), got %d\n%s", count, got)
	}
	for _, preserved := range []string{
		"// Remember to call cudaMalloc and cudaFree carefully.",
		"/* Legacy note: cudaMemcpy(dst, src, n, cudaMemcpyHostToDevice) */",
		"void my_cudaMalloc_helper(void **p)",
		`"cudaMalloc failed"`,
		`char q = '"';`,
	} {
		if !strings.Contains(got, preserved) {
			t.Errorf("expected %q to be preserved verbatim, got:\n%s", preserved, got)
		}
	}
	for _, replaced := range []string{
		"#include <hip/hip_runtime.h>",
		"hipMalloc(p, 16);",
		"hipFree(*p);",
	} {
		if !strings.Contains(got, replaced) {
			t.Errorf("expected %q in translated output, got:\n%s", replaced, got)
		}
	}
}

func TestTranslateBuiltin_EscapedBackslashAndURLString(t *testing.T) {
	source := `#include <cuda_runtime.h>
void f(void **p) {
    const char *dir = "C:\\";
    const char *url = "http://example.com";
    (void)dir; (void)url;
    cudaMalloc(p, 8);
}
`
	got, count := translateBuiltin(source)
	if count != 2 {
		t.Fatalf("expected 2 replacements (include + cudaMalloc), got %d:\n%s", count, got)
	}
	if !strings.Contains(got, `const char *url = "http://example.com";`) {
		t.Fatalf("expected URL string preserved:\n%s", got)
	}
	if !strings.Contains(got, "hipMalloc(p, 8);") {
		t.Fatalf("expected cudaMalloc after escaped backslash string to be replaced:\n%s", got)
	}
}

func TestAnalyzeCUDASource_DeviceQualifierWordBoundary(t *testing.T) {
	source := `
void my__global__helper() {
    int x = 1;
    (void)x;
}
int main() {
    void *p = nullptr;
    myKernel<<<1, 32>>>(p);
    return 0;
}
`
	rep := AnalyzeCUDASource(source)
	if rep.HasDynamicLaunch {
		t.Fatalf("expected identifier containing __global__ not to trigger device context; issues=%+v", rep.Issues)
	}
}

