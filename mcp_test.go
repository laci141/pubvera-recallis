package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// These tests talk to /mcp with the official SDK's own CLIENT, through
// newMux, so they measure what a real MCP host sees: the route, the protocol,
// the tool list and the tool results.
//
// The child CLI is this test binary again (the Grantvera pattern). init()
// reads mcpHelperEnv before TestMain and, in a helper mode, behaves like the
// CLI and exits:
//
//   - echo-args: the hit shape, with one row whose "argv" is the argv the
//     server passed.
//   - hits: the hit shape with mcpHelperRowsEnv rows of about
//     mcpHelperRowBytesEnv bytes each and meta.results.total mcpHelperTotalEnv.
//   - empty: the CLI's no-hit shape ("records":[], "total":0), exit 0.
//   - not-json: text that is not JSON, exit 0.
//   - odd-json: valid JSON in neither shape (rows without meta), exit 0.
//   - fail: "SECRET-STDERR" on stderr, exit 1.
//
// With mcpHelperCounterEnv set, every helper run first appends one line to
// that file, so a test can prove that NO process was started.
const (
	mcpHelperEnv         = "RECALLIS_MCP_TEST_HELPER"
	mcpHelperCounterEnv  = "RECALLIS_MCP_TEST_COUNTER"
	mcpHelperRowsEnv     = "RECALLIS_MCP_TEST_ROWS"
	mcpHelperRowBytesEnv = "RECALLIS_MCP_TEST_ROW_BYTES"
	mcpHelperTotalEnv    = "RECALLIS_MCP_TEST_TOTAL"
	mcpHelperEnvPrefix   = "RECALLIS_MCP_TEST_"
)

// mcpWantSelect is the --select value the list tools must send, written out
// here rather than taken from mcp.go so a change to either side fails a test.
const mcpWantSelect = "recall_number,classification,status,product_description,reason_for_recall,recalling_firm,product_quantity,distribution_pattern,recall_initiation_date,report_date,termination_date"

// mcpWantAlways ends every notice.
const mcpWantAlways = "openFDA enforcement data, not medical advice. No matching record does not mean a drug is safe."

func init() {
	mode := os.Getenv(mcpHelperEnv)
	if mode == "" {
		return
	}
	if p := os.Getenv(mcpHelperCounterEnv); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintln(f, "run")
			f.Close()
		}
	}
	switch mode {
	case "echo-args":
		writeHitShape([]any{map[string]any{"argv": os.Args[1:]}}, 1)
	case "hits":
		n, _ := strconv.Atoi(os.Getenv(mcpHelperRowsEnv))
		size, _ := strconv.Atoi(os.Getenv(mcpHelperRowBytesEnv))
		total, _ := strconv.Atoi(os.Getenv(mcpHelperTotalEnv))
		rows := make([]any, 0, n)
		for i := 0; i < n; i++ {
			base := fmt.Sprintf(`{"product_description":"","recall_number":"D-%04d-2026"}`, i)
			rows = append(rows, map[string]any{
				"recall_number":       fmt.Sprintf("D-%04d-2026", i),
				"product_description": strings.Repeat("x", max(size-len(base), 0)),
			})
		}
		writeHitShape(rows, total)
	case "empty":
		b, _ := json.MarshalIndent(map[string]any{
			"total":      0,
			"records":    []any{},
			"message":    `no recall records found for "aspirin" in openFDA enforcement data`,
			"disclaimer": "Recall records are not a safety rating.",
		}, "", "  ")
		os.Stdout.Write(b)
	case "not-json":
		os.Stdout.Write([]byte("warn: this is not JSON\n"))
	case "odd-json":
		os.Stdout.Write([]byte(`{"results":[{"recall_number":"D-0001-2026"}]}`))
	case "fail":
		os.Stderr.Write([]byte("SECRET-STDERR upstream said something private\n"))
		os.Exit(1)
	default:
		return
	}
	os.Exit(0)
}

// writeHitShape prints the openFDA hit shape the CLI passes through with --json.
func writeHitShape(rows []any, total int) {
	b, _ := json.MarshalIndent(map[string]any{
		"meta": map[string]any{
			"disclaimer":   "Do not rely on openFDA to make decisions regarding medical care.",
			"last_updated": "2026-11-28",
			"results":      map[string]int{"skip": 0, "limit": len(rows), "total": total},
		},
		"results": rows,
	}, "", "  ")
	os.Stdout.Write(b)
}

