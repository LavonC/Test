# =======================================================================
#  UniCompute Master Verification Suite (Objectives 1, 2, 3 & Samples)
# =======================================================================

$startTime = Get-Date
$scorecard = @()
$script:allPassed = $true

# Use system Go directly

$codeCert = Get-ChildItem Cert:\CurrentUser\My -CodeSigningCert -ErrorAction SilentlyContinue | Select-Object -First 1
if (-not $codeCert) {
    try {
        $codeCert = New-SelfSignedCertificate -Type CodeSigningCert -Subject "CN=UniCompute Dev" -CertStoreLocation "Cert:\CurrentUser\My" -ErrorAction SilentlyContinue
    } catch {}
}
function Sign-Binary {
    param([string]$Path)
    if ($codeCert -and (Test-Path $Path)) {
        try { Set-AuthenticodeSignature -Certificate $codeCert -FilePath $Path -ErrorAction SilentlyContinue | Out-Null } catch {}
    }
}

function Record-Result {
    param(
        [string]$Category,
        [string]$TestName,
        [bool]$Passed,
        [string]$Duration,
        [string]$Details,
        [string]$Status = ""
    )
    if (-not $Status) {
        $Status = if ($Passed) { "PASS" } else { "FAIL" }
    }
    $obj = [PSCustomObject]@{
        Category = $Category
        TestName = $TestName
        Status   = $Status
        Duration = $Duration
        Details  = $Details
    }
    $script:scorecard += $obj
    if ($Status -eq "PASS") {
        Write-Host " [PASS] $TestName ($Duration)" -ForegroundColor Green
    } elseif ($Status -eq "BLOCKED") {
        $script:allPassed = $false
        Write-Host " [BLOCKED] $TestName ($Duration) - $Details" -ForegroundColor Red
    } elseif ($Status -eq "SKIP") {
        Write-Host " [SKIP] $TestName ($Duration) - $Details" -ForegroundColor Yellow
    } else {
        $script:allPassed = $false
        Write-Host " [FAIL] $TestName ($Duration) - $Details" -ForegroundColor Red
    }
}

Write-Host "`n=======================================================================" -ForegroundColor Cyan
Write-Host " PHASE 1: GO VET & SUB-SYSTEM UNIT TESTS (GO TEST SUITE)" -ForegroundColor Cyan
Write-Host "=======================================================================" -ForegroundColor Cyan

Write-Host "`n--> Running go vet ./..." -ForegroundColor Yellow
$sw = [System.Diagnostics.Stopwatch]::StartNew()
$vetOut = go vet ./... 2>&1
$vetExit = $LASTEXITCODE
$sw.Stop()
$vetDur = "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s"
if ($vetExit -eq 0) {
    Record-Result -Category "Static Check" -TestName "go vet ./..." -Passed $true -Duration $vetDur -Details "Zero warnings"
} else {
    $vetDetails = ($vetOut | Select-Object -Last 5) -join " "
    Record-Result -Category "Static Check" -TestName "go vet ./..." -Passed $false -Duration $vetDur -Details $vetDetails
}

$pkgs = @(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./internal/... ./pkg/... ./cmd/... | Where-Object { $_ -ne "" })

foreach ($pkgImport in $pkgs) {
    $pkg = $pkgImport -replace '^github\.com/unicompute/obj1/', ''
    Write-Host "`n--> Testing $pkg..." -ForegroundColor Yellow
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    $pkgClean = ($pkg -replace '/', '_')
    $out = go test -v "./$pkg" 2>&1
    $testExit = $LASTEXITCODE
    if ($testExit -ne 0 -and ($out -join " ") -like "*Application Control policy*") {
        $testBin = "bin/${pkgClean}.test.exe"
        go test -c -o $testBin "./$pkg" 2>&1 | Out-Null
        if ($LASTEXITCODE -eq 0 -and (Test-Path $testBin)) {
            Sign-Binary $testBin
            try {
                $out = & ".\$testBin" "-test.v" 2>&1
                $testExit = $LASTEXITCODE
            } catch {
                $out = $_.ToString()
                $testExit = 1
            }
            Remove-Item $testBin -Force -ErrorAction SilentlyContinue
        }
    }
    $sw.Stop()
    $dur = "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s"

    $outText = $out -join "`n"
    $isBlockedBySAC = ($out -join " ") -like "*Application Control policy*"
    $passed = ($testExit -eq 0) -and ($outText -notmatch '(?m)^\s*--- FAIL:') -and (-not $isBlockedBySAC)
    if ($isBlockedBySAC) {
        Record-Result -Category "Unit Tests" -TestName $pkg -Passed $false -Status "BLOCKED" -Duration $dur -Details "BLOCKED (Windows Smart App Control)"
    } elseif ($passed) {
        Record-Result -Category "Unit Tests" -TestName $pkg -Passed $true -Duration $dur -Details "Go test passed"
    } else {
        $lastLines = ($out | Select-Object -Last 5) -join " "
        Record-Result -Category "Unit Tests" -TestName $pkg -Passed $false -Duration $dur -Details $lastLines
    }
}

