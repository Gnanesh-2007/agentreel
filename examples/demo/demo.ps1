<#
The agentreel demo, end to end, with a real OpenAI SDK agent and a scripted model.

  powershell -File examples\demo\demo.ps1            run the demo
  powershell -File examples\demo\demo.ps1 -Record    also write docs\demo.cast and docs\demo.html

What is real: the agent (examples/demo/agent.py, built on the official `openai` package, streaming
tool calls), the proxy, the snapshots, the file edits, the pytest runs. What is scripted: the model.
`fakellm` answers per model name from scenario.json, so "weak-model" makes a subtly wrong fix and
"strong-model" makes the right one, offline and free, every time.

Needs: Go (to build), Python with `openai` and `pytest` installed in a venv (default $env:TEMP\abx-venv).
#>
param(
    [switch]$Record,
    [string]$Venv = (Join-Path $env:TEMP 'abx-venv'),
    [int]$Port = 9911
)
$ErrorActionPreference = 'Continue'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$root = (Resolve-Path (Join-Path $here '..\..')).Path
$ESC = [char]27

# ---- build and set up (not recorded) ----
$goBin = 'C:\Program Files\Go\bin'
if (Test-Path $goBin) { $env:Path = "$goBin;$env:Path" }
Push-Location $root
go build -o bin\agentreel.exe .\cmd\agentreel
go build -o bin\fakellm.exe .\cmd\fakellm
Pop-Location
$ab = Join-Path $root 'bin\agentreel.exe'
if (-not (Test-Path (Join-Path $Venv 'Scripts\python.exe'))) { throw "No venv at $Venv. Create it: python -m venv $Venv ; $Venv\Scripts\pip install openai pytest" }
$env:Path = "$Venv\Scripts;$env:Path"

$ws = Join-Path $env:TEMP 'abx-demo-ws'
Remove-Item $ws -Recurse -Force -ErrorAction SilentlyContinue
Copy-Item (Join-Path $here 'repo') $ws -Recurse
Copy-Item (Join-Path $here 'agent.py') $ws
$prices = Join-Path $here 'prices.json'

$fake = Start-Process (Join-Path $root 'bin\fakellm.exe') -PassThru -WindowStyle Hidden `
    -ArgumentList '-addr', "127.0.0.1:$Port", '-delay', '8ms', '-scenario', (Join-Path $here 'scenario.json')
Start-Sleep 1
$env:OPENAI_BASE_URL = "http://127.0.0.1:$Port/v1"
Remove-Item Env:OPENAI_API_KEY -ErrorAction SilentlyContinue

# ---- recording ----
$events = New-Object System.Collections.ArrayList
$script:t = 0.0
function Emit([string]$text, [double]$delay) {
    $script:t += $delay
    [void]$events.Add(@($script:t, $text))
}
function Clean([string]$s) {
    $s = $s.Replace($root, '<agentreel>').Replace($root.Replace('\', '/'), '<agentreel>')
    $s = $s.Replace($ws, '~/shop').Replace($ws.Replace('\', '/'), '~/shop')
    $s = $s.Replace($env:TEMP, '%TEMP%').Replace($env:USERNAME, 'you')
    return $s
}
function Colorize([string]$line) {
    if ($line -match '^\+(?!\+\+)') { return "$ESC[32m$line$ESC[0m" }
    if ($line -match '^-(?!--)') { return "$ESC[31m$line$ESC[0m" }
    if ($line -match '^@@') { return "$ESC[36m$line$ESC[0m" }
    if ($line -match 'RESULT: tests PASS') { return "$ESC[1;32m$line$ESC[0m" }
    if ($line -match 'RESULT: tests FAIL') { return "$ESC[1;31m$line$ESC[0m" }
    if ($line -match '^\s*(replayed|live)\s') { return "$ESC[33m$line$ESC[0m" }
    if ($line -match '^agentreel: (snapshot|firewall|spend|no price)') { return "$ESC[90m$line$ESC[0m" }
    return $line
}
function Say([string]$comment, [double]$pause) {
    Write-Host "`n# $comment" -ForegroundColor Cyan
    Emit "$ESC[1;36m# $comment$ESC[0m`r`n" $pause
}
function Run([string]$display, [scriptblock]$block, [double]$lineDelay) {
    Write-Host "> $display" -ForegroundColor Green
    Emit "$ESC[1;32m`$$ESC[0m " 0.5
    foreach ($ch in $display.ToCharArray()) { Emit ([string]$ch) 0.035 }
    Emit "`r`n" 0.5
    $out = & $block 2>&1 | ForEach-Object { "$_" } | Where-Object { $_ -ne 'System.Management.Automation.RemoteException' }
    $script:lastExit = $LASTEXITCODE
    foreach ($line in $out) {
        $line = Clean $line
        Write-Host $line
        Emit ((Colorize $line) + "`r`n") $lineDelay
    }
}

