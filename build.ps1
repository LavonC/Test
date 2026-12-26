$ErrorActionPreference = "Stop"

Write-Host "Building UniCompute binaries..." -ForegroundColor Cyan

New-Item -ItemType Directory -Force -Path "bin" | Out-Null

$targets = @(
    @{ Out = "bin/unicompute-node.exe";        Pkg = "./cmd/unicompute-node" },
    @{ Out = "bin/unicompute-coordinator.exe"; Pkg = "./cmd/unicompute-coordinator" },
    @{ Out = "bin/verify-obj3.exe";            Pkg = "./cmd/verify-obj3" },
    @{ Out = "bin/test-samples.exe";           Pkg = "./cmd/test-samples" },
    @{ Out = "bin/unicompute-gui.exe";         Pkg = "./cmd/unicompute-gui" }
)

foreach ($t in $targets) {
    Write-Host "  go build -o $($t.Out) $($t.Pkg)" -ForegroundColor Gray
    go build -o $t.Out $t.Pkg
    if ($LASTEXITCODE -ne 0) {
        Write-Host "[ERROR] go build failed for $($t.Pkg) (exit $LASTEXITCODE)" -ForegroundColor Red
        exit $LASTEXITCODE
    }
}

Write-Host "Signing binaries for Windows Smart App Control / Code Integrity..." -ForegroundColor Yellow
$cert = Get-ChildItem Cert:\CurrentUser\My -CodeSigningCert -ErrorAction SilentlyContinue | Select-Object -First 1
if (-not $cert) {
    $cert = New-SelfSignedCertificate -Type CodeSigningCert -Subject "CN=UniCompute Dev" -CertStoreLocation "Cert:\CurrentUser\My"
}
foreach ($t in $targets) {
    Set-AuthenticodeSignature -Certificate $cert -FilePath $t.Out | Out-Null
}

Write-Host "`n[SUCCESS] Binaries built and signed successfully in .\bin\" -ForegroundColor Green