// useMCPHelper makes the child CLI this test binary in the given mode. The
// child environment is an allowlist (cliEnv), so the helper variables are let
// through for this test only.
func useMCPHelper(t *testing.T, mode string) {
	t.Helper()
	prev := cliEnvTestPrefixes
	cliEnvTestPrefixes = append(append([]string{}, prev...), mcpHelperEnvPrefix)
	t.Cleanup(func() { cliEnvTestPrefixes = prev })
	t.Setenv("CLI_BIN", os.Args[0])
	t.Setenv(mcpHelperEnv, mode)
}

// useMCPHits makes the child print n rows of about size bytes, total matches.
func useMCPHits(t *testing.T, n, size, total int) {
	t.Helper()
	useMCPHelper(t, "hits")
	t.Setenv(mcpHelperRowsEnv, strconv.Itoa(n))
	t.Setenv(mcpHelperRowBytesEnv, strconv.Itoa(size))
	t.Setenv(mcpHelperTotalEnv, strconv.Itoa(total))
}

// useMCPCounter makes every helper run append a line to a fresh file and
// returns a func that reports how many runs there were.
func useMCPCounter(t *testing.T) func() int {
	t.Helper()
	p := filepath.Join(t.TempDir(), "runs.txt")
	t.Setenv(mcpHelperCounterEnv, p)
	return func() int {
		b, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatalf("read run counter: %v", err)
		}
		return strings.Count(string(b), "run\n")
	}
}

// connectMCP serves newMux on a test server and connects the SDK client to
// its /mcp route.
func connectMCP(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ts := httptest.NewServer(newMux())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "recallis-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (text string, isError bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("%s: got %d content blocks, want 1", name, len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("%s: content is %T, want *mcp.TextContent", name, res.Content[0])
	}
	if res.StructuredContent != nil {
		t.Errorf("%s: structuredContent is set; the JSON must be sent once, as text", name)
	}
	return tc.Text, res.IsError
}

// mcpResult is the envelope every successful tool call returns.
type mcpResult struct {
	Notice      string            `json:"notice"`
	Status      string            `json:"status"`
	Total       int               `json:"total"`
	Returned    int               `json:"returned"`
	CLIReturned int               `json:"cli_returned"`
	Requested   int               `json:"requested"`
	Truncated   bool              `json:"truncated"`
	LastUpdated string            `json:"last_updated"`
	Results     []json.RawMessage `json:"results"`
}

// callOK calls a tool that must succeed and decodes its envelope.
func callOK(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (mcpResult, string) {
	t.Helper()
	text, isErr := callTool(t, cs, name, args)
	if isErr {
		t.Fatalf("%s %v: isError, text %q", name, args, text)
	}
	var res mcpResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("%s %v: result is not the JSON envelope: %v (%.300q)", name, args, err, text)
	}
	if res.Returned != len(res.Results) {
		t.Errorf("%s: returned = %d, but results has %d rows", name, res.Returned, len(res.Results))
	}
	return res, text
}

// echoedArgv reads the argv the echo-args helper put in its one row.
func echoedArgv(t *testing.T, res mcpResult) []string {
	t.Helper()
	if len(res.Results) != 1 {
		t.Fatalf("echo-args: got %d rows, want 1", len(res.Results))
	}
	var row struct {
		Argv []string `json:"argv"`
	}
	if err := json.Unmarshal(res.Results[0], &row); err != nil {
		t.Fatalf("echo-args row: %v (%s)", err, res.Results[0])
	}
	return row.Argv
}

