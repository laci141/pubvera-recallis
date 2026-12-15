package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// cliRunTimeout is the upper bound on a child process run. There was NO limit
// at all before this: a stuck CLI ran until the parent process exited.
const cliRunTimeout = 120 * time.Second

// CLI output limits. Time and concurrency were bounded, bytes were not: both
// streams went into unbounded buffers, and truncating the log line afterwards
// did nothing for the memory already spent.
//
// cliStdoutLimit is measured, not guessed. On 2026-10-14 the largest responses
// the page can ask for came to 105,877 bytes (firm Pfizer --limit 50),
// 105,246 (firm Teva --limit 50), 99,241 (recent --days 365 --limit 50) and
// 55,957 (check ibuprofen); the largest single record was 3,284 bytes. 4 MiB is
// about 11 times the largest response at the 200-row ceiling (365,015 bytes,
// firm Pfizer --limit 200, measured 2026-10-14); 200 rows would need records
// averaging over 20 KB each to reach it. A stdout over the
// limit kills the child and fails the request; it is never served truncated.
//
// cliStderrLimit only bounds what is kept for the log, and the child keeps
// running: every measured run wrote 0 bytes of stderr, and the log shows at
// most 2000 characters of it, which 64 KiB covers several times over.
const (
	cliStdoutLimit = 4 << 20
	cliStderrLimit = 64 << 10
)

// errCLIOutputTooLarge marks a run stopped because its stdout passed
// cliStdoutLimit.
var errCLIOutputTooLarge = fmt.Errorf("CLI output exceeded the %d-byte limit", cliStdoutLimit)

// Server-side timeouts. ReadHeaderTimeout was the only one set, which left the
// request BODY with no deadline at all: a size limit is not a time limit, and a
// client that sends its body one byte per minute holds a handler goroutine for
// as long as it likes. Caddy fronts this app in production and sets no request
// timeout of its own, so this is the only place the limit exists.
//
// WriteTimeout is the one that must not be guessed. It covers the whole
// response, and a CLI run is allowed cliRunTimeout to produce it, so anything
// at or below cliRunTimeout would cut off legitimate slow lookups rather than
// attacks — and only the slowest ones, intermittently, which is far harder to
// diagnose than the exposure being closed. It is derived from cliRunTimeout so
// that a change to the CLI budget carries here instead of silently leaving this
// too short.
const (
	srvReadHeaderTimeout = 10 * time.Second
	// The body is a small JSON object. Thirty seconds is far more than a real
	// client needs and far less than a slow-loris attacker wants.
	srvReadTimeout = 30 * time.Second
	// The full CLI budget plus room to write the response.
	srvWriteTimeout = cliRunTimeout + 30*time.Second
	// Keep-alive connections that go quiet are released rather than held.
	srvIdleTimeout = 120 * time.Second
)

// version is the CalVer build version (YYYY.MM.DD.N). The release workflow
// stamps it with -ldflags "-X main.version=..."; a local or pull request build
// keeps "dev". GET /version reports it and the page footer shows it.
var version = "dev"

func main() {
	if err := runMain(); err != nil {
		log.Fatal(err)
	}
}

// newMux is the one route table. It lives outside main() so a test can send a
// request through the same registration the server uses.
func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/check", handleCheck)
	mux.HandleFunc("/api/firm", handleFirm)
	mux.HandleFunc("/api/recent", handleRecent)
	mux.HandleFunc("/api/reference", handleReference)
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/version", handleVersion)
	mux.HandleFunc("/readyz", handleReadyz)
	mux.HandleFunc("/csp-report", handleCSPReport)
	// MCP tools for Claude (mcp.go): the same CLI searches, read-only.
	mux.Handle("/mcp", newMCPHandler())
	mux.HandleFunc("/", handleRoot)
	return mux
}

// browserConfig is the bootstrap payload /config.json hands to the page so it
// can build its Supabase client. SupabaseAnonKey is the PUBLISHABLE
// (browser-side) key, never the secret one: it is designed to be visible in a
// browser and Row Level Security is what protects the data. It is still never
// logged.
type browserConfig struct {
	SupabaseURL     string `json:"supabase_url"`
	SupabaseAnonKey string `json:"supabase_anon_key"`
}