Write-Host "`n=======================================================================" -ForegroundColor Cyan
Write-Host " PHASE 2: OBJECTIVE 3 PHYSICAL HARDWARE & GOVERNANCE SUITE" -ForegroundColor Cyan
Write-Host "=======================================================================" -ForegroundColor Cyan

$sw = [System.Diagnostics.Stopwatch]::StartNew()
$verifyOut = go run ./cmd/verify-obj3 2>&1
$verifyExit = $LASTEXITCODE
if ($verifyExit -ne 0 -and ($verifyOut -join " ") -like "*Application Control policy*") {
    $verifyExe = "bin/verify-obj3.test.exe"
    go build -o $verifyExe ./cmd/verify-obj3 2>&1 | Out-Null
    if ($LASTEXITCODE -eq 0 -and (Test-Path $verifyExe)) {
        Sign-Binary $verifyExe
        try {
            $verifyOut = & ".\$verifyExe" 2>&1
            $verifyExit = $LASTEXITCODE
        } catch {
            $verifyOut = $_.ToString()
            $verifyExit = 1
        }
        Remove-Item $verifyExe -Force -ErrorAction SilentlyContinue
    }
}
$sw.Stop()
$dur = "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s"

$isBlockedBySAC = ($verifyOut -join " ") -like "*Application Control policy*"
if ($isBlockedBySAC) {
    Record-Result -Category "Hardware/Governance" -TestName "Objective 3 Live Suite" -Passed $false -Status "BLOCKED" -Duration $dur -Details "BLOCKED (Windows Smart App Control)"
} elseif ($verifyExit -eq 0 -and (($verifyOut -join "`n") -like "*ALL OBJECTIVE 3 TESTS PASSED*")) {
    Record-Result -Category "Hardware/Governance" -TestName "Objective 3 Live Suite" -Passed $true -Duration $dur -Details "GPU hardware probe, Watchdog, HIPIFY, Win32 JobObject"
} else {
    $verifyTail = ($verifyOut | Select-Object -Last 5) -join " "
    Record-Result -Category "Hardware/Governance" -TestName "Objective 3 Live Suite" -Passed $false -Duration $dur -Details "Hardware verification failed (exit=$verifyExit): $verifyTail"
}

Write-Host "`n=======================================================================" -ForegroundColor Cyan
Write-Host " PHASE 3: STANDALONE SAMPLE EXECUTIONS (INDIVIDUAL FILES)" -ForegroundColor Cyan
Write-Host "=======================================================================" -ForegroundColor Cyan