// T1: exactly the four tools, read-only, and only the first field required.
func TestMCPListsFourReadOnlyTools(t *testing.T) {
	cs := connectMCP(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	wantRequired := map[string][]string{
		"check_drug_recalls":  {"drug"},
		"search_firm_recalls": {"firm"},
		"recent_recalls":      nil,
		"get_recall":          {"recall_number"},
	}
	if len(res.Tools) != len(wantRequired) {
		t.Fatalf("got %d tools, want %d", len(res.Tools), len(wantRequired))
	}
	for _, tool := range res.Tools {
		want, ok := wantRequired[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		a := tool.Annotations
		switch {
		case a == nil:
			t.Errorf("%s: no annotations", tool.Name)
		case !a.ReadOnlyHint, !a.IdempotentHint:
			t.Errorf("%s: readOnlyHint=%v idempotentHint=%v, want both true", tool.Name, a.ReadOnlyHint, a.IdempotentHint)
		case a.OpenWorldHint == nil || !*a.OpenWorldHint:
			t.Errorf("%s: openWorldHint is not true", tool.Name)
		case a.DestructiveHint == nil || *a.DestructiveHint:
			t.Errorf("%s: destructiveHint is not false", tool.Name)
		}
		if tool.OutputSchema != nil {
			t.Errorf("%s: has an outputSchema; the result must not be duplicated as structuredContent", tool.Name)
		}
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s: marshal schema: %v", tool.Name, err)
		}
		var schema struct {
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatalf("%s: read schema: %v", tool.Name, err)
		}
		if len(schema.Required) == 0 && len(want) == 0 {
			continue
		}
		if !reflect.DeepEqual(schema.Required, want) {
			t.Errorf("%s: required = %v, want %v", tool.Name, schema.Required, want)
		}
	}
}

// T2 (+ firm, recent): the argv each list tool sends, --select included.
func TestMCPListToolsArgv(t *testing.T) {
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)

	cases := []struct {
		name string
		tool string
		args map[string]any
		want []string
	}{
		{"check default", "check_drug_recalls", map[string]any{"drug": "aspirin"},
			[]string{"check", "aspirin", "--limit", "100", "--json", "--select", mcpWantSelect}},
		{"check trims the drug", "check_drug_recalls", map[string]any{"drug": "  aspirin  "},
			[]string{"check", "aspirin", "--limit", "100", "--json", "--select", mcpWantSelect}},
		{"check class I maps to 1 before --limit", "check_drug_recalls", map[string]any{"drug": "aspirin", "class": "I"},
			[]string{"check", "aspirin", "--class", "1", "--limit", "100", "--json", "--select", mcpWantSelect}},
		{"check class III, limit 1", "check_drug_recalls", map[string]any{"drug": "aspirin", "class": "III", "limit": 1},
			[]string{"check", "aspirin", "--class", "3", "--limit", "1", "--json", "--select", mcpWantSelect}},
		{"check limit 100", "check_drug_recalls", map[string]any{"drug": "aspirin", "limit": 100},
			[]string{"check", "aspirin", "--limit", "100", "--json", "--select", mcpWantSelect}},
		{"firm default", "search_firm_recalls", map[string]any{"firm": "Pfizer"},
			[]string{"firm", "Pfizer", "--limit", "100", "--json", "--select", mcpWantSelect}},
		{"firm limit 7", "search_firm_recalls", map[string]any{"firm": "Pfizer", "limit": 7},
			[]string{"firm", "Pfizer", "--limit", "7", "--json", "--select", mcpWantSelect}},
		{"recent default", "recent_recalls", map[string]any{},
			[]string{"recent", "--days", "30", "--limit", "100", "--json", "--select", mcpWantSelect}},
		{"recent 365 days, limit 50", "recent_recalls", map[string]any{"days": 365, "limit": 50},
			[]string{"recent", "--days", "365", "--limit", "50", "--json", "--select", mcpWantSelect}},
	}
	for _, c := range cases {
		res, _ := callOK(t, cs, c.tool, c.args)
		if got := echoedArgv(t, res); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: argv = %q, want %q", c.name, got, c.want)
		}
		wantLimit, _ := strconv.Atoi(c.want[slicesIndex(c.want, "--limit")+1])
		if res.Requested != wantLimit {
			t.Errorf("%s: requested = %d, want %d", c.name, res.Requested, wantLimit)
		}
		if res.LastUpdated != "2026-11-28" {
			t.Errorf("%s: last_updated = %q, want 2026-11-28", c.name, res.LastUpdated)
		}
	}
}

func slicesIndex(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

// T10: get_recall sends no --select and asks for one record.
func TestMCPGetRecallArgv(t *testing.T) {
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)
	res, _ := callOK(t, cs, "get_recall", map[string]any{"recall_number": " D-0123-2026 "})
	want := []string{"reference", "D-0123-2026", "--json"}
	if got := echoedArgv(t, res); !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %q, want %q", got, want)
	}
	if res.Requested != 1 {
		t.Errorf("requested = %d, want 1", res.Requested)
	}
	if res.Status != "complete" || res.Total != 1 || res.Returned != 1 {
		t.Errorf("status=%q total=%d returned=%d, want complete 1 1", res.Status, res.Total, res.Returned)
	}
}

