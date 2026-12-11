# Recallis

Search FDA drug recalls and enforcement reports by drug, firm, date window or
recall number. Part of the Pubvera suite; live at `https://recallis.pubvera.com`.

Data source: the openFDA drug enforcement API, queried through the
`drug-enforcement-pp-cli` command-line tool. No API key is needed; an optional
one raises the openFDA rate limit (see `OPENFDA_API_KEY` below).

## How it works

- `main.go` is a small Go HTTP server. Each API request runs the CLI as a child
  process and returns its JSON output.
- `index.html` is the whole frontend: search modals, result tables, row badges
  and all four exports (BibTeX, Excel, CSV, JSON). Exports are built in the
  browser; the server only serves data. A change to an export is an
  `index.html` change and needs a new image to go live.
- The CLI is built from source in the Docker build, from the upstream
  `printing-press-library` repository at a pinned commit
  (`ARG PP_LIBRARY_COMMIT` in the `Dockerfile`).

## API

All four search endpoints take a JSON request body (max 64 KiB).

| Endpoint | Body fields | Defaults and limits |
|---|---|---|
| `/api/check` | `drug` (required), `class` (optional), `limit` (optional) | `limit` default 200, max 200 |
| `/api/firm` | `firm` (required), `limit` | `limit` default 15, max 200 |
| `/api/recent` | `days`, `limit` | `days` default 30, max 365; `limit` default 15, max 200 |
| `/api/reference` | `recall_number` (required) | — |

A value above its maximum returns `400`; it is not clamped. A `limit` of `0`,
a negative value or a missing field uses the default.

Other routes:

| Route | Purpose |
|---|---|
| `/healthz` | Liveness: the server process answers |
| `/readyz` | Readiness: `200 ready` when the CLI binary exists, is a regular file and is executable; otherwise `503` |
| `/` | Serves `index.html` and `/config.json` |
| `/mcp` | MCP endpoint for Claude (see below) |

## MCP endpoint (Claude)

`https://recallis.pubvera.com/mcp` offers the recall searches as MCP tools, so
Claude (web, desktop and the mobile apps) can call them as a custom connector.
The code is in `mcp.go`; the protocol is handled by the official Go SDK,
`github.com/modelcontextprotocol/go-sdk`.

| Tool | Same CLI command as | Input |
| --- | --- | --- |
| `check_drug_recalls` | `/api/check` | `drug` (required), `class` `I`/`II`/`III`, `limit` |
| `search_firm_recalls` | `/api/firm` | `firm` (required), `limit` |
| `recent_recalls` | `/api/recent` | `days` 1–365 (default 30), `limit` |
| `get_recall` | `/api/reference` | `recall_number` (required) |

All four are read-only (`readOnlyHint: true`, `destructiveHint: false`). They
validate input with the same functions as the `/api` handlers (`textArg`,
`classArg`, `ceilingErr`), and an invalid request comes back as a tool error
(`isError: true`) before any CLI process starts. The tools use the server's
openFDA key (`OPENFDA_API_KEY`) like the page does; the client never sees it.

Limits, different from the page:

- `limit` is 1 to 100, default **100**; anything else is a tool error. The
  three list tools send `--select` with 11 record fields, so 100 rows stay
  small (largest measured: firm Pfizer, 66,013 bytes). `get_recall` returns
  the whole record.
- One tool result is at most **80,000 bytes** (`mcpResultBudget`). Rows over
  it are removed from the end, never cut in half.
- **No paging.** The CLI has no offset, so rows past the limit cannot be
  reached; the answer is a narrower search (class, fewer days, a more specific
  name).
- MCP calls take one of **2** MCP slots (`mcpCLISlots`) before one of the
  shared CLI slots, so the web page always keeps at least two for itself.
- Request body 64 KiB (`413` above it); a POST a browser marks as cross-site is
  refused with `403`. Transport: Streamable HTTP, stateless (`GET` answers
  `405`), plain JSON responses.