func handleRoot(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/config.json":
		// Deliberately NOT under /api/: Caddy protects /api/* with forward_auth,
		// and the page needs this config BEFORE it can sign anyone in. Serving it
		// from a protected path would make the requirement circular and force a
		// special-case exception into the Caddy matcher.
		//
		// A missing variable is not an error. An empty pair with status 200 is a
		// valid answer that puts the page into unauthenticated mode, which is what
		// keeps local development and the current deployment working until the
		// environment is set. supabaseConfig (csp_report.go) is also what the
		// index response's connect-src uses, so the two cannot disagree.
		supaURL, supaKey, _ := supabaseConfig()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		// Never cache: a stale key surviving a key rotation would be hard to
		// diagnose from the browser side.
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(browserConfig{SupabaseURL: supaURL, SupabaseAnonKey: supaKey})
	case "/":
		// ReadFile, not ServeFile: ServeFile adds Last-Modified and answers
		// If-Modified-Since with 304, so a browser would keep an old nonce in
		// the page under a new header. A missing index stays a plain 404, as
		// before, without CSP and without no-store.
		data, err := os.ReadFile("index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		// Fail closed: without a fresh nonce there is no page and no policy.
		var nb [16]byte
		if _, err := nonceRandRead(nb[:]); err != nil {
			log.Printf("csp nonce: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		nonce := base64.RawStdEncoding.EncodeToString(nb[:])
		data = bytes.ReplaceAll(data, []byte(nonceMarker), []byte(nonce))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// Never stored, so a deploy is visible on the next load and a cached
		// copy cannot replay one nonce to every visitor.
		w.Header().Set("Cache-Control", "no-store")
		// connect-src PR B: enforced inside the one policy header, with the
		// Supabase origin from the same supabaseConfig that /config.json uses;
		// violations are reported to POST /csp-report (csp_report.go).
		_, _, supaOrigin := supabaseConfig()
		w.Header().Set(cspHeaderName, contentSecurityPolicy(nonce)+cspConnectSrc(supaOrigin))
		w.Header().Set("Reporting-Endpoints", `csp="/csp-report"`)
		_, _ = w.Write(data)
	default:
		http.NotFound(w, r)
	}
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("ok"))
}

// handleVersion returns {"version":"<version>"}. no-store, so the footer never
// shows the version of an image that has since been replaced. This file has no
// JSON error helper (the other handlers use http.Error, which is plain text), so
// the 405 body is encoded here.
func handleVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "only GET"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		Version string `json:"version"`
	}{version})
}

// handleReadyz answers a different question from /healthz. /healthz says the
// process is alive; /readyz says it can do its work. Every API route runs the
// CLI, so a missing or non-executable binary leaves /healthz saying "ok" while
// every request comes back 502. /healthz and the Dockerfile HEALTHCHECK stay as
// they are: a missing binary is not fixed by restarting the container, so
// readiness must not drive restarts.
//
// It checks the path runCLI would run (cliBinary), but never runs it: a probe
// that spawned the CLI would cost a process and hold one of the CLI slots on
// every poll, competing with real requests.
//
// The body never names the path. It is internal detail, and /readyz may be
// reachable from outside; the operator already sees the path in the startup log.
//
// The execute-bit check is skipped on Windows because Windows has no execute
// bits for Go to report. Measured on this machine (go1.27.0 windows/amd64):
// files written with 0644, 0755 and 0600 all stat as 0666, so the check would
// report every binary as not executable.
func handleReadyz(w http.ResponseWriter, r *http.Request) {
	fi, err := os.Stat(cliBinary())
	switch {
	case err != nil:
		http.Error(w, "not ready: cli binary missing", http.StatusServiceUnavailable)
	case !fi.Mode().IsRegular():
		http.Error(w, "not ready: cli binary is not a regular file", http.StatusServiceUnavailable)
	case runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0:
		http.Error(w, "not ready: cli binary is not executable", http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ready"))
	}
}

// openFDAKeyEnv names the variable that holds the openFDA API key. Same name as
// in pubvera-devicera and pubvera-trialvera, so one variable serves every
// Pubvera app that calls openFDA. Unset or empty means keyless, as before.
const openFDAKeyEnv = "OPENFDA_API_KEY"

// openFDAState is what initOpenFDAKey leaves behind: the key (for redaction)
// and the path of the generated CLI config. nil means keyless.
type openFDAState struct {
	key        string
	configPath string
}

var openFDA atomic.Pointer[openFDAState]

// initOpenFDAKey prepares the key for the child CLI and returns a func that
// removes what it created. The CLI has no env var for the key, but its config
// file takes an auth_header that it sends as the Authorization header, and
// openFDA accepts the key as a Basic-auth username. So the key is written to a
// 0600 file in a private (0700, os.MkdirTemp) directory and the CLI is pointed
// at that file with DRUG_ENFORCEMENT_CONFIG. The key is therefore never in
// argv, in any base URL, or in a URL at all.
//
// No base_url line: a config file only overrides the fields it names, and the
// CLI's default is already https://api.fda.gov.
//
// The startup log says set or unset and nothing else: not the value, its
// length or its prefix.
func initOpenFDAKey(key string) (cleanup func(), err error) {
	key = strings.TrimSpace(key)
	if key == "" {
		openFDA.Store(nil)
		log.Print("openfda key: unset")
		return func() {}, nil
	}
	dir, err := os.MkdirTemp("", "recallis-openfda-")
	if err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}
	path := filepath.Join(dir, "config.toml")
	content := "auth_header = \"Basic " + base64.StdEncoding.EncodeToString([]byte(key+":")) + "\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("write config: %w", err)
	}
	openFDA.Store(&openFDAState{key: key, configPath: path})
	log.Print("openfda key: set")
	return func() {
		openFDA.Store(nil)
		os.RemoveAll(dir)
	}, nil
}