// T3: invalid input is a tool error and no CLI process is started. The
// positive control at the end proves the counter does count real runs.
func TestMCPInvalidInputStartsNoProcess(t *testing.T) {
	useMCPHelper(t, "echo-args")
	runs := useMCPCounter(t)
	cs := connectMCP(t)

	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"check_drug_recalls", map[string]any{"drug": "aspirin", "limit": 101}, "limit must be between 1 and 100"},
		{"check_drug_recalls", map[string]any{"drug": "aspirin", "limit": -1}, "limit must be between 1 and 100"},
		{"search_firm_recalls", map[string]any{"firm": "Pfizer", "limit": 101}, "limit must be between 1 and 100"},
		{"recent_recalls", map[string]any{"limit": 101}, "limit must be between 1 and 100"},
		{"recent_recalls", map[string]any{"days": 366}, "days must be between 1 and 365"},
		{"recent_recalls", map[string]any{"days": -1}, "days must be between 1 and 365"},
		{"check_drug_recalls", map[string]any{"drug": "aspirin", "class": "IV"}, "class must be one of I, II, III"},
		{"check_drug_recalls", map[string]any{"drug": "-x"}, "drug must not start with '-'"},
		{"check_drug_recalls", map[string]any{"drug": "   "}, "missing drug"},
		{"search_firm_recalls", map[string]any{"firm": "--help"}, "firm must not start with '-'"},
		{"get_recall", map[string]any{"recall_number": "-D-1"}, "recall_number must not start with '-'"},
		{"get_recall", map[string]any{"recall_number": ""}, "missing recall_number"},
	}
	for _, c := range cases {
		text, isErr := callTool(t, cs, c.tool, c.args)
		if !isErr {
			t.Errorf("%s %v: isError is false (text %.200q)", c.tool, c.args, text)
		}
		if !strings.Contains(text, c.want) {
			t.Errorf("%s %v: text %q does not contain %q", c.tool, c.args, text, c.want)
		}
	}
	if n := runs(); n != 0 {
		t.Fatalf("invalid input started %d CLI process(es), want 0", n)
	}

	callOK(t, cs, "check_drug_recalls", map[string]any{"drug": "aspirin", "limit": 1})
	if n := runs(); n != 1 {
		t.Fatalf("control: a valid call started %d CLI process(es), want 1", n)
	}
}

// T4: the CLI's no-hit shape is a result, not an error.
func TestMCPEmptyShapeIsNoRecords(t *testing.T) {
	useMCPHelper(t, "empty")
	cs := connectMCP(t)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"check_drug_recalls", map[string]any{"drug": "aspirin"}},
		{"get_recall", map[string]any{"recall_number": "D-9999-2026"}},
	} {
		res, _ := callOK(t, cs, c.tool, c.args)
		if res.Status != "none" || res.Total != 0 || res.Returned != 0 || res.CLIReturned != 0 || res.Truncated {
			t.Errorf("%s: status=%q total=%d returned=%d cli_returned=%d truncated=%v, want none 0 0 0 false",
				c.tool, res.Status, res.Total, res.Returned, res.CLIReturned, res.Truncated)
		}
		want := "ℹ️ NO RECORDS — openFDA has no matching recall record for this search. " + mcpWantAlways
		if res.Notice != want {
			t.Errorf("%s: notice = %q, want %q", c.tool, res.Notice, want)
		}
		if res.Results == nil {
			t.Errorf("%s: results is null, want []", c.tool)
		}
	}
}

// T5: more matches than rows, nothing cut.
func TestMCPPartialList(t *testing.T) {
	useMCPHits(t, 30, 300, 69)
	cs := connectMCP(t)
	res, _ := callOK(t, cs, "check_drug_recalls", map[string]any{"drug": "ibuprofen"})
	if res.Status != "partial" || res.Returned != 30 || res.Total != 69 || res.CLIReturned != 30 || res.Requested != 100 || res.Truncated {
		t.Errorf("status=%q returned=%d total=%d cli_returned=%d requested=%d truncated=%v, want partial 30 69 30 100 false",
			res.Status, res.Returned, res.Total, res.CLIReturned, res.Requested, res.Truncated)
	}
	wantStart := "ℹ️ PARTIAL LIST — 30 of 69 matching recalls shown (limit 100)."
	if !strings.HasPrefix(res.Notice, wantStart) {
		t.Errorf("notice %q does not start with %q", res.Notice, wantStart)
	}
	for _, want := range []string{"the other 39 recalls", "cannot page", mcpWantAlways} {
		if !strings.Contains(res.Notice, want) {
			t.Errorf("notice %q does not contain %q", res.Notice, want)
		}
	}
	if !strings.HasSuffix(res.Notice, " "+mcpWantAlways) {
		t.Errorf("notice %q does not end with the always-sentence", res.Notice)
	}
}

