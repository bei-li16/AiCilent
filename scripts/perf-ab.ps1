# Run with pwsh from the worktree. All binaries, fixtures and results are disposable.
[CmdletBinding()]
param(
    [ValidateSet('Bench','Windows','Linux','Probe')]
    [string] $Suite = 'Bench',
    [string] $Baseline = '9657a7a1',
    [ValidateRange(1, 50)] [int] $Rounds = 3,
    [string] $Distro = 'Ubuntu-22.04',
    [switch] $Steady,
    [switch] $Recovery
)
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true
$root = Split-Path $PSScriptRoot -Parent
$out = Join-Path $root ("artifacts/perf-{0}-{1:yyyyMMdd-HHmmss-fff}" -f $Suite, (Get-Date))
$src = Join-Path $out 'original'
$null = New-Item -ItemType Directory -Path $src
Write-Host "Results: $out"

function Build-Pair($source, $label) {
    Push-Location $source
    try {
        if ($Suite -eq 'Bench') {
            $null = New-Item -ItemType Directory -Path "$out/$label"
            go test -c -trimpath -o "$out/$label/" ./internal/middleware ./internal/router ./internal/server ./internal/stats ./internal/stream ./internal/adapter
        } elseif ($Suite -eq 'Probe') {
            go build -trimpath -o "$out/$label" ./cmd/proxy
        } else {
            go test -c -trimpath -o "$out/$label.test.exe" ./cmd/perfprobe
        }
    } finally { Pop-Location }
}

Push-Location $root
$envNames = 'GOMAXPROCS','CGO_ENABLED','GOOS','GOARCH','PERF_MATRIX','PERF_STEADY','PERF_RECOVERY'
$saved = @{}
foreach ($k in $envNames) { $saved[$k] = [Environment]::GetEnvironmentVariable($k) }
try {
    $revision = git rev-parse --verify --end-of-options "$Baseline^{commit}"
    git archive --format=tar --output="$out/base.tar" $revision cmd internal go.mod go.sum config/providers.example.yaml
    tar -xf "$out/base.tar" -C $src
    # The same measurement code is compiled in both variants. No production files copied.
    foreach ($file in @(
        'cmd/perfprobe/runtime_test.go','cmd/perfprobe/runtime_windows_test.go',
        'internal/server/dashboard_test.go','internal/router/role_perf_test.go',
        'internal/middleware/ingress_perf_test.go','internal/stats/history_perf_test.go',
        'internal/router/cpu_perf_test.go','internal/router/latency_perf_test.go',
        'internal/stream/memory_perf_test.go','internal/adapter/memory_perf_test.go'
    )) {
        if (Test-Path -LiteralPath $file) { Copy-Item -LiteralPath $file -Destination "$src/$file" }
    }
    $env:GOMAXPROCS = '4'
    $env:CGO_ENABLED = '0'
    $env:GOARCH = 'amd64'
    $linux = $Suite -in 'Linux','Probe'
    $env:GOOS = if ($linux) { 'linux' } else { 'windows' }
    $env:PERF_MATRIX = '1'
    $env:PERF_STEADY = [int]$Steady.IsPresent
    $env:PERF_RECOVERY = [int]$Recovery.IsPresent
    if ($linux) {
        $dir = (wsl.exe -d $Distro -- wslpath -a ($out.Replace('\','/'))).Trim()
    }
    if ($Suite -eq 'Probe') { go build -trimpath -o "$out/probe" ./cmd/perfprobe }
    Build-Pair $src 'A'
    Build-Pair $root 'B'

    for ($i=1; $i -le $Rounds; $i++) {
        $order = if ($i % 2) { 'A','B' } else { 'B','A' }
        foreach ($label in $order) {
            $name = "$label$i"
            Write-Host "$Suite $name"
            switch ($Suite) {
                'Bench' {
                    foreach ($test in (Get-ChildItem "$out/$label" -Filter '*.exe' | Sort-Object Name)) {
                        & $test.FullName '-test.run=^$' '-test.bench=.' '-test.benchtime=350ms' '-test.benchmem' |
                            Out-File "$out/$name.log" -Encoding utf8 -Append
                    }
                }
                'Windows' {
                    & "$out/$label.test.exe" '-test.run=TestRuntimeMatrix' '-test.v' | Out-File "$out/$name.log" -Encoding utf8
                }
                'Linux' {
                    wsl.exe -d $Distro -- env GOMAXPROCS=4 PERF_MATRIX=1 "PERF_STEADY=$env:PERF_STEADY" "PERF_RECOVERY=$env:PERF_RECOVERY" "$dir/$label.test.exe" '-test.run=TestRuntimeMatrix' '-test.v' |
                        Out-File "$out/$name.log" -Encoding utf8
                }
                'Probe' {
                    # Keep logs on the Linux filesystem so /proc/io reflects actual writes.
                    $work = (wsl.exe -d $Distro -- mktemp -d /tmp/ai-probe.XXXXXXXX).Trim()
                    Write-Host "Linux logs: $work"
                    wsl.exe -d $Distro -- env GOMAXPROCS=4 "$dir/probe" -binary "$dir/$label" -work $work -requests 320 |
                        Out-File "$out/$name.json" -Encoding utf8
                }
            }
        }
    }
} finally {
    foreach ($k in $envNames) { [Environment]::SetEnvironmentVariable($k, $saved[$k]) }
    Pop-Location
}