// cliEnvNames are the parent variables the child may see. Anything else,
// OPENFDA_API_KEY included, stays in this process.
var cliEnvNames = []string{"PATH", "HOME", "TMPDIR", "TZ", "LANG", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// cliEnvTestPrefixes lets tests pass their stub-control variables through. It
// is empty in production and set only from a _test.go file.
var cliEnvTestPrefixes []string

// cliEnv is the child's environment. It is never nil (nil would make exec
// inherit our whole environment) and never os.Environ(): it holds only the
// names in cliEnvNames and names starting with DRUG_ENFORCEMENT_, copied from
// ours. With a key set, DRUG_ENFORCEMENT_CONFIG=<config path> is appended;
// exec keeps the last of duplicate names, so it overrides an inherited one.
func cliEnv() []string {
	env := []string{}
	for _, kv := range os.Environ() {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			continue
		}
		if cliEnvAllowed(name) {
			env = append(env, kv)
		}
	}
	if st := openFDA.Load(); st != nil {
		env = append(env, "DRUG_ENFORCEMENT_CONFIG="+st.configPath)
	}
	return env
}

func cliEnvAllowed(name string) bool {
	if strings.HasPrefix(name, "DRUG_ENFORCEMENT_") {
		return true
	}
	for _, n := range cliEnvNames {
		if strings.EqualFold(name, n) {
			return true
		}
	}
	for _, p := range cliEnvTestPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// redactKey replaces the key and its encoded forms in text with [REDACTED]. The
// CLI masks the credential in its own errors; this is the second layer, for
// anything it writes that its masking missed. Longest forms go first so a
// shorter one cannot leave a fragment of a longer one behind.
func redactKey(text string) string {
	st := openFDA.Load()
	if st == nil || text == "" {
		return text
	}
	k := st.key
	for _, needle := range []string{
		base64.StdEncoding.EncodeToString([]byte(k + ":")),
		base64.RawStdEncoding.EncodeToString([]byte(k + ":")),
		base64.StdEncoding.EncodeToString([]byte(k)),
		base64.RawStdEncoding.EncodeToString([]byte(k)),
		url.QueryEscape(k),
		url.PathEscape(k),
		k,
	} {
		text = strings.ReplaceAll(text, needle, "[REDACTED]")
	}
	return text
}

func cliBinary() string {
	if b := os.Getenv("CLI_BIN"); b != "" {
		return b
	}
	return "./drug-enforcement-pp-cli"
}

// cliCmdLabel names the subcommand for the log without leaking user input.
// Every caller in this file builds args with a fixed verb first and the user's
// value second (check <drug>, firm <firm>, recent --days N, reference <number>),
// so only the first element is safe to log.
func cliCmdLabel(args []string) string {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "?"
	}
	return args[0]
}