Every result is one compact JSON text whose first key is `notice`, followed by
`status`, `total` (all matches), `returned`, `cli_returned`, `requested`,
`truncated`, `last_updated` and `results`. The notice starts with one marker:

| `status` | Notice starts with | Meaning |
| --- | --- | --- |
| `cut` | `⚠️ RESULTS CUT — LIST INCOMPLETE ⚠️` | Rows were removed to fit 80,000 bytes; Claude is told to say so at the top of its answer |
| `partial` | `ℹ️ PARTIAL LIST` | More recalls match than the limit returned; they cannot be paged to |
| `complete` | `✅ COMPLETE` | Every matching recall is in the result |
| `none` | `ℹ️ NO RECORDS` | openFDA has no matching record (not an error) |

Every notice ends with: "openFDA enforcement data, not medical advice. No
matching record does not mean a drug is safe."

### Access control

`/mcp` has no sign-in: Claude connects from Anthropic's servers, not from the
user's browser, so the page's Supabase session cannot reach it. **Caddy must
admit `/mcp` only from Anthropic's published egress range, `160.79.104.0/21`**,
read from the client IP Cloudflare reports and trusted only from Cloudflare's
own ranges (`trusted_proxies`), the same gate as pubvera-grantvera. `/mcp` must
not sit behind the `forward_auth` that protects `/api/*`. Remaining exposure,
accepted on purpose: anyone using Claude who knows the URL can call the tools;
they only read public openFDA data.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8094` | Listen port. The Go process binds `0.0.0.0` inside the container; the host publishes it on `127.0.0.1:8094` only |
| `CLI_BIN` | `./drug-enforcement-pp-cli` | Path to the CLI binary (`/app/drug-enforcement-pp-cli` in the image) |
| `CLI_MAX_CONCURRENT` | `4` | Max CLI child processes at once; `0` or negative disables the bound (logged) |
| `OPENFDA_API_KEY` | — | Optional openFDA API key (see below); never logged |
| `SUPABASE_URL` | — | Enables Google sign-in when set together with the key below |
| `SUPABASE_PUBLISHABLE_KEY` | — | Supabase publishable key (not the secret key) |

Without both Supabase variables the page runs unauthenticated and Supabase is
never loaded.

### openFDA API key (optional)

Set `OPENFDA_API_KEY` to send an openFDA key with every request. Get a free key
at <https://open.fda.gov/apis/authentication/>. Unset or empty, the app behaves
as it does without a key.

- The key is an environment variable only. Never commit it, put it in the
  `Dockerfile`, or pass it on a command line.
- At startup the server writes a temporary config file (mode `0600`, in a
  private directory) and points the CLI at it with `DRUG_ENFORCEMENT_CONFIG`.
  The file is removed on shutdown.
- The startup log says `openfda key: set` or `openfda key: unset`, never the
  value. The key and its base64 form are redacted from CLI stderr in logs and
  errors.

## Timeouts

| Setting | Value |
|---|---|
| CLI run | 120 s |
| Read header | 10 s |
| Read | 30 s |
| Write | 150 s (CLI run + 30 s, so the server never cuts off a running CLI) |
| Idle | 120 s |

## Local development

```bash
go build ./... && go vet ./... && go test ./...
```

To run the server locally, build the CLI from `printing-press-library` at the
commit pinned in the `Dockerfile`, then:

```bash
CLI_BIN=<path-to-cli> PORT=8094 go run .
```

## Deploy

- CI (`.github/workflows/deploy.yml`) runs on pull requests and on `main`:
  build, vet, gofmt, race tests, govulncheck, and a Docker build.
- Pull requests only build; pushes to `main` publish the image to GHCR.
- On the server, Watchtower pulls the new image automatically.
- The Go process binds `0.0.0.0` inside the container; the host publishes it
  on `127.0.0.1:8094` only (measured on the server 2026-11-10). Caddy
  terminates HTTPS in front of it.

Verify a deploy on the server:

```bash
docker inspect recallis --format '{{index .Config.Labels "org.opencontainers.image.revision"}}'
```

The output must equal the local `git rev-parse HEAD`.
