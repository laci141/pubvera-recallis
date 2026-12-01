package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The /mcp endpoint lets Claude (claude.ai, the desktop app, the mobile apps)
// call the recall searches the web page offers, as MCP tools. Same design as
// pubvera-grantvera's mcp.go.
//
// It is a thin adapter, on purpose. The tools validate their input with the
// same pure functions the /api handlers use (textArg, classArg, ceilingErr)
// and build the CLI argv with the same builders (checkCLIArgs, firmCLIArgs,
// recentCLIArgs, referenceCLIArgs), and every CLI run goes through runCLI: the
// same timeout, 4 MiB stdout cap, stderr redaction and log line.
//
// The protocol is left to the official Go SDK
// (github.com/modelcontextprotocol/go-sdk), which tracks the MCP specification.
//
// Transport choices, all set in newMCPHandler:
//
//   - Stateless: no Mcp-Session-Id, no per-client state kept in memory. One
//     POST is one complete call, so a restart or a deploy loses nothing, and
//     GET/DELETE answer 405.
//   - JSONResponse: answers are application/json, not an event stream. Every
//     tool returns one result and never streams progress.
//   - MaxRequestBodyBytes: the same 64 KiB ceiling as the /api endpoints.
//
// Access control is NOT in this file: Caddy admits /mcp only from Anthropic's
// published egress range (README.md). What this file adds: its own, smaller
// share of the CLI slots (mcpCLISlots), a byte budget per result
// (mcpResultBudget), and cross-origin protection against browser requests.

// mcpCLISlots is how many MCP tool calls may run the CLI at once. The CLI
// slots (semaphore.go, four by default) are shared with the web page, and /mcp
// has no sign-in. Two is half the default, so a burst of MCP calls can slow
// the page but never take every slot from it. A judgement, not a measurement,
// like cliSlotWait.
const mcpCLISlots = 2

var mcpSem = newCLISemaphore(mcpCLISlots)

// MCP row limits. The page allows 200 rows, but at 100 rows the largest
// measured compact result (firm Pfizer, the 11 mcpSelectFields) was 66013
// bytes, under mcpResultBudget; 200 rows of recent --days 365 came to 116560
// bytes, over it. 0 or absent means the default.
const (
	mcpDefaultLimit = 100
	mcpMaxLimit     = 100
)

// mcpResultBudget caps the bytes of one tool result: the whole marshalled
// envelope, notice included. Rows past it are dropped from the end and the
// notice says so (status "cut"); a result is never cut inside a row.
const mcpResultBudget = 80000

// mcpSelectFields are the record fields the list tools ask the CLI for
// (--select). Measured: 200 ibuprofen rows went from 148965 to 45577 bytes,
// and meta is kept. get_recall asks for the whole record (one row, 1629 bytes
// measured).
const mcpSelectFields = "recall_number,classification,status,product_description,reason_for_recall,recalling_firm,product_quantity,distribution_pattern,recall_initiation_date,report_date,termination_date"

// mcpAlwaysSentence ends every notice.
const mcpAlwaysSentence = "openFDA enforcement data, not medical advice. No matching record does not mean a drug is safe."

// mcpInstructions is sent to the client at initialize.
const mcpInstructions = "Recallis searches FDA drug recall (enforcement) records in openFDA. " +
	"Every tool result starts with a notice field: read it first and follow it. " +
	"\"⚠️ RESULTS CUT\" or \"ℹ️ PARTIAL LIST\" means the list is incomplete and the user must be told. " +
	"No matching record does not mean a drug is safe; this is not medical advice."

// mcpListRules is the part every list tool description shares.
const mcpListRules = "limit: default 100, max 100. " +
	"total counts all matching recalls, not only the rows returned. " +
	"This endpoint cannot page: rows beyond the limit cannot be fetched; narrow the search instead. " +
	"Read the \"notice\" field first: \"⚠️ RESULTS CUT\" or \"ℹ️ PARTIAL LIST\" means the list is incomplete and the user must be told."