// runCLI runs the child CLI, bounded by both a concurrency slot and a deadline.
//
// The slot is acquired BEFORE the timeout starts. The other order would let a
// request spend most of its 120s budget queueing and then time out with the CLI
// barely started — failing for a reason that has nothing to do with the work.
//
// wait_ms is the only way to tell whether four slots is the right number: queue
// time is invisible in the CLI's own runtime, so without it a saturated
// semaphore and a slow upstream look identical from the outside. A sudden drop
// in bytes is the earliest sign of a quota or API failure — the run still
// succeeds and still looks fast, it just carries less back.
func runCLI(ctx context.Context, args ...string) ([]byte, error) {
	label := cliCmdLabel(args)
	waitStart := time.Now()
	err := cliSem.acquire(ctx)
	waitMS := time.Since(waitStart).Milliseconds()
	if err != nil {
		log.Printf("cli: busy cmd=%s wait_ms=%d err=%v", label, waitMS, err)
		return nil, err
	}
	defer cliSem.release()

	ctx, cancel := context.WithTimeout(ctx, cliRunTimeout)
	defer cancel()
	// A child of the timeout context, so stopping a run for its output size
	// leaves ctx.Err() — and with it the deadline report below — untouched.
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()

	bin := cliBinary()
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Env = cliEnv()
	// stderr is captured separately: cmd.Output() discards it, so a CLI that
	// explains itself on stderr and exits non-zero left only "exit status 1"
	// for the reader. With an openFDA key set, stderr goes through redactKey
	// before it is logged, and it is capped so a chatty CLI cannot flood the log.
	//
	// It does NOT go to the client. What the CLI writes on failure is its own
	// usage text, its version banner and raw upstream messages, none of it
	// bounded. That is operator information: it belongs in the log, not in an
	// HTTP response body.
	//
	// Both buffers are capped while the child writes (see cliStdoutLimit).
	stdout := &cappedBuffer{limit: cliStdoutLimit, onLimit: stopRun}
	stderr := &cappedBuffer{limit: cliStderrLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runStart := time.Now()
	err = cmd.Run()
	elapsed := time.Since(runStart).Milliseconds()
	if stdout.exceeded {
		log.Printf("cli: fail cmd=%s wait_ms=%d elapsed_ms=%d err=stdout over %d bytes, child stopped", label, waitMS, elapsed, cliStdoutLimit)
		return nil, fmt.Errorf("CLI error: %w", errCLIOutputTooLarge)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			log.Printf("cli: fail cmd=%s wait_ms=%d elapsed_ms=%d err=deadline", label, waitMS, elapsed)
			return nil, fmt.Errorf("CLI stopped after %s: %v", cliRunTimeout, ctxErr)
		}
		msg := redactKey(strings.TrimSpace(stderr.String()))
		log.Printf("cli: fail cmd=%s wait_ms=%d elapsed_ms=%d err=%v stderr=%s", label, waitMS, elapsed, err, truncate(msg, 2000))
		return nil, fmt.Errorf("CLI error: %s", redactKey(err.Error()))
	}
	// A successful run can still have written to stderr, and those messages are
	// the ones worth seeing: the CLI prints its rate-limit and server-error
	// retries there while the command goes on to succeed. Logging stderr only on
	// failure discarded exactly the warnings that explain a slow but successful
	// request. Operator information, never sent to the client.
	if w := redactKey(strings.TrimSpace(stderr.String())); w != "" {
		log.Printf("cli: ok cmd=%s wait_ms=%d elapsed_ms=%d bytes=%d stderr=%s", label, waitMS, elapsed, stdout.Len(), truncate(w, 300))
	} else {
		log.Printf("cli: ok cmd=%s wait_ms=%d elapsed_ms=%d bytes=%d", label, waitMS, elapsed, stdout.Len())
	}
	return stdout.Bytes(), nil
}

// cappedBuffer is an io.Writer that keeps at most limit bytes. Past the limit it
// sets exceeded; with onLimit set it calls it once and fails the write, which
// stops exec copying the stream, otherwise it drops the excess and reports
// success, so a chatty child is not disturbed.
//
// The bytes.Buffer is a named field, not embedded: embedding would promote
// ReadFrom, and io.Copy — which exec uses to fill this writer — prefers
// ReadFrom over Write, which would bypass the limit entirely.
type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	onLimit  func()
	exceeded bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	room := b.limit - b.buf.Len()
	if len(p) <= room {
		return b.buf.Write(p)
	}
	b.buf.Write(p[:room])
	if b.onLimit == nil {
		b.exceeded = true
		return len(p), nil
	}
	if !b.exceeded {
		b.exceeded = true
		b.onLimit()
	}
	return room, errCLIOutputTooLarge
}

