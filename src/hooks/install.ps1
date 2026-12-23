# caveman — one-command hook installer for Claude Code (Windows PowerShell)
# Installs: SessionStart hook (auto-load rules) + SubagentStart hook (subagent mode) + UserPromptSubmit hook (mode tracking) + SessionEnd stats recorder
# Usage: powershell -ExecutionPolicy Bypass -File src\hooks\install.ps1
#   or:  powershell -ExecutionPolicy Bypass -File src\hooks\install.ps1 -Force
#   or (remote, no -Force support via pipe):
#        irm https://raw.githubusercontent.com/JuliusBrussee/caveman/main/src/hooks/install.ps1 | iex
#   Note: irm ... | iex cannot pass -Force. For force reinstall, save the file and run with -File.
param(
    [switch]$Force
)

$ErrorActionPreference = "Stop"

# Prefer node, fall back to Bun when Node is absent. The runtime also names
# every hook command written below, so the hooks keep working on a Bun-only
# machine.
$JsRuntime = "node"
if (-not (Get-Command node -ErrorAction SilentlyContinue)) {
    if (Get-Command bun -ErrorAction SilentlyContinue) {
        $JsRuntime = "bun"
    } else {
        Write-Host "ERROR: Node.js or Bun is required to install the caveman hooks (used" -ForegroundColor Red
        Write-Host "       to merge the hook config into settings.json safely)." -ForegroundColor Red
        Write-Host "       Install Node.js from https://nodejs.org or Bun from https://bun.sh." -ForegroundColor Red
        exit 1
    }
}
# Bun reads stdin with `-`; `--input-type=commonjs` is a Node flag.
$JsStdinArgs = @("--input-type=commonjs")
if ($JsRuntime -eq "bun") { $JsStdinArgs = @("-") }
$env:CAVEMAN_HOOK_RUNTIME = $JsRuntime

$ClaudeDir = if ($env:CLAUDE_CONFIG_DIR) { $env:CLAUDE_CONFIG_DIR } else { Join-Path $env:USERPROFILE ".claude" }
$HooksDir = Join-Path $ClaudeDir "hooks"
$Settings = Join-Path $ClaudeDir "settings.json"
$RepoUrl = "https://raw.githubusercontent.com/JuliusBrussee/caveman/main/src/hooks"

$HookFiles = @("package.json", "caveman-config.js", "caveman-parse.js", "caveman-activate.js", "caveman-mode-tracker.js", "caveman-stats.js", "caveman-statusline.sh", "caveman-statusline.ps1", "cavecrew-model-overrides.js")

# Resolve source — works from repo clone or remote
$ScriptDir = if ($PSScriptRoot) { $PSScriptRoot } else { $null }

# Use the unified JSONC parser when running from a clone. Standalone copies
# refuse unreadable settings before copying hooks or replacing existing files.
$SettingsHelper = ""
if ($ScriptDir) {
    $candidate = Join-Path $ScriptDir "../../installer/lib/settings.js"
    if (Test-Path -LiteralPath $candidate) { $SettingsHelper = $candidate }
}
$env:CAVEMAN_SETTINGS = $Settings
$env:CAVEMAN_HOOKS_DIR = $HooksDir
$env:CAVEMAN_SETTINGS_HELPER = $SettingsHelper
@'
const fs = require('fs');
try {
  const manifest = process.env.CAVEMAN_HOOKS_DIR + '/package.json';
  if (fs.existsSync(manifest)) {
    const value = JSON.parse(fs.readFileSync(manifest, 'utf8'));
    if (!value || typeof value !== 'object' || Array.isArray(value) || (value.type !== undefined && value.type !== 'commonjs')) {
      throw new Error('existing hooks/package.json is incompatible with CommonJS hooks');
    }
  }
  const file = process.env.CAVEMAN_SETTINGS;
  if (fs.existsSync(file)) {
    const helper = process.env.CAVEMAN_SETTINGS_HELPER;
    const value = helper ? require(helper).readSettings(file) : JSON.parse(fs.readFileSync(file, 'utf8'));
    if (!value || typeof value !== 'object' || Array.isArray(value)) throw new Error('settings.json must be a readable object');
  }
} catch (error) {
  console.error('Cannot install standalone hooks: ' + error.message);
  console.error('Nothing was changed. For JSONC settings, use installer/install.js from a clone.');
  process.exit(1);
}
'@ | & $JsRuntime @JsStdinArgs
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