const (
	mcpCheckDescription = "Search FDA drug recall (enforcement) records in openFDA by drug name. " +
		"The search matches text in the product description, so a row can mention the drug only to say a product does NOT contain it; " +
		"read product_description before counting a row as a recall of that drug. " +
		"Optional class filter I, II or III; openFDA applies it before the limit. " + mcpListRules
	mcpFirmDescription   = "Search FDA drug recall (enforcement) records in openFDA by the name of the recalling firm. " + mcpListRules
	mcpRecentDescription = "List recent FDA drug recall (enforcement) records in openFDA, within a window of days (1 to 365, default 30). " +
		mcpListRules
	mcpRecallDescription = "Get the full openFDA enforcement record for one recall number, as given in recall_number by the other tools. " +
		"Read the \"notice\" field first; status none means openFDA has no record with that number."
)

// Tool inputs. The jsonschema tags become the field descriptions Claude
// reads. A field without omitempty is required in the generated schema, so
// only the first field of each tool is required, and none of recent_recalls.

type mcpCheckInput struct {
	Drug  string `json:"drug" jsonschema:"drug name to search for in the product description, for example ibuprofen"`
	Class string `json:"class,omitempty" jsonschema:"recall class: I, II or III; empty means any class"`
	Limit int    `json:"limit,omitempty" jsonschema:"rows to return, 1 to 100, default 100"`
}

type mcpFirmInput struct {
	Firm  string `json:"firm" jsonschema:"recalling firm name, for example Pfizer"`
	Limit int    `json:"limit,omitempty" jsonschema:"rows to return, 1 to 100, default 100"`
}

type mcpRecentInput struct {
	Days  int `json:"days,omitempty" jsonschema:"window in days, 1 to 365, default 30"`
	Limit int `json:"limit,omitempty" jsonschema:"rows to return, 1 to 100, default 100"`
}

type mcpRecallInput struct {
	RecallNumber string `json:"recall_number" jsonschema:"recall number exactly as openFDA gives it in recall_number"`
}

// readOnlyTool marks a tool as reading only. OpenWorldHint is true: the tools
// reach openFDA. DestructiveHint is set to false explicitly, because MCP reads
// a missing destructiveHint as true.
func readOnlyTool(name, title, description string) *mcp.Tool {
	openWorld, destructive := true, false
	return &mcp.Tool{
		Name:        name,
		Title:       title,
		Description: description,
		Annotations: &mcp.ToolAnnotations{
			Title:           title,
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			DestructiveHint: &destructive,
			OpenWorldHint:   &openWorld,
		},
	}
}

// newMCPServer builds the MCP server with its four tools. One server serves
// every request: the handler is stateless and the tools keep no state.
func newMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:       "recallis",
		Title:      "Recallis",
		Version:    version,
		WebsiteURL: "https://recallis.pubvera.com",
	}, &mcp.ServerOptions{Instructions: mcpInstructions})

	mcp.AddTool(s, readOnlyTool("check_drug_recalls", "Search drug recalls by drug", mcpCheckDescription), mcpCheck)
	mcp.AddTool(s, readOnlyTool("search_firm_recalls", "Search drug recalls by firm", mcpFirmDescription), mcpFirm)
	mcp.AddTool(s, readOnlyTool("recent_recalls", "List recent drug recalls", mcpRecentDescription), mcpRecent)
	mcp.AddTool(s, readOnlyTool("get_recall", "Get one drug recall", mcpRecallDescription), mcpRecall)
	return s
}

// newMCPHandler returns the HTTP handler for /mcp.
//
// The cross-origin wrapper refuses POSTs that a browser marks as coming from
// another site (Sec-Fetch-Site / Origin), so a web page cannot use a visitor's
// browser to call /mcp. Server-to-server calls, which is what Claude makes,
// carry neither header and pass.
func newMCPHandler() http.Handler {
	s := newMCPServer()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          maxBodyBytes,
		PropagateRequestCancellation: true,
	})
	return http.NewCrossOriginProtection().Handler(h)
}

// mcpLimitArg turns the limit a tool was given into the --limit it sends.
func mcpLimitArg(limit int) (int, error) {
	if limit == 0 {
		return mcpDefaultLimit, nil
	}
	if limit < 0 || ceilingErr("limit", limit, mcpMaxLimit) != nil {
		return 0, fmt.Errorf("limit must be between 1 and %d", mcpMaxLimit)
	}
	return limit, nil
}

// mcpDaysArg turns the days recent_recalls was given into the --days it sends.
func mcpDaysArg(days int) (int, error) {
	if days == 0 {
		return defaultRecentDays, nil
	}
	if days < 0 || ceilingErr("days", days, maxRecentDays) != nil {
		return 0, fmt.Errorf("days must be between 1 and %d", maxRecentDays)
	}
	return days, nil
}