func (b *cappedBuffer) Len() int       { return b.buf.Len() }
func (b *cappedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *cappedBuffer) String() string { return b.buf.String() }

func writeRaw(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

// maxBodyBytes caps a request body. Every request this API accepts is a few
// short fields; without a cap a client could stream an unbounded body into the
// JSON decoder. Same value and helper as pubvera-grantvera.
const maxBodyBytes = 64 << 10

// maxTextRunes is the longest any free-text field may be, counted in
// characters (runes) after trimming. index.html shows the same number in its
// "N / 500" counters (TEXT_MAX) and sets maxlength="500" on the three boxes.
// textArg is the one place both the /api handlers and the MCP tools pass
// through, so the cap holds for both.
const maxTextRunes = 500

// Ceilings for the numeric fields. The values come from the frontend slider
// maxima in index.html (firmLimit 200, recentDays 365, recentLimit 200): nothing
// the page can send exceeds them, so a larger value is rejected, never clamped.
// The drug search has no slider: the page sends no limit, so the server
// default for check is its ceiling.
const (
	maxFirmLimit   = 200
	maxRecentLimit = 200
	maxRecentDays  = 365
	maxCheckLimit  = 200
)

// decodeJSONRequest is the one input boundary for every handler: it caps the
// body size (413), rejects unknown fields so a typo cannot silently fall back
// to a default, and rejects trailing data after the object (both 400).
func decodeJSONRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return false
	}
	if err := dec.Decode(new(struct{})); err != io.EOF {
		http.Error(w, "invalid JSON: trailing data after the request object", http.StatusBadRequest)
		return false
	}
	return true
}

// textArg trims a free-text field and rejects it when empty or when it starts
// with '-'. The value is passed to the CLI as a positional argument, and the
// CLI's flag parser treats it as one only because it does not start with a
// dash: "--help" or "-json" would otherwise be read as a flag, still spawn a
// process, hold a CLI slot, and come back as a 502. Pure, so the /api handlers
// and the MCP tools (mcp.go) share one rule and one message.
func textArg(name, v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", errors.New("missing " + name)
	}
	if strings.HasPrefix(v, "-") {
		return "", errors.New(name + " must not start with '-'")
	}
	if utf8.RuneCountInString(v) > maxTextRunes {
		return "", fmt.Errorf("%s is too long (max %d characters)", name, maxTextRunes)
	}
	return v, nil
}