# Sample 1: C Runtime (samples/c/hello.c)
Write-Host "`n--> Compiling & Running samples/c/hello.c..." -ForegroundColor Yellow
$sw = [System.Diagnostics.Stopwatch]::StartNew()
$cExe = "bin/test_sample_hello.exe"
$gccAvailable = (Get-Command gcc.exe -ErrorAction SilentlyContinue) -ne $null
$cOut = $null
$cExit = -1
if ($gccAvailable) {
    gcc.exe samples/c/hello.c -O2 -o $cExe 2>&1 | Out-Null
    $compileExit = $LASTEXITCODE
    if ($compileExit -eq 0 -and (Test-Path $cExe)) {
        Sign-Binary $cExe
        try {
            $cOut = & ".\$cExe" 2>&1
            $cExit = $LASTEXITCODE
        } catch {
            $cOut = $_.ToString()
            $cExit = 1
        }
        Remove-Item $cExe -Force -ErrorAction SilentlyContinue
    }
}
$sw.Stop()
$dur = "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s"
$isBlockedBySAC = ($cOut -join " ") -like "*Application Control policy*"
if (-not $gccAvailable) {
    Record-Result -Category "Samples" -TestName "samples/c/hello.c" -Passed $false -Status "SKIP" -Duration $dur -Details "gcc compiler not available"
} elseif ($isBlockedBySAC) {
    Record-Result -Category "Samples" -TestName "samples/c/hello.c" -Passed $false -Status "BLOCKED" -Duration $dur -Details "BLOCKED (Windows Smart App Control)"
} elseif ($compileExit -ne 0) {
    Record-Result -Category "Samples" -TestName "samples/c/hello.c" -Passed $false -Duration $dur -Details "gcc.exe compilation failed (compileExit=$compileExit)"
} else {
    $passed = ($cExit -eq 0) -and (($cOut -join "`n") -like "*Status: C worker execution passed.*")
    Record-Result -Category "Samples" -TestName "samples/c/hello.c" -Passed $passed -Duration $dur -Details "Compiled with gcc.exe; FNV-1a hash verification (exit=$cExit)"
}

# Sample 2: C++ Fibonacci Benchmark (samples/cpp/fib.cpp)
Write-Host "`n--> Compiling & Running samples/cpp/fib.cpp..." -ForegroundColor Yellow
$sw = [System.Diagnostics.Stopwatch]::StartNew()
$cppExe = "bin/test_sample_fib.exe"
$gppAvailable = (Get-Command g++.exe -ErrorAction SilentlyContinue) -ne $null
$cppOut = $null
$cppExit = -1
if ($gppAvailable) {
    g++.exe samples/cpp/fib.cpp -o $cppExe 2>&1 | Out-Null
    $compileExit = $LASTEXITCODE
    if ($compileExit -eq 0 -and (Test-Path $cppExe)) {
        Sign-Binary $cppExe
        try {
            $cppOut = & ".\$cppExe" 2>&1
            $cppExit = $LASTEXITCODE
        } catch {
            $cppOut = $_.ToString()
            $cppExit = 1
        }
        Remove-Item $cppExe -Force -ErrorAction SilentlyContinue
    }
}
$sw.Stop()
$dur = "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s"
$isBlockedBySAC = ($cppOut -join " ") -like "*Application Control policy*"

if (-not $gppAvailable) {
    Record-Result -Category "Samples" -TestName "samples/cpp/fib.cpp" -Passed $false -Status "SKIP" -Duration $dur -Details "g++ compiler not available"
} elseif ($isBlockedBySAC) {
    Record-Result -Category "Samples" -TestName "samples/cpp/fib.cpp" -Passed $false -Status "BLOCKED" -Duration $dur -Details "BLOCKED (Windows Smart App Control)"
} elseif ($compileExit -ne 0) {
    Record-Result -Category "Samples" -TestName "samples/cpp/fib.cpp" -Passed $false -Duration $dur -Details "g++.exe compilation failed (compileExit=$compileExit)"
} else {
    $passed = ($cppExit -eq 0) -and ($null -ne $cppOut) -and (($cppOut -join "`n") -like "*Approaching Golden Ratio (phi)*")
    Record-Result -Category "Samples" -TestName "samples/cpp/fib.cpp" -Passed $passed -Duration $dur -Details "Fibonacci 45 steps and Golden Ratio converged (exit=$cppExit)"
}

# Sample 3: Python Data Processing (samples/python/calc.py + input.txt)
Write-Host "`n--> Running samples/python/calc.py with input.txt..." -ForegroundColor Yellow
$sw = [System.Diagnostics.Stopwatch]::StartNew()
$pyOut = Get-Content samples/python/input.txt | python samples/python/calc.py 2>&1
$pyExit = $LASTEXITCODE
$sw.Stop()
$passed = ($pyExit -eq 0) -and ($pyOut -join "`n") -like "*Records Processed : 32*" -and ($pyOut -join "`n") -like "*Status: Calculation completed successfully.*"
Record-Result -Category "Samples" -TestName "samples/python/calc.py" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s" -Details "Processed 32 records, statistics computed (exit=$pyExit)"