// withSelect adds the --select the list tools send.
func withSelect(args []string) []string {
	return append(args, "--select", mcpSelectFields)
}

func mcpCheck(ctx context.Context, _ *mcp.CallToolRequest, in mcpCheckInput) (*mcp.CallToolResult, any, error) {
	drug, err := textArg("drug", in.Drug)
	if err != nil {
		return nil, nil, err
	}
	class, err := classArg(in.Class)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg(in.Limit)
	if err != nil {
		return nil, nil, err
	}
	return mcpRunCLI(ctx, withSelect(checkCLIArgs(drug, class, limit)), limit)
}

func mcpFirm(ctx context.Context, _ *mcp.CallToolRequest, in mcpFirmInput) (*mcp.CallToolResult, any, error) {
	firm, err := textArg("firm", in.Firm)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg(in.Limit)
	if err != nil {
		return nil, nil, err
	}
	return mcpRunCLI(ctx, withSelect(firmCLIArgs(firm, limit)), limit)
}

func mcpRecent(ctx context.Context, _ *mcp.CallToolRequest, in mcpRecentInput) (*mcp.CallToolResult, any, error) {
	days, err := mcpDaysArg(in.Days)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg(in.Limit)
	if err != nil {
		return nil, nil, err
	}
	return mcpRunCLI(ctx, withSelect(recentCLIArgs(days, limit)), limit)
}

// mcpRecall asks for one record (the CLI's reference command sends limit 1 to
// openFDA), so requested is 1.
func mcpRecall(ctx context.Context, _ *mcp.CallToolRequest, in mcpRecallInput) (*mcp.CallToolResult, any, error) {
	num, err := textArg("recall_number", in.RecallNumber)
	if err != nil {
		return nil, nil, err
	}
	return mcpRunCLI(ctx, referenceCLIArgs(num), 1)
}

// Tool error messages. runCLI's own errors are not passed on: they are written
// for the log.
var (
	errMCPBusy       = errors.New("server busy, retry shortly")
	errMCPCLIFailed  = errors.New("recall search failed, try again later")
	errMCPUnexpected = errors.New("unexpected CLI output")
)

// mcpRunCLI runs the CLI and returns its rows in the envelope as one compact
// JSON text. A returned error becomes a tool result with isError set (the SDK
// does this for typed handlers), so Claude sees the message.
func mcpRunCLI(ctx context.Context, args []string, requested int) (*mcp.CallToolResult, any, error) {
	// MCP calls first take one of their own, fewer slots, and only then one of
	// the shared CLI slots in runCLI. However many MCP calls arrive at once,
	// the web page keeps at least defaultCLISlots - mcpCLISlots slots.
	if err := mcpSem.acquire(ctx); err != nil {
		log.Printf("mcp: busy cmd=%s err=%v", cliCmdLabel(args), err)
		return nil, nil, mcpCLIError(err)
	}
	defer mcpSem.release()

	out, err := runCLI(ctx, args...)
	if err != nil {
		log.Printf("mcp: fail cmd=%s err=%v", cliCmdLabel(args), err)
		return nil, nil, mcpCLIError(err)
	}
	text, err := mcpEnvelopeText(out, requested)
	if err != nil {
		log.Printf("mcp: fail cmd=%s err=%v bytes=%d", cliCmdLabel(args), err, len(out))
		return nil, nil, errMCPUnexpected
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}, nil, nil
}

// mcpCLIError is the short message a tool error carries for a failed run.
func mcpCLIError(err error) error {
	switch {
	case errors.Is(err, errCLIBusy):
		return errMCPBusy
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return errMCPCLIFailed
	}
}

// mcpEnvelope is what every successful tool call returns. The field order is
// the JSON key order, so "notice" is the first thing the model reads.
type mcpEnvelope struct {
	Notice      string            `json:"notice"`
	Status      string            `json:"status"`
	Total       int               `json:"total"`
	Returned    int               `json:"returned"`
	CLIReturned int               `json:"cli_returned"`
	Requested   int               `json:"requested"`
	Truncated   bool              `json:"truncated"`
	LastUpdated string            `json:"last_updated,omitempty"`
	Results     []json.RawMessage `json:"results"`
}