# Check if already installed (unless -Force). Older installs only had two hook
# files, so require the full current set plus the hook registrations before we
# short-circuit.
if (-not $Force) {
    $AllFilesPresent = $true
    foreach ($hook in $HookFiles) {
        if (-not (Test-Path (Join-Path $HooksDir $hook))) {
            $AllFilesPresent = $false
            break
        }
    }

    $HooksWired = $false
    $HasStatusLine = $false
    if ($AllFilesPresent -and (Test-Path $Settings)) {
        $env:CAVEMAN_SETTINGS = $Settings
        $env:CAVEMAN_SETTINGS_HELPER = $SettingsHelper
        @'
const fs = require('fs');
try {
  const helper = process.env.CAVEMAN_SETTINGS_HELPER;
  const settings = helper
    ? require(helper).readSettings(process.env.CAVEMAN_SETTINGS)
    : JSON.parse(fs.readFileSync(process.env.CAVEMAN_SETTINGS, 'utf8'));
  // Probe for the exact script we wire for this event, not a bare
  // 'caveman' substring - that also matches user hooks merely
  // mentioning the word in a path (#593), which made us skip wiring
  // and silently leave caveman inactive. Mirrors install.sh.
  const hasCavemanHook = (event, script) =>
    Array.isArray(settings.hooks?.[event]) &&
    settings.hooks[event].some(e =>
      e.hooks && e.hooks.some(h => h.command && h.command.includes(script))
    );
  process.exit(
    hasCavemanHook('SessionStart', 'caveman-activate.js') &&
    hasCavemanHook('SubagentStart', 'caveman-activate.js') &&
    hasCavemanHook('UserPromptSubmit', 'caveman-mode-tracker.js') &&
    hasCavemanHook('SessionEnd', 'caveman-stats.js') &&
    !!settings.statusLine
      ? 0
      : 1
  );
} catch {
  process.exit(1);
}
'@ | & $JsRuntime @JsStdinArgs >$null 2>&1
        if ($LASTEXITCODE -eq 0) {
            $HooksWired = $true
            $HasStatusLine = $true
        }
    }

    if ($AllFilesPresent -and $HooksWired -and $HasStatusLine) {
        Write-Host "Caveman hooks already installed in $HooksDir"
        Write-Host "  Re-run with -Force to overwrite: powershell -File hooks\install.ps1 -Force"
        Write-Host ""
        Write-Host "Nothing to do. Hooks are already in place."
        exit 0
    }
}

if ($Force -and (Test-Path (Join-Path $HooksDir "caveman-activate.js"))) {
    Write-Host "Reinstalling caveman hooks (-Force)..."
} else {
    Write-Host "Installing caveman hooks..."
}

# 1. Ensure hooks dir exists
if (-not (Test-Path $HooksDir)) {
    New-Item -ItemType Directory -Path $HooksDir -Force | Out-Null
}

# 2. Copy or download hook files
foreach ($hook in $HookFiles) {
    $dest = Join-Path $HooksDir $hook
    if ($hook -eq "package.json" -and (Test-Path -LiteralPath $dest)) {
        Write-Host "  Preserved existing: $dest"
        continue
    }
    $localSource = if ($ScriptDir) { Join-Path $ScriptDir $hook } else { $null }

    if ($localSource -and (Test-Path $localSource)) {
        Copy-Item $localSource $dest -Force
    } else {
        Invoke-WebRequest -Uri "$RepoUrl/$hook" -OutFile $dest -UseBasicParsing
    }
    Write-Host "  Installed: $dest"
}

# 3. Wire hooks + statusline into settings.json (idempotent)
if (-not (Test-Path $Settings)) {
    Set-Content -Path $Settings -Value "{}"
}

# Back up existing settings.json before touching it. Back up ONCE: without the
# Test-Path guard a -Force reinstall overwrites the only pre-caveman copy with
# the already-merged file, destroying the user's recovery path. Same guard as
# installer/install.js.
if (-not (Test-Path "$Settings.bak")) {
    Copy-Item $Settings "$Settings.bak"
}

# Use the selected runtime for safe JSON merging — pass paths via env vars to avoid injection
# if the username contains a single quote (e.g., O'Brien).
# Use a single-quote here-string so PowerShell does NOT expand $variables inside.
$env:CAVEMAN_SETTINGS = $Settings -replace '\\', '/'
$env:CAVEMAN_HOOKS_DIR = $HooksDir -replace '\\', '/'

$nodeScript = @'
const fs = require('fs');
const settingsPath = process.env.CAVEMAN_SETTINGS;
const hooksDir = process.env.CAVEMAN_HOOKS_DIR;
const runtime = process.env.CAVEMAN_HOOK_RUNTIME === 'bun' ? 'bun' : 'node';
const managedStatusLinePath = hooksDir + '/caveman-statusline.ps1';
const shared = process.env.CAVEMAN_SETTINGS_HELPER ? require(process.env.CAVEMAN_SETTINGS_HELPER) : null;
const meta = {};
const settings = shared ? shared.readSettings(settingsPath, meta) : JSON.parse(fs.readFileSync(settingsPath, 'utf8'));
if (!settings || typeof settings !== 'object' || Array.isArray(settings)) throw new Error('settings.json must be a readable object');
if (meta.jsonc) console.log('  Comments are preserved in ' + settingsPath + '.bak; updated settings use JSON.');
if (!settings.hooks) settings.hooks = {};