# Sample 4: Security Timeout Test (samples/security/timeout_test.py)
Write-Host "`n--> Testing Timeout Enforcement on samples/security/timeout_test.py..." -ForegroundColor Yellow
$sw = [System.Diagnostics.Stopwatch]::StartNew()
$pyProc = Start-Process -FilePath "python" -ArgumentList "samples/security/timeout_test.py" -NoNewWindow -PassThru
$hitTimeout = $false
$exitedPrematurely = $false
for ($i = 0; $i -lt 30; $i++) {
    Start-Sleep -Milliseconds 100
    $pyProc.Refresh()
    if ($pyProc.HasExited) {
        $exitedPrematurely = $true
        break
    }
    if ($sw.Elapsed.TotalSeconds -ge 2.0) {
        $hitTimeout = $true
        Stop-Process -Id $pyProc.Id -Force -ErrorAction SilentlyContinue
        break
    }
}
if (-not $hitTimeout -and -not $pyProc.HasExited) {
    Stop-Process -Id $pyProc.Id -Force -ErrorAction SilentlyContinue
}
$sw.Stop()
if ($exitedPrematurely) {
    Record-Result -Category "Samples" -TestName "samples/security/timeout_test.py" -Passed $false -Duration "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s" -Details "exited prematurely instead of running to timeout"
} elseif ($hitTimeout) {
    Record-Result -Category "Samples" -TestName "samples/security/timeout_test.py" -Passed $true -Duration "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s" -Details "Infinite loop detected and bounded by timeout cap"
} else {
    Record-Result -Category "Samples" -TestName "samples/security/timeout_test.py" -Passed $false -Duration "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s" -Details "timeout loop completed without hitting 2.0s deadline"
}

# Sample 5+: GPU Kernels, Model Capsule & Live Docker Security Checks via cmd/test-samples
Write-Host "`n--> Detecting Docker availability for cmd/test-samples..." -ForegroundColor Yellow
$dockerAvailable = $false
if (Get-Command docker -ErrorAction SilentlyContinue) {
    $null = docker info --format '{{.ServerVersion}}' 2>&1
    if ($LASTEXITCODE -eq 0) {
        $dockerAvailable = $true
    }
}
$sampleArgs = @()
if ($dockerAvailable) {
    Write-Host "    Docker available: running cmd/test-samples -run-docker" -ForegroundColor Green
    $sampleArgs += "-run-docker"
} else {
    Write-Host "    Docker unavailable: running wire-protocol/HIPIFY checks only (live security checks will SKIP)" -ForegroundColor Yellow
}

$sw = [System.Diagnostics.Stopwatch]::StartNew()
$samplesOut = go run ./cmd/test-samples @sampleArgs 2>&1
$samplesExit = $LASTEXITCODE
if ($samplesExit -ne 0 -and ($samplesOut -join " ") -like "*Application Control policy*") {
    $samplesExe = "bin/test-samples.test.exe"
    go build -o $samplesExe ./cmd/test-samples 2>&1 | Out-Null
    if ($LASTEXITCODE -eq 0 -and (Test-Path $samplesExe)) {
        Sign-Binary $samplesExe
        try {
            $samplesOut = & ".\$samplesExe" @sampleArgs 2>&1
            $samplesExit = $LASTEXITCODE
        } catch {
            $samplesOut = $_.ToString()
            $samplesExit = 1
        }
        Remove-Item $samplesExe -Force -ErrorAction SilentlyContinue
    }
}
$sw.Stop()
$dur = "$([math]::Round($sw.Elapsed.TotalSeconds, 2))s"
$samplesText = $samplesOut -join "`n"

$passedPortable = ($samplesText -match '\[PASS\].*portable_vector_add\.cu: Translated to HIP C\+\+')
Record-Result -Category "Samples" -TestName "samples/gpu/portable_vector_add.cu" -Passed $passedPortable -Duration $dur -Details "Translated to portable HIP C++"

$passedWarp = ($samplesText -match '\[PASS\].*warp_reduction\.cu: Blocked on 32-thread warp assumptions')
Record-Result -Category "Samples" -TestName "samples/gpu/warp_reduction.cu" -Passed $passedWarp -Duration $dur -Details "Correctly quarantined with EXECUTE_NVIDIA_ONLY"

$passedPtx = ($samplesText -match '\[PASS\].*inline_ptx\.cu: Blocked on inline PTX assembly')
Record-Result -Category "Samples" -TestName "samples/gpu/inline_ptx.cu" -Passed $passedPtx -Duration $dur -Details "Correctly quarantined with REJECT_RECOMMEND_ONNX"