// T6: a result over the byte budget loses rows from the end and says so.
func TestMCPResultsCutToTheByteBudget(t *testing.T) {
	if mcpResultBudget != 80000 {
		t.Fatalf("mcpResultBudget = %d, want 80000", mcpResultBudget)
	}
	useMCPHits(t, 100, 2000, 150)
	cs := connectMCP(t)
	text, isErr := callTool(t, cs, "search_firm_recalls", map[string]any{"firm": "Pfizer"})
	if isErr {
		t.Fatalf("isError, text %.300q", text)
	}
	if len(text) > 80000 {
		t.Errorf("result is %d bytes, above the 80000-byte budget", len(text))
	}
	if !json.Valid([]byte(text)) {
		t.Fatalf("result is not valid JSON")
	}
	var res mcpResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatal(err)
	}
	k := res.Returned
	if res.Status != "cut" || !res.Truncated || k >= 100 || k < 1 || k != len(res.Results) {
		t.Fatalf("status=%q truncated=%v returned=%d rows=%d, want cut, true, 1..99", res.Status, res.Truncated, k, len(res.Results))
	}
	if res.Total != 150 || res.CLIReturned != 100 || res.Requested != 100 {
		t.Errorf("total=%d cli_returned=%d requested=%d, want 150 100 100", res.Total, res.CLIReturned, res.Requested)
	}
	// The rows kept are the FIRST k rows, in order.
	for i, raw := range res.Results {
		var row struct {
			RecallNumber string `json:"recall_number"`
		}
		_ = json.Unmarshal(raw, &row)
		if want := fmt.Sprintf("D-%04d-2026", i); row.RecallNumber != want {
			t.Fatalf("row %d is %q, want %q", i, row.RecallNumber, want)
		}
	}
	// One more row would not have fitted.
	if len(text)+2001 <= 80000 {
		t.Errorf("result is %d bytes: another 2000-byte row would still fit, so too many rows were cut", len(text))
	}
	wantStart := fmt.Sprintf("⚠️ RESULTS CUT — LIST INCOMPLETE ⚠️ Only %d of 150 matching recalls are shown.", k)
	if !strings.HasPrefix(res.Notice, wantStart) {
		t.Errorf("notice %q does not start with %q", res.Notice, wantStart)
	}
	for _, want := range []string{
		"The search returned 100 rows (100 were requested)",
		fmt.Sprintf("the last %d rows were removed", 100-k),
		fmt.Sprintf("%d matching recalls are missing", 150-k),
		"80000-byte size limit",
		mcpWantAlways,
	} {
		if !strings.Contains(res.Notice, want) {
			t.Errorf("notice %q does not contain %q", res.Notice, want)
		}
	}
	if !strings.Contains(text, "⚠️") || strings.Contains(text, "\\u26a0") || strings.Contains(text, "\\u2014") {
		t.Errorf("the emoji or the dash is escaped instead of sent as UTF-8: %.200q", text)
	}
}

// T7: every match shown.
func TestMCPCompleteList(t *testing.T) {
	useMCPHits(t, 12, 300, 12)
	cs := connectMCP(t)
	res, _ := callOK(t, cs, "recent_recalls", map[string]any{"days": 7})
	if res.Status != "complete" || res.Returned != 12 || res.Total != 12 || res.Truncated {
		t.Errorf("status=%q returned=%d total=%d truncated=%v, want complete 12 12 false", res.Status, res.Returned, res.Total, res.Truncated)
	}
	want := "✅ COMPLETE — all 12 matching recalls are shown. " + mcpWantAlways
	if res.Notice != want {
		t.Errorf("notice = %q, want %q", res.Notice, want)
	}
}

// T8: "notice" is the first key the model reads, in every status.
func TestMCPNoticeIsTheFirstKey(t *testing.T) {
	for _, mode := range []string{"empty", "hits", "echo-args"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "hits" {
				useMCPHits(t, 5, 300, 9)
			} else {
				useMCPHelper(t, mode)
			}
			cs := connectMCP(t)
			text, isErr := callTool(t, cs, "check_drug_recalls", map[string]any{"drug": "aspirin"})
			if isErr {
				t.Fatalf("isError, text %q", text)
			}
			if !strings.HasPrefix(text, `{"notice":`) {
				t.Errorf("result does not start with {\"notice\": %.120q", text)
			}
			if strings.Contains(text, "\n") {
				t.Errorf("result is not compact JSON: %.120q", text)
			}
		})
	}
}