try {
    Push-Location $ws

    Say 'A coding agent (real OpenAI SDK) is asked to fix a failing test suite.' 0.8
    Run 'agentreel run -max-cost 1 -- python agent.py' { & $ab run -max-cost 1 -prices $prices -- python agent.py } 0.3
    Say "The agent announced success, but its own final check says FAIL (exit code $script:lastExit). What happened, step by step?" 1.2
    Run 'agentreel steps' { & $ab steps } 0.08

    Say 'Step 4 wrote the fix. What exactly did it change?' 1.5
    Run 'agentreel diff 4' { & $ab diff 4 } 0.1

    Say '// instead of /: integer division. Rewind to step 4 and let a stronger model take over. Steps 1-3 replay from the recording.' 2.0
    Run 'agentreel fork -from 4 -model strong-model -yes' { & $ab fork -from 4 -model strong-model -prices $prices -yes } 0.25

    $ids = @((& $ab runs) | ForEach-Object { ($_ -split '\s+')[0] } | Where-Object { $_ })
    Say 'Both timelines side by side:' 1.5
    Run 'agentreel compare <original> <fork>' { & $ab compare $ids[0] $ids[1] } 0.1

    Say 'Share the failing run as one file. It carries the recording and the disk state, with secrets removed.' 2.0
    Run 'agentreel export <original run> -o shop-bug.agenttrace' { & $ab export $ids[0] -o shop-bug.agenttrace } 0.1
    Say 'Anyone can replay it from step 4 on their own machine:' 1.0
    Emit "$ESC[1;32m`$$ESC[0m agentreel fork shop-bug.agenttrace -from 4 -workspace <empty dir>`r`n" 0.6
    Emit "`r`n" 2.0
    Pop-Location
}
finally {
    Stop-Process -Id $fake.Id -Force -ErrorAction SilentlyContinue
}

if ($Record) {
    $docs = Join-Path $root 'docs'
    New-Item -ItemType Directory -Force $docs | Out-Null
    $inv = [Globalization.CultureInfo]::InvariantCulture
    $lines = New-Object System.Collections.ArrayList
    [void]$lines.Add('{"version": 2, "width": 118, "height": 38, "title": "agentreel: rewind an AI agent, fix it, replay it", "env": {"TERM": "xterm-256color"}}')
    foreach ($e in $events) {
        $json = ($e[1] | ConvertTo-Json -Compress)
        [void]$lines.Add(('[{0}, "o", {1}]' -f $e[0].ToString('0.000', $inv), $json))
    }
    $cast = Join-Path $docs 'demo.cast'
    [IO.File]::WriteAllLines($cast, $lines, (New-Object Text.UTF8Encoding($false)))

    $template = [IO.File]::ReadAllText((Join-Path $here 'player.html'), [Text.Encoding]::UTF8)
    $castText = [IO.File]::ReadAllText($cast, [Text.Encoding]::UTF8)
    $castJson = ($castText | ConvertTo-Json -Compress).Replace('</', '<\/')
    $html = $template.Replace('"__CAST__"', $castJson)
    [IO.File]::WriteAllText((Join-Path $docs 'demo.html'), $html, (New-Object Text.UTF8Encoding($false)))
    Write-Host "`nwrote $cast and docs\demo.html ($([math]::Round($script:t)) seconds)" -ForegroundColor Yellow
}