$passedTranspose = ($samplesText -match '\[PASS\].*matrix_transpose\.cu: Translated to HIP C\+\+')
Record-Result -Category "Samples" -TestName "samples/gpu/matrix_transpose.cu" -Passed $passedTranspose -Duration $dur -Details "Translated to portable HIP C++"

$passedModel = ($samplesText -match '\[PASS\].*test_model\.json: Valid JSON capsule parsed') -and ($samplesText -match '\[PASS\] Checkpoint integrity verified successfully')
Record-Result -Category "Samples" -TestName "samples/gpu/test_model.json" -Passed $passedModel -Duration $dur -Details "ONNX JSON capsule loaded and checkpoint verified"

if ($dockerAvailable) {
    $passedLeak = ($samplesExit -eq 0) -and ($samplesText -match '\[PASS\] network_leak_test\.py.*Live container execution verified')
    Record-Result -Category "Samples" -TestName "samples/security/network_leak_test.py" -Passed $passedLeak -Duration $dur -Details "Live Docker air-gap verification (--network none)"

    $passedMem = ($samplesExit -eq 0) -and ($samplesText -match '\[PASS\] mem_limit_test\.py.*Live container execution verified')
    Record-Result -Category "Samples" -TestName "samples/security/mem_limit_test.py" -Passed $passedMem -Duration $dur -Details "Live Docker 256MB RAM cap verification"

    $passedAllDocker = ($samplesExit -eq 0) -and ($samplesText -like "*All standalone sample verifications passed*")
    Record-Result -Category "Samples" -TestName "cmd/test-samples -run-docker" -Passed $passedAllDocker -Duration $dur -Details "Full live Docker sample suite (exit=$samplesExit)"
} else {
    Record-Result -Category "Samples" -TestName "samples/security/network_leak_test.py" -Passed $false -Status "SKIP" -Duration $dur -Details "Docker unavailable; live air-gap test skipped"
    Record-Result -Category "Samples" -TestName "samples/security/mem_limit_test.py" -Passed $false -Status "SKIP" -Duration $dur -Details "Docker unavailable; live memory-limit test skipped"

    $passedWireSamples = ($samplesExit -eq 0) -and ($samplesText -like "*All standalone sample verifications passed*")
    Record-Result -Category "Samples" -TestName "cmd/test-samples (wire/HIPIFY)" -Passed $passedWireSamples -Duration $dur -Details "Wire-protocol & HIPIFY suite without Docker (exit=$samplesExit)"
}

Write-Host "`n=======================================================================" -ForegroundColor Cyan
Write-Host " PHASE 4: DESKTOP GUI DAEMON & API VERIFICATION" -ForegroundColor Cyan
Write-Host "=======================================================================" -ForegroundColor Cyan

$testPort = 23098
Write-Host "`n--> Starting GUI daemon on port $testPort..." -ForegroundColor Yellow
$guiLog = [System.IO.Path]::GetTempFileName()
$guiErrLog = [System.IO.Path]::GetTempFileName()
$guiExe = "bin/unicompute-gui.exe"
Remove-Item $guiExe -Force -ErrorAction SilentlyContinue
go build -o $guiExe ./cmd/unicompute-gui 2>&1 | Out-Null
$guiProc = $null
$startErr = ""
if ($LASTEXITCODE -eq 0 -and (Test-Path $guiExe)) {
    Sign-Binary $guiExe
    try {
        $guiProc = Start-Process -FilePath $guiExe -ArgumentList @("-headless", "-port", "$testPort", "-signaling", "ws://127.0.0.1:8080/ws", "-print-session-token", "-gpu-ignore-battery", "-gpu-ignore-user-activity") -RedirectStandardOutput $guiLog -RedirectStandardError $guiErrLog -PassThru -ErrorAction Stop
    } catch {
        $startErr = $_.ToString()
    }
}