// T9: broken CLI output and CLI failures are tool errors that never carry
// the CLI's stderr.
func TestMCPCLIFailuresAreToolErrors(t *testing.T) {
	t.Run("not JSON", func(t *testing.T) {
		useMCPHelper(t, "not-json")
		cs := connectMCP(t)
		text, isErr := callTool(t, cs, "check_drug_recalls", map[string]any{"drug": "aspirin"})
		if !isErr || !strings.Contains(text, "unexpected CLI output") {
			t.Errorf("isError=%v text=%q, want an \"unexpected CLI output\" error", isErr, text)
		}
		if strings.Contains(text, "warn:") {
			t.Errorf("the CLI output reached the client: %q", text)
		}
	})
	t.Run("exit 1 with stderr", func(t *testing.T) {
		useMCPHelper(t, "fail")
		cs := connectMCP(t)
		text, isErr := callTool(t, cs, "search_firm_recalls", map[string]any{"firm": "Pfizer"})
		if !isErr {
			t.Errorf("isError is false, text %q", text)
		}
		if strings.Contains(text, "SECRET-STDERR") {
			t.Errorf("CLI stderr reached the client: %q", text)
		}
	})
	t.Run("JSON in neither shape", func(t *testing.T) {
		// Rows without meta.results.total is not a shape the tools know.
		useMCPHelper(t, "odd-json")
		cs := connectMCP(t)
		text, isErr := callTool(t, cs, "check_drug_recalls", map[string]any{"drug": "aspirin"})
		if !isErr || !strings.Contains(text, "unexpected CLI output") {
			t.Errorf("isError=%v text=%q", isErr, text)
		}
	})
}

// The descriptions carry the measured limits Claude must know.
func TestMCPToolDescriptions(t *testing.T) {
	cs := connectMCP(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		var want []string
		switch tool.Name {
		case "check_drug_recalls":
			want = []string{"product description", "does NOT contain", "before the limit", "default 100", "max 100", "total", "cannot page", "notice", "⚠️ RESULTS CUT", "ℹ️ PARTIAL LIST", "incomplete"}
		case "search_firm_recalls", "recent_recalls":
			want = []string{"default 100", "max 100", "total", "cannot page", "notice", "⚠️ RESULTS CUT", "ℹ️ PARTIAL LIST", "incomplete"}
		case "get_recall":
			want = []string{"notice"}
		}
		for _, w := range want {
			if !strings.Contains(tool.Description, w) {
				t.Errorf("%s description does not contain %q: %q", tool.Name, w, tool.Description)
			}
		}
	}
}

// The directory refuses texts that tell Claude how to behave: instructions,
// descriptions, notices and errors state facts only.
func TestMCPTextsStateFactsOnly(t *testing.T) {
	texts := []string{mcpInstructions, mcpCheckDescription, mcpFirmDescription, mcpRecentDescription,
		mcpRecallDescription, mcpAlwaysSentence, errMCPBusy.Error(), errMCPCLIFailed.Error(), errMCPUnexpected.Error()}
	for _, env := range []mcpEnvelope{
		{Total: 150, Returned: 90, CLIReturned: 100, Requested: 100, Truncated: true},
		{Total: 69, Returned: 30, CLIReturned: 30, Requested: 100},
		{Total: 12, Returned: 12, CLIReturned: 12, Requested: 100},
		{},
	} {
		_, notice := mcpNotice(env)
		texts = append(texts, notice)
	}
	banned := []string{"tell the user", "must be told", "follow it", "read the", "read it", "read product",
		"ask again", "narrow the", "try again", "do not "}
	for _, text := range texts {
		for _, b := range banned {
			if strings.Contains(strings.ToLower(text), b) {
				t.Errorf("text tells the model what to do (%q): %q", b, text)
			}
		}
	}
}

// T11: a browser POST from another origin is refused before the SDK.
func TestMCPCrossOriginPostIsRefused(t *testing.T) {
	ts := httptest.NewServer(newMux())
	defer ts.Close()

	for name, set := range map[string]func(*http.Request){
		"foreign Origin":            func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"Sec-Fetch-Site cross-site": func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
	} {
		t.Run(name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			set(req)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("status %d, want 403", resp.StatusCode)
			}
		})
	}

	t.Run("GET is 405 because the server is stateless", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/mcp")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("status %d, want 405", resp.StatusCode)
		}
	})

	t.Run("body over maxBodyBytes is 413", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", maxBodyBytes) + `"}}`
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("status %d, want 413", resp.StatusCode)
		}
	})
}