// SessionStart
if (!settings.hooks.SessionStart) settings.hooks.SessionStart = [];
// Match the exact script, not a bare 'caveman' substring — that also matches
// user hooks merely mentioning the word in a path (#593), which made us skip
// wiring and silently leave caveman inactive.
const hasStart = settings.hooks.SessionStart.some(e =>
  e.hooks && e.hooks.some(h => h.command && h.command.includes('caveman-activate.js'))
);
if (!hasStart) {
  settings.hooks.SessionStart.push({
    hooks: [{
      type: 'command',
      command: runtime + ' "' + hooksDir + '/caveman-activate.js"',
      timeout: 30,
      statusMessage: 'Loading caveman mode...'
    }]
  });
}

// SubagentStart — hand subagents this session's active mode (#621)
if (!settings.hooks.SubagentStart) settings.hooks.SubagentStart = [];
const hasSubagent = settings.hooks.SubagentStart.some(e =>
  e.hooks && e.hooks.some(h => h.command && h.command.includes('caveman-activate.js'))
);
if (!hasSubagent) {
  settings.hooks.SubagentStart.push({
    hooks: [{
      type: 'command',
      command: runtime + ' "' + hooksDir + '/caveman-activate.js" --subagent',
      timeout: 30,
      statusMessage: 'Loading caveman mode for subagent...'
    }]
  });
}

// UserPromptSubmit
if (!settings.hooks.UserPromptSubmit) settings.hooks.UserPromptSubmit = [];
const hasPrompt = settings.hooks.UserPromptSubmit.some(e =>
  e.hooks && e.hooks.some(h => h.command && h.command.includes('caveman-mode-tracker.js'))
);
if (!hasPrompt) {
  settings.hooks.UserPromptSubmit.push({
    hooks: [{
      type: 'command',
      command: runtime + ' "' + hooksDir + '/caveman-mode-tracker.js"',
      timeout: 30,
      statusMessage: 'Tracking caveman mode...'
    }]
  });
}

// SessionEnd
if (!settings.hooks.SessionEnd) settings.hooks.SessionEnd = [];
const hasEnd = settings.hooks.SessionEnd.some(e =>
  e.hooks && e.hooks.some(h => h.command && h.command.includes('caveman-stats.js'))
);
if (!hasEnd) {
  settings.hooks.SessionEnd.push({
    hooks: [{
      type: 'command',
      command: runtime + ' "' + hooksDir + '/caveman-stats.js" --record',
      timeout: 5,
      statusMessage: 'Recording caveman stats...'
    }]
  });
}

// Statusline
if (!settings.statusLine) {
  settings.statusLine = {
    type: 'command',
    command: 'powershell -ExecutionPolicy Bypass -File "' + managedStatusLinePath + '"'
  };
  console.log('  Statusline badge configured.');
} else {
  const cmd = typeof settings.statusLine === 'string'
    ? settings.statusLine
    : (settings.statusLine.command || '');
  if (cmd.includes(managedStatusLinePath)) {
    console.log('  Statusline badge already configured.');
  } else {
    console.log('  NOTE: Existing statusline detected - caveman badge NOT added.');
    console.log('        See src/hooks/README.md to add the badge to your existing statusline.');
  }
}

if (shared) shared.writeSettings(settingsPath, settings);
else fs.writeFileSync(settingsPath, JSON.stringify(settings, null, 2) + '\n');
console.log('  Hooks wired in settings.json');
'@

$tmpScript = Join-Path $env:TEMP "caveman-install-$([System.Diagnostics.Process]::GetCurrentProcess().Id).js"
try {
    [System.IO.File]::WriteAllText($tmpScript, $nodeScript, [System.Text.Encoding]::UTF8)
    & $JsRuntime $tmpScript
    $MergeExitCode = $LASTEXITCODE
} finally {
    if (Test-Path $tmpScript) { Remove-Item $tmpScript -Force }
}
if ($MergeExitCode -ne 0) {
    Write-Host "Hook settings could not be updated; installation did not complete." -ForegroundColor Red
    exit $MergeExitCode
}

Write-Host ""
Write-Host "Done! Restart Claude Code to activate." -ForegroundColor Green
Write-Host ""
Write-Host "What's installed:"
Write-Host "  - SessionStart hook: auto-loads caveman rules every session"
Write-Host "  - SubagentStart hook: subagents inherit the session's active mode"
Write-Host "  - Mode tracker hook: updates statusline badge when you switch modes"
Write-Host "    (/caveman, /ultracave, /megacave, /caveman-commit, etc.)"
Write-Host "  - SessionEnd hook: records lifetime stats silently"
Write-Host "  - Statusline badge: shows [CAVEMAN], [ULTRACAVE] or [MEGACAVE]"