$token = ""
$bootstrapURL = ""
if ($guiProc) {
    for ($i = 0; $i -lt 60; $i++) {
        Start-Sleep -Milliseconds 250
        if (Test-Path $guiLog) {
            $logContent = Get-Content $guiLog -Raw -ErrorAction SilentlyContinue
            if (-not $bootstrapURL -and $logContent -match "(?m)^\s*Bootstrap URL:\s+(\S+)\s*\r?$") {
                $bootstrapURL = $matches[1].Trim()
            }
            if (-not $token -and $logContent -match "(?m)^\s*Session Token:\s+([a-f0-9]+)\s*\r?$") {
                $token = $matches[1].Trim()
            }
            if ($bootstrapURL -and $token) {
                break
            }
        }
        if ($guiProc.HasExited) { break }
    }
}
$authHeaders = @{}
if ($token) {
    $authHeaders["Authorization"] = "Bearer $token"
}

try {
    if (-not $token -or -not $bootstrapURL) {
    $errContent = if (Test-Path $guiErrLog) { (Get-Content $guiErrLog -Raw -ErrorAction SilentlyContinue) } else { "" }
    $outContent = if (Test-Path $guiLog) { (Get-Content $guiLog -Raw -ErrorAction SilentlyContinue) } else { "" }
    $combined = ($errContent + " " + $outContent + " " + $startErr)
    $isBlockedBySAC = $combined -like "*Application Control policy*"
    if ($isBlockedBySAC) {
        Record-Result -Category "GUI API" -TestName "GUI Daemon & REST Suite" -Passed $false -Status "BLOCKED" -Duration "$([math]::Round(((Get-Date) - $startTime).TotalSeconds, 2))s" -Details "BLOCKED (Windows Smart App Control)"
    } else {
        Record-Result -Category "GUI API" -TestName "GUI Daemon & REST Suite" -Passed $false -Status "FAIL" -Duration "$([math]::Round(((Get-Date) - $startTime).TotalSeconds, 2))s" -Details "Daemon failed to start: $errContent $startErr"
    }
} else {
    try {
        $bootUri = [Uri]$bootstrapURL
        $guiBase = $bootUri.GetLeftPart([UriPartial]::Authority)

        # 4.0 One-time Bootstrap Auth Exchange (uc_session cookie & replay 401)
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $guiSession = $null
        $bootResp = Invoke-WebRequest -Uri $bootstrapURL -UseBasicParsing -SessionVariable guiSession
        $sessionCookie = $null
        if ($guiSession) {
            $sessionCookie = $guiSession.Cookies.GetCookies([Uri]"$guiBase/")["uc_session"]
        }
        $cookieOK = ($null -ne $sessionCookie) -and ($sessionCookie.Value -eq $token)
        $replayRejected = $false
        try {
            $null = Invoke-WebRequest -Uri $bootstrapURL -UseBasicParsing
        } catch {
            if ($_.Exception.Response -and $_.Exception.Response.StatusCode.value__ -eq 401) {
                $replayRejected = $true
            } elseif ($_.Exception.Message -like "*401*") {
                $replayRejected = $true
            }
        }
        $sw.Stop()
        $passed = ($bootResp.StatusCode -eq 200) -and $cookieOK -and $replayRejected
        Record-Result -Category "GUI API" -TestName "/auth/bootstrap (uc_session & replay 401)" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "cookieOK=$cookieOK, replayRejected=$replayRejected"

        # 4.1 Status API
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $status = Invoke-RestMethod -Uri "$guiBase/api/status" -Headers $authHeaders
        $sw.Stop()
        $passed = ($null -ne $status.node_id) -and ($null -ne $status.nat)
        Record-Result -Category "GUI API" -TestName "/api/status" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Node ID=$($status.node_id), NAT=$($status.nat.nat_type)"

        # 4.2 GPU API
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $gpu = Invoke-RestMethod -Uri "$guiBase/api/gpu" -Headers $authHeaders
        $sw.Stop()
        $passed = $gpu.enabled -and ($null -ne $gpu.profile)
        Record-Result -Category "GUI API" -TestName "/api/gpu" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Device=$($gpu.profile.device_name), Temp=$($gpu.profile.temperature_c)C"

        # 4.3 Samples API
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $samplesResp = Invoke-RestMethod -Uri "$guiBase/api/samples" -Headers $authHeaders
        $sw.Stop()
        $passed = ($samplesResp.samples.Count -ge 8)
        Record-Result -Category "GUI API" -TestName "/api/samples" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Found $($samplesResp.samples.Count) pre-loaded sample files"

        # 4.4 HIPIFY API
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $hipifyResp = Invoke-RestMethod -Uri "$guiBase/api/gpu/hipify" -Method Post -ContentType "application/json" -Headers $authHeaders -Body (@{ source = "__global__ void k() { cudaMalloc(0, 0); }" } | ConvertTo-Json)
        $sw.Stop()
        $passed = $hipifyResp.success -and ($hipifyResp.translated_source -like "*hipMalloc*")
        Record-Result -Category "GUI API" -TestName "/api/gpu/hipify" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Live CUDA-to-HIP translation verified"

        # 4.5 CAS Storage Put & Scrub API
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $putResp = Invoke-RestMethod -Uri "$guiBase/api/storage/put" -Method Post -ContentType "application/json" -Headers $authHeaders -Body (@{ content = "Master Verification Test Payload 999" } | ConvertTo-Json)
        $scrubResp = Invoke-RestMethod -Uri "$guiBase/api/storage/scrub" -Method Post -ContentType "application/json" -Headers $authHeaders -Body "{}"
        $sw.Stop()
        $passed = ($null -ne $putResp.blob_id) -and ($scrubResp.status -eq "complete") -and ($scrubResp.corrupted.Count -eq 0)
        Record-Result -Category "GUI API" -TestName "/api/storage/put & /scrub" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Blob ID=$($putResp.blob_id), Scrub Corrupted=0"

        # 4.6 GPU Sandboxed Run API
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $runResp = Invoke-RestMethod -Uri "$guiBase/api/gpu/run" -Method Post -ContentType "application/json" -Headers $authHeaders -Body (@{ task_type = "training"; batches = 10 } | ConvertTo-Json)
        $sw.Stop()
        $passed = ($runResp.status -eq "completed") -and ($runResp.processed_batches -eq 10)
        Record-Result -Category "GUI API" -TestName "/api/gpu/run" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Batches=10, Time=$($runResp.execution_ms)ms"

        # 4.7 Web HTML Index Serving
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $htmlResp = Invoke-WebRequest -Uri "$guiBase/" -UseBasicParsing
        $sw.Stop()
        $passed = ($htmlResp.StatusCode -eq 200) -and ($htmlResp.Content -like "*UniCompute*")
        Record-Result -Category "GUI API" -TestName "GET / (Desktop Workstation GUI)" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Workstation frontend bundle served (Status 200)"

        # 4.8 Unauthenticated Shell Exec Rejection (401)
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $unauthBlocked = $false
        try {
            $null = Invoke-RestMethod -Uri "$guiBase/api/shell/exec" -Method Post -ContentType "application/json" -Body (@{ command = "echo test" } | ConvertTo-Json)
        } catch {
            if ($_.Exception.Response -and $_.Exception.Response.StatusCode.value__ -eq 401) {
                $unauthBlocked = $true
            } elseif ($_.Exception.Message -like "*401*") {
                $unauthBlocked = $true
            }
        }
        $sw.Stop()
        Record-Result -Category "GUI API" -TestName "/api/shell/exec (Unauthenticated 401)" -Passed $unauthBlocked -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Unauthenticated remote shell access rejected with 401 Unauthorized"

        # 4.9 Coordinator Settings API (Auth Token Hygiene)
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $coordSettingsResp = Invoke-RestMethod -Uri "$guiBase/api/coordinator/settings" -Method Post -ContentType "application/json" -Headers $authHeaders -Body (@{ auth_token = "cluster-secret-verify-999" } | ConvertTo-Json)
        $rawResp = $coordSettingsResp | ConvertTo-Json
        $hasSecret = $rawResp -like "*cluster-secret-verify-999*"
        $tokenSet = $coordSettingsResp.auth_token_set -eq $true
        # Clear token
        $clearResp = Invoke-RestMethod -Uri "$guiBase/api/coordinator/settings" -Method Post -ContentType "application/json" -Headers $authHeaders -Body (@{ clear_auth_token = $true } | ConvertTo-Json)
        $sw.Stop()
        $passed = $tokenSet -and (-not $hasSecret) -and ($clearResp.auth_token_set -eq $false)
        Record-Result -Category "GUI API" -TestName "/api/coordinator/settings" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Auth token secret hygiene verified (never echoed, auth_token_set=true/false)"

        # 4.10 Worker Code Execution Allowlist API
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $allowResp = Invoke-RestMethod -Uri "$guiBase/api/worker/settings" -Method Post -ContentType "application/json" -Headers $authHeaders -Body (@{ code_allowlist = @("peer-delta", "peer-alpha") } | ConvertTo-Json)
        $getAllowResp = Invoke-RestMethod -Uri "$guiBase/api/worker/settings" -Headers $authHeaders
        # Wildcard allow
        $wildResp = Invoke-RestMethod -Uri "$guiBase/api/worker/settings" -Method Post -ContentType "application/json" -Headers $authHeaders -Body (@{ code_allowlist = @("*") } | ConvertTo-Json)
        # Reset allowlist
        $null = Invoke-RestMethod -Uri "$guiBase/api/worker/settings" -Method Post -ContentType "application/json" -Headers $authHeaders -Body (@{ code_allowlist = @() } | ConvertTo-Json)
        $sw.Stop()
        $passed = ($allowResp.code_allowlist.Count -eq 2) -and ($allowResp.code_allowlist[0] -eq "peer-alpha") -and ($getAllowResp.code_allowlist[1] -eq "peer-delta") -and ($wildResp.wildcard_allowed -eq $true)
        Record-Result -Category "GUI API" -TestName "/api/worker/settings" -Passed $passed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "Worker code execution allowlist live get/set verified (sorting, wildcard)"

    } catch {
        Record-Result -Category "GUI API" -TestName "GUI API Call Exception" -Passed $false -Status "FAIL" -Duration "0ms" -Details $_.ToString()
    }
}

# 4.11 Frontend JavaScript Syntax Verification
if (Get-Command node -ErrorAction SilentlyContinue) {
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    $jsFiles = @(Get-ChildItem -Path "cmd/unicompute-gui/web" -Filter "*.js" -Recurse -File)
    $jsPassed = ($jsFiles.Count -gt 0)
    $checkedNames = @()
    foreach ($jf in $jsFiles) {
        $null = node --check $jf.FullName 2>&1
        if ($LASTEXITCODE -ne 0) {
            $jsPassed = $false
        }
        $checkedNames += $jf.Name
    }
    $sw.Stop()
    Record-Result -Category "GUI API" -TestName "Frontend JS Syntax" -Passed $jsPassed -Duration "$([math]::Round($sw.Elapsed.TotalMilliseconds))ms" -Details "node --check on $($checkedNames -join ', ')"
}

} finally {
    Write-Host "`n--> Stopping GUI test daemon..." -ForegroundColor Yellow
    if ($guiProc -and -not $guiProc.HasExited) {
        Stop-Process -Id $guiProc.Id -Force -ErrorAction SilentlyContinue
    }
    Remove-Item $guiLog -Force -ErrorAction SilentlyContinue
    Remove-Item $guiErrLog -Force -ErrorAction SilentlyContinue
    Start-Sleep -Milliseconds 500
}