// validateTextArg applies textArg to a field in place and answers 400 with its
// message.
func validateTextArg(w http.ResponseWriter, name string, v *string) bool {
	t, err := textArg(name, *v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	*v = t
	return true
}

// ceilingErr reports a numeric field above its ceiling, naming the field. 0 and
// negatives pass: the /api handlers turn them into the default so an empty
// slider (JSON null → 0) keeps working. Pure, shared with mcp.go.
func ceilingErr(name string, v, max int) error {
	if v > max {
		return fmt.Errorf("%s must be at most %d", name, max)
	}
	return nil
}

// checkCeiling rejects a numeric field above its ceiling with a 400 naming the
// field. It runs before defaults are applied.
func checkCeiling(w http.ResponseWriter, name string, v, max int) bool {
	if err := ceilingErr(name, v, max); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// POST /api/check
type checkRequest struct {
	Drug  string `json:"drug"`
	Class string `json:"class,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

// cliClassArg translates the recall class as the PAGE names it into the value
// the CLI accepts. The two sides use different vocabularies: the <select> in
// index.html sends the Roman numerals "I", "II" and "III", while the CLI
// declares `--class int` (1=Class I, 2=Class II, 3=Class III). Passing the page
// value straight through made the CLI exit 2 with
// `invalid argument "I" for "--class" flag`, so every class selection returned
// 502 and only "Any class" ever worked. This function is the one place the two
// vocabularies meet, so it accepts both and nothing else.
//
// The empty string means "any class" and maps to an empty result: the caller
// omits the flag entirely. ok is false for anything that is neither.
func cliClassArg(class string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(class)) {
	case "":
		return "", true
	case "I", "1":
		return "1", true
	case "II", "2":
		return "2", true
	case "III", "3":
		return "3", true
	default:
		return "", false
	}
}

// classArg is cliClassArg with the error message the /api handler and the MCP
// tool both send.
func classArg(class string) (string, error) {
	c, ok := cliClassArg(class)
	if !ok {
		return "", errors.New("class must be one of I, II, III")
	}
	return c, nil
}

// checkCLIArgs builds the CLI argv for a drug search. --limit is always sent:
// the CLI default (25) silently cut results, e.g. 25 of 68 Ibuprofen recalls.
func checkCLIArgs(drug, class string, limit int) []string {
	if limit <= 0 {
		limit = maxCheckLimit
	}
	args := []string{"check", drug}
	if class != "" {
		args = append(args, "--class", class)
	}
	return append(args, "--limit", fmt.Sprintf("%d", limit), "--json")
}

func handleCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "only POST", http.StatusMethodNotAllowed)
		return
	}
	var req checkRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	if !validateTextArg(w, "drug", &req.Drug) {
		return
	}

	class, err := classArg(req.Class)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !checkCeiling(w, "limit", req.Limit, maxCheckLimit) {
		return
	}

	args := checkCLIArgs(req.Drug, class, req.Limit)

	out, err := runCLI(r.Context(), args...)
	if err != nil {
		log.Print(err)
		writeCLIError(w, err)
		return
	}
	writeRaw(w, out)
}

// POST /api/firm
type firmRequest struct {
	Firm  string `json:"firm"`
	Limit int    `json:"limit,omitempty"`
}

func handleFirm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "only POST", http.StatusMethodNotAllowed)
		return
	}
	var req firmRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	if !validateTextArg(w, "firm", &req.Firm) {
		return
	}
	if !checkCeiling(w, "limit", req.Limit, maxFirmLimit) {
		return
	}
	if req.Limit <= 0 {
		req.Limit = 15
	}

	args := firmCLIArgs(req.Firm, req.Limit)

	out, err := runCLI(r.Context(), args...)
	if err != nil {
		log.Print(err)
		writeCLIError(w, err)
		return
	}
	writeRaw(w, out)
}

// firmCLIArgs builds the CLI argv for a firm search. The caller has applied
// its default limit.
func firmCLIArgs(firm string, limit int) []string {
	return []string{"firm", firm, "--limit", fmt.Sprintf("%d", limit), "--json"}
}

// POST /api/recent
type recentRequest struct {
	Days  int `json:"days,omitempty"`
	Limit int `json:"limit,omitempty"`
}

func handleRecent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "only POST", http.StatusMethodNotAllowed)
		return
	}
	var req recentRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	if !checkCeiling(w, "days", req.Days, maxRecentDays) || !checkCeiling(w, "limit", req.Limit, maxRecentLimit) {
		return
	}
	if req.Days <= 0 {
		req.Days = defaultRecentDays
	}
	if req.Limit <= 0 {
		req.Limit = 15
	}

	args := recentCLIArgs(req.Days, req.Limit)

	out, err := runCLI(r.Context(), args...)
	if err != nil {
		log.Print(err)
		writeCLIError(w, err)
		return
	}
	writeRaw(w, out)
}

// defaultRecentDays is the window when the request names none, on /api/recent
// and in the recent_recalls MCP tool.
const defaultRecentDays = 30

// recentCLIArgs builds the CLI argv for the recent-recalls list. The caller has
// applied its defaults.
func recentCLIArgs(days, limit int) []string {
	return []string{"recent", "--days", fmt.Sprintf("%d", days), "--limit", fmt.Sprintf("%d", limit), "--json"}
}

// referenceCLIArgs builds the CLI argv for one recall number.
func referenceCLIArgs(recallNumber string) []string {
	return []string{"reference", recallNumber, "--json"}
}

// POST /api/reference
type referenceRequest struct {
	RecallNumber string `json:"recall_number"`
}

func handleReference(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "only POST", http.StatusMethodNotAllowed)
		return
	}
	var req referenceRequest
	if !decodeJSONRequest(w, r, &req) {
		return
	}
	if !validateTextArg(w, "recall_number", &req.RecallNumber) {
		return
	}

	args := referenceCLIArgs(req.RecallNumber)

	out, err := runCLI(r.Context(), args...)
	if err != nil {
		log.Print(err)
		writeCLIError(w, err)
		return
	}
	writeRaw(w, out)
}

// truncate caps a log line at max runes. Rune-based, not byte-based: a stderr
// message can carry UTF-8, and slicing bytes would split a character and put
// an invalid sequence in the log. Same shape as pubvera-corpova's.
func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