// mcpCLIDoc is the part of the CLI's JSON the envelope is built from. It
// prints one of two shapes with --json:
//
//   - hit: {"meta":{"last_updated":...,"results":{"total":T,...}},"results":[...]}
//   - no hit (exit 0): {"records":[],"total":0,"message":...,"disclaimer":...}
type mcpCLIDoc struct {
	Meta *struct {
		LastUpdated string `json:"last_updated"`
		Results     struct {
			Total *int `json:"total"`
		} `json:"results"`
	} `json:"meta"`
	Results *[]json.RawMessage `json:"results"`
	Records *[]json.RawMessage `json:"records"`
	Total   *int               `json:"total"`
}

// mcpEnvelopeText turns the CLI's JSON into the compact envelope text, cut to
// mcpResultBudget. An error means the output is not JSON or in neither shape.
func mcpEnvelopeText(out []byte, requested int) (string, error) {
	var doc mcpCLIDoc
	if err := json.Unmarshal(out, &doc); err != nil {
		return "", fmt.Errorf("not JSON: %v", err)
	}
	env := mcpEnvelope{Requested: requested}
	var rows []json.RawMessage
	switch {
	case doc.Results != nil && doc.Meta != nil && doc.Meta.Results.Total != nil:
		rows, env.Total, env.LastUpdated = *doc.Results, *doc.Meta.Results.Total, doc.Meta.LastUpdated
	case doc.Records != nil && doc.Total != nil:
		rows, env.Total = *doc.Records, *doc.Total
	default:
		return "", errors.New("neither the hit nor the no-hit shape")
	}
	// A total below the rows in hand would make the notice count negative
	// missing recalls; the rows are the floor.
	env.Total = max(env.Total, len(rows))
	env.CLIReturned = len(rows)

	for k := len(rows); ; k-- {
		env.Results = rows[:k]
		env.Returned = k
		env.Truncated = k < len(rows)
		env.Status, env.Notice = mcpNotice(env)
		b, err := mcpMarshal(env)
		if err != nil {
			return "", err
		}
		if len(b) <= mcpResultBudget || k == 0 {
			return string(b), nil
		}
	}
}

// mcpMarshal writes the envelope as compact JSON. The emoji and the dash stay
// UTF-8 characters, and SetEscapeHTML(false) keeps "&", "<" and ">" in product
// descriptions as they are instead of & and friends.
func mcpMarshal(env mcpEnvelope) ([]byte, error) {
	if env.Results == nil {
		env.Results = []json.RawMessage{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(env); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// mcpNotice returns the status and the notice for an envelope whose counts are
// set. Exactly one status applies, checked in this order: cut, partial,
// complete, none. Every number is written out, never a placeholder.
func mcpNotice(env mcpEnvelope) (status, notice string) {
	t, k, r, l := env.Total, env.Returned, env.CLIReturned, env.Requested
	switch {
	case env.Truncated:
		status = "cut"
		notice = "⚠️ RESULTS CUT — LIST INCOMPLETE ⚠️ Only " + strconv.Itoa(k) + " of " + strconv.Itoa(t) +
			" matching recalls are shown. The search returned " + strconv.Itoa(r) + " rows (" + strconv.Itoa(l) +
			" were requested), but that was larger than the " + strconv.Itoa(mcpResultBudget) +
			"-byte size limit, so the last " + strconv.Itoa(r-k) + " rows were removed. " +
			"Tell the user clearly, at the top of your answer, that this list is incomplete and that " +
			strconv.Itoa(t-k) + " matching recalls are missing. " +
			"To see others, ask again with a smaller limit or a narrower search (class, fewer days, a more specific name)."
	case t > k:
		status = "partial"
		notice = "ℹ️ PARTIAL LIST — " + strconv.Itoa(k) + " of " + strconv.Itoa(t) + " matching recalls shown (limit " +
			strconv.Itoa(l) + "). This tool cannot page, so the other " + strconv.Itoa(t-k) +
			" recalls cannot be reached with this search. " +
			"Tell the user that more recalls exist; narrow the search (class, fewer days, a more specific name) to see different ones."
	case t > 0:
		status = "complete"
		notice = "✅ COMPLETE — all " + strconv.Itoa(t) + " matching recalls are shown."
	default:
		status = "none"
		notice = "ℹ️ NO RECORDS — openFDA has no matching recall record for this search."
	}
	return status, notice + " " + mcpAlwaysSentence
}
