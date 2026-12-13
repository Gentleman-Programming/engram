package plugin_test

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every invocation owns its script and trace. A late timed-out process cannot
// write another case's trace, and Cleanup retains partial evidence after Fatal.
func newTracedCodexSubagentCopy(t *testing.T, source []byte, expectCapture bool) (string, string) {
	t.Helper()
	pluginRoot := filepath.Join(t.TempDir(), "plugin root with spaces")
	adapterPath := filepath.Join(pluginRoot, "scripts", "subagent-stop.ps1")
	tracePath := filepath.Join(pluginRoot, "subagent-stages.log")
	if err := os.MkdirAll(filepath.Dir(adapterPath), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// A failed append can be the last event before the process is killed.
		if failures, err := os.ReadFile(tracePath + ".errors"); err == nil {
			t.Logf("SubagentStop trace diagnostics:\n%s", failures)
		} else if !os.IsNotExist(err) {
			t.Log("SubagentStop trace diagnostics unavailable")
		}
		trace, err := os.ReadFile(tracePath)
		if err != nil {
			t.Logf("SubagentStop phases unavailable (script entry or trace write not observed): %v", err)
			if !t.Failed() {
				t.Error("successful adapter must retain its phase trace")
			}
			return
		}
		t.Logf("test-owned SubagentStop phases:\n%s", trace)
		if t.Failed() {
			return
		}
		stages := []string{"entry", "stdin-consumed", "finalization", "completed"}
		if expectCapture {
			if bytes.Count(trace, []byte(" start_write_ms=")) != 1 || bytes.Count(trace, []byte(" pipeline_ms=")) != 1 {
				t.Error("successful capture must report JSON marker and pipeline durations")
			}
			if bytes.Count(trace, []byte(" lookup_ms=")) != 1 || bytes.Count(trace, []byte(" after_lookup_ms=")) != 1 {
				t.Error("successful capture must report lookup and remaining pipeline durations")
			}
			stages = []string{"entry", "stdin-consumed", "json-parse-start", "json-lookup-start", "json-lookup-resolved", "json-parse-end", "payload-inspection", "port-read", "port-validated", "project-call", "project-function-entry", "uri-encode-start", "uri-encode-end", "project-request", "project-response", "capture-request", "capture-response", "finalization", "completed"}
		}
		previous := -1
		for _, stage := range stages {
			marker := []byte(" " + stage + " elapsed_ms=")
			position := bytes.Index(trace, marker)
			if position <= previous || bytes.Count(trace, marker) != 1 {
				t.Errorf("adapter trace must contain %s exactly once in order", stage)
			}
			previous = position
		}
	})
	// Windows PowerShell may parse a BOM-less script as ANSI. Inject ASCII only
	// and decode the UTF-8 trace path, keeping payload/session data out of logs.
	prelude := "$engramTestClock = [Diagnostics.Stopwatch]::StartNew()\n" +
		"$engramTestTracePath = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('" + base64.StdEncoding.EncodeToString([]byte(tracePath)) + "'))\n" +
		`$engramTestErrors = $engramTestTracePath + '.errors'
function Write-EngramTestSubagentStage($stage) {
    try {
        $elapsed = $engramTestClock.Elapsed.TotalMilliseconds
        $extra = ''
        if ($stage -eq 'json-parse-end') {
            $extra = ' start_write_ms=' + $engramTestStartWriteMs + ' pipeline_ms=' + $engramTestPipelineMs
            if ($null -ne $engramTestAfterLookup) {
                $extra += ' lookup_ms=' + $engramTestLookupMs + ' after_lookup_ms=' + ($engramTestParseEnd - $engramTestAfterLookup)
            }
        }
        [IO.File]::AppendAllText($engramTestTracePath, ([DateTime]::UtcNow.ToString('o') + ' ' + $stage + ' elapsed_ms=' + $elapsed + $extra + [Environment]::NewLine))
        if ($stage -eq 'json-parse-start') {
            $script:engramTestStartWriteMs = $engramTestClock.Elapsed.TotalMilliseconds - $elapsed
        }
    } catch {
        try {
            [IO.File]::AppendAllText($engramTestErrors, ('trace write failed: ' + $stage + ' ' + $_.Exception.GetBaseException().GetType().Name + [Environment]::NewLine))
        } catch {}
    }
}
Write-EngramTestSubagentStage 'entry'
`
	const parse = "$payload = $rawInput | ConvertFrom-Json -ErrorAction Stop"
	text := string(source)
	for _, point := range []struct {
		anchor, stage string
		before        bool
	}{
		{"$rawInput = [Console]::In.ReadToEnd()", "stdin-consumed", false},
		{parse, "json-parse-start", true},
		{parse, "json-parse-end", false},
		{"$output = [string]$payload.last_assistant_message", "payload-inspection", true},
		{"$portText = [Environment]::GetEnvironmentVariable('ENGRAM_PORT')", "port-read", true},
		{`$engramUrl = "http://127.0.0.1:$port"`, "port-validated", true},
		{"$project = Resolve-EngramProject", "project-call", true},
		{"if ([string]::IsNullOrWhiteSpace($Cwd))", "project-function-entry", true},
		{"$encodedCwd = [System.Uri]::EscapeDataString($Cwd)", "uri-encode-start", true},
		{"$encodedCwd = [System.Uri]::EscapeDataString($Cwd)", "uri-encode-end", false},
		{"$resolution = Invoke-RestMethod", "project-request", true},
		{"$projectProperty =", "project-response", true},
		{`Invoke-WebRequest -Uri "$engramUrl/observations/passive"`, "capture-request", true},
		{`Invoke-WebRequest -Uri "$engramUrl/observations/passive" -Method Post -ContentType 'application/json' -Body $body -UseBasicParsing -TimeoutSec $captureTimeoutSec -MaximumRedirection 0 -ErrorAction Stop *> $null`, "capture-response", false},
		{"Write-HookDiagnostic 'passive capture failed; skipping'", "capture-error", true},
		{"    Write-EmptyHookResponse", "finalization", true},
		{"    Write-EmptyHookResponse", "completed", false},
	} {
		if strings.Count(text, point.anchor) != 1 {
			t.Fatalf("SubagentStop trace anchor %q must occur exactly once", point.anchor)
		}
		marker := "Write-EngramTestSubagentStage '" + point.stage + "'"
		if point.stage == "capture-request" {
			marker = "Write-EngramTestSubagentStage ('capture-timeout-sec-' + [int]$captureTimeoutSec)\n" + marker
		}
		replacement := point.anchor + "\n" + marker
		if point.before {
			replacement = marker + "\n" + point.anchor
		}
		text = strings.Replace(text, point.anchor, replacement, 1)
	}
	// Autoload can re-enter command lookup. Mark only the first lookup and
	// first matching cmdlet. after_lookup_ms includes any outer lookup still
	// unwinding. Only pipeline_ms includes the two lookup marker writes.
	const timedParse = `$engramTestCommands = $ExecutionContext.InvokeCommand
$engramTestPre = $engramTestCommands.PreCommandLookupAction
$engramTestPost = $engramTestCommands.PostCommandLookupAction
try {
    $engramTestCommands.PreCommandLookupAction = {
        param($sender, $eventArgs)
        if ($eventArgs.CommandName -eq 'ConvertFrom-Json' -and $null -eq $script:engramTestLookupStart) {
            Write-EngramTestSubagentStage 'json-lookup-start'
            $script:engramTestLookupStart = $engramTestClock.Elapsed.TotalMilliseconds
        }
    }
    $engramTestCommands.PostCommandLookupAction = {
        param($sender, $eventArgs)
        if ($eventArgs.CommandName -eq 'ConvertFrom-Json' -and $eventArgs.Command.Name -eq 'ConvertFrom-Json' -and
            $null -ne $script:engramTestLookupStart -and $null -eq $script:engramTestAfterLookup -and
            $eventArgs.Command.ModuleName -eq 'Microsoft.PowerShell.Utility' -and $eventArgs.Command.CommandType -eq 'Cmdlet') {
            $script:engramTestLookupMs = $engramTestClock.Elapsed.TotalMilliseconds - $script:engramTestLookupStart
            Write-EngramTestSubagentStage 'json-lookup-resolved'
            $script:engramTestAfterLookup = $engramTestClock.Elapsed.TotalMilliseconds
        }
    }
    $engramTestParseStart = $engramTestClock.Elapsed.TotalMilliseconds
    ` + parse + `
    $engramTestParseEnd = $engramTestClock.Elapsed.TotalMilliseconds
    $engramTestPipelineMs = $engramTestParseEnd - $engramTestParseStart
} finally {
    $engramTestCommands.PreCommandLookupAction = $engramTestPre
    $engramTestCommands.PostCommandLookupAction = $engramTestPost
}`
	text = strings.Replace(text, parse, timedParse, 1)
	if err := os.WriteFile(adapterPath, []byte(prelude+text), 0o644); err != nil {
		t.Fatal(err)
	}
	return pluginRoot, adapterPath
}