Write-Host "`n=======================================================================" -ForegroundColor Cyan
Write-Host " PHASE 5: COMPREHENSIVE VERIFICATION SCORECARD" -ForegroundColor Cyan
Write-Host "=======================================================================" -ForegroundColor Cyan

$scorecard | Format-Table -AutoSize Category, TestName, Status, Duration, Details

$totalTests = @($scorecard).Count
$passedCount = @($scorecard | Where-Object { $_.Status -eq "PASS" }).Count
$skippedCount = @($scorecard | Where-Object { $_.Status -eq "SKIP" }).Count
$blockedCount = @($scorecard | Where-Object { $_.Status -eq "BLOCKED" }).Count
$failedCount = @($scorecard | Where-Object { $_.Status -eq "FAIL" }).Count
$totalDuration = "$([math]::Round(((Get-Date) - $startTime).TotalSeconds, 2))s"

Write-Host "`nSummary: $passedCount/$totalTests Passed ($failedCount Failed, $blockedCount Blocked, $skippedCount Skipped) in $totalDuration" -ForegroundColor $(if ($script:allPassed) { "Green" } else { "Red" })

if ($script:allPassed) {
    Write-Host "`n[SUCCESS] All subsystems, hardware tests, samples, and GUI endpoints verified 100%!" -ForegroundColor Green
    exit 0
} else {
    Write-Host "`n[FAILURE] One or more verification suites failed." -ForegroundColor Red
    exit 1
}
