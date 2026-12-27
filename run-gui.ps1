param(
    [string]$Id = "",
    [string]$Signaling = "ws://127.0.0.1:8080/ws",
    [int]$Port = 23080,
    [switch]$Headless,
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$ExtraArgs
)

$PSScriptRoot = Split-Path -Parent $MyInvocation.MyCommand.Path

Write-Host "=======================================================================" -ForegroundColor Cyan
Write-Host "  UniCompute Desktop Control Room (Objectives 1, 2, 3)" -ForegroundColor Cyan
Write-Host "=======================================================================" -ForegroundColor Cyan

# Locate executable
$guiExe = ""
if (Test-Path "$PSScriptRoot\unicompute-gui.exe") {
    $guiExe = "$PSScriptRoot\unicompute-gui.exe"
} elseif (Test-Path "$PSScriptRoot\bin\unicompute-gui.exe") {
    $guiExe = "$PSScriptRoot\bin\unicompute-gui.exe"
}

if (-not $guiExe) {
    if (Get-Command go -ErrorAction SilentlyContinue) {
        Write-Host "unicompute-gui.exe not found. Compiling GUI binary..." -ForegroundColor Yellow
        New-Item -ItemType Directory -Force -Path "$PSScriptRoot\bin" | Out-Null
        $prevCgo = $env:CGO_ENABLED
        $env:CGO_ENABLED = "0"
        $builtExe = "$PSScriptRoot\bin\unicompute-gui.exe"
        try {
            & go build -o $builtExe "$PSScriptRoot\cmd\unicompute-gui"
            $buildExit = $LASTEXITCODE
        } finally {
            if ($null -eq $prevCgo) {
                Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
            } else {
                $env:CGO_ENABLED = $prevCgo
            }
        }
        if ($buildExit -eq 0 -and (Test-Path $builtExe)) {
            $cert = Get-ChildItem Cert:\CurrentUser\My -CodeSigningCert -ErrorAction SilentlyContinue | Select-Object -First 1
            if (-not $cert) {
                try {
                    $cert = New-SelfSignedCertificate -Type CodeSigningCert -Subject "CN=UniCompute Dev" -CertStoreLocation "Cert:\CurrentUser\My" -ErrorAction SilentlyContinue
                } catch {}
            }
            if ($cert) {
                try { Set-AuthenticodeSignature -Certificate $cert -FilePath $builtExe -ErrorAction SilentlyContinue | Out-Null } catch {}
            }
            $guiExe = $builtExe
        }
    }
}

if (-not $guiExe) {
    Write-Host "[ERROR] Could not find unicompute-gui.exe in root or bin/" -ForegroundColor Red
    exit 1
}

# Prepare arguments
$guiArgs = @("-port", "$Port")
if ($Id) { $guiArgs += @("-id", $Id) }
if ($Signaling) { $guiArgs += @("-signaling", $Signaling) }
if ($Headless) { $guiArgs += @("-headless") }
if ($ExtraArgs) { $guiArgs += $ExtraArgs }

Write-Host "Starting unicompute-gui directly on port $Port..." -ForegroundColor Green
& $guiExe @guiArgs
