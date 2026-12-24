# llm-pico

![llm-pico](./assets/banner.jpg)

A lightweight LLM proxy that exposes an OpenAI-compatible API and routes each
request to a configured upstream provider. No database, no dashboard: the whole
instance is defined by four files.

Release binaries target Linux (386, amd64, arm64), Windows (386, amd64, arm64),
and macOS (amd64, arm64). The 32-bit x86 builds use Go's `386` target.

Routes:

- `POST /v1/chat/completions` (streaming supported)
- `POST /v1/responses` (streaming, function tools, `previous_response_id`;
  stored replies are in-memory and expire)
- `GET /v1/responses/{id}`, `DELETE /v1/responses/{id}`
- `GET /v1/responses/{id}/input_items`, `POST /v1/responses/input_tokens`
- `POST /v1/embeddings`
- `POST /v1/audio/speech` (TTS), `POST /v1/audio/transcriptions` (STT),
  `POST /v1/audio/translations` (STT to English)
- `POST /anthropic/v1/messages` (Anthropic Messages API)
- `GET /v1/models`, `GET /v1/models/{id}` (canonical names only)
- `GET /v1/status` (per-provider health, breaker state, latency)
- `GET /health`

One port serves both API shapes. Point OpenAI clients at
`http://ip:port/v1` and Anthropic clients at `http://ip:port/anthropic`, so the
SDK appends `/v1/messages`. Anthropic clients may send the key as `x-api-key`
instead of a bearer token.

## Config files

Three YAML/dotenv files in the config directory (default `.`):
`keys.env`, `provider.yaml`, `models.yaml`. All are required. Anything invalid
aborts startup with an error naming file and line. A leftover legacy
`aliases.yaml` is rejected with a migration hint.

### `keys.env`

```dotenv
PROXY_KEYS=sk-house-1,sk-house-2        # client bearer keys the proxy accepts
OPENAI_1_KEY=sk-...                     # upstream credentials, PROVIDER[_SLOT]_KEY
```

`PROXY_KEYS` is a comma list. The names of other variables are matched against
the `keys:` references in `provider.yaml`. See `examples/` for a complete set.

### `provider.yaml`

```yaml
providers:
  openai-1:
    adapter: openai             # openai | anthropic | gemini | openai-compat
    base_url: https://api.openai.com/v1   # optional for native adapters; openai-compat requires it
    keys: OPENAI_1_KEY, OPENAI_TEMP3_KEY  # first = primary, rest = rotation pool
  local-whisper:
    adapter: openai-compat
    base_url: http://127.0.0.1:8080/v1
    keys: WHISPER_PROX_1_KEY
    ctx: 8192                   # optional per-slot context override, beats models.yaml ctx
```

`openai-compat` speaks the OpenAI protocol against any compatible endpoint
(relay, vLLM, whisper.cpp).

### `models.yaml`

```yaml
gpt-4o-mini:
  kind: chat            # chat | embeddings | tts | stt
  providers: openai-1   # order = priority, implicit fallback
  ctx: 128000
  rpm: 300
  rpd: 10000
  tpm: 500000
  tpd: 10000000
  media: image, audio   # optional (chat only): allowed input kinds
  thinking: true        # optional (chat only): accepts reasoning_effort
  retries: 2            # optional: retries per slot (overrides the global default of 2)
  attempt-budget: 5     # optional: cap on total upstream attempts across the slot walk
  max-output: 8192      # optional: output cap when the caller sets none
  cache: false          # optional: false disables the proxy's prompt-cache injection (default true)
```

`attempt-budget` and `max-output` also accept underscores (`attempt_budget`,
`max_output`). `retries: 0` means a single try per slot.

A model's `kind` determines which endpoints serve it and which limit fields
apply:

| Field              | Applies to        | Counts |
|--------------------|-------------------|---------------------------------------------------|
| `rpm`              | chat, embeddings, tts, stt | requests per minute                     |
| `rpd`              | chat, embeddings, tts, stt | requests per day                        |
| `tpm` / `tpd`      | chat, embeddings  | tokens (JSON-aware two-band estimate + max_tokens; reconciled to provider-reported usage) |
| `cpm` / `cpd`      | tts               | characters of the request `input` (per minute/day) |
| `daily-audio-sec`  | tts, stt          | audio seconds per day (tts: `len(input)/15` estimate generated; stt: `~32 kB/s` estimate of the upload) |
| `audio-min`        | stt               | audio minutes per day, same estimate as above rounded up |

### Media and reasoning capabilities

Chat models accept every media kind their adapter can translate (`image`,
`audio`, `video`). A `media:` allow-list narrows that per model:
`media: image, audio, video` allows all three, `media: ""` allows none, and
`media: video` allows video without still images. A request carrying a kind the
model does not allow is served by another provider slot that does allow it, or
rejected with 400 before any upstream call when no slot allows it.

`thinking: true` declares that the model accepts the proxy's reasoning
controls (`reasoning_effort` or `thinking_budget`, mapped to Gemini's thinking
budget). It defaults to false because the proxy cannot know a model's
capability.

`GET /v1/models` and `/v1/models/{id}` report `supports_images`,
`supports_audio`, `supports_video` and `supports_thinking` as the union across
that model's provider slots. `supports_tools` and `supports_reasoning` are the
intersection across slots, and a live probe that reports no tool support turns
`supports_tools` off.

### Caller-facing vs upstream names

```yaml
gpt-mini:               # the name callers present (/v1/models, "model" field)
  kind: chat
  model: gpt-4o-mini    # what is sent upstream; omit to send the key itself
  providers: openai-1
```

`/v1/models` lists the caller-facing keys. Every caller-facing name is its own
models.yaml entry — there are no alias chains.

## Semantics

**Context.** A request whose estimated input plus `max_tokens` exceeds a slot's
context budget skips that slot; `ctx` comes from models.yaml, and the
per-slot `ctx` in provider.yaml overrides it. If no slot's budget can hold the
request, the proxy answers 400 with the OpenAI-style
"This model's maximum context length is N tokens" message and nothing reaches
upstream.

**Failover.** Slots are tried in declared priority order. Within a slot, keys
rotate round-robin; failing keys enter cooldown, and a circuit breaker opens if
the slot's upstream keeps failing. An upstream 429, 5xx, or a fully cooled-down
slot moves the request to the next slot. Caller errors (bad request, unknown
field, kind mismatch) stop immediately.

**Quota.** Every window above is enforced per model **and** per provider slot
from one in-memory fixed-window limiter, so exhausting one slot's `rpd` never
drains another slot's allowance. A hit on the proxy's limiter returns 429 with
a `rate_limit_exceeded` body, `Retry-After` (window end), and
`X-RateLimit-*` headers with remaining values. A hit on the upstream itself is
failover, not an error.

**Auth.** Bearer keys are checked against the `PROXY_KEYS` hash set. There is
no admin surface, no per-key configuration, and no telemetry storage. Optional
HMAC-SHA256 request signing is implemented but no file setting enables it yet.

## Run

Download the binary from the [releases page](https://github.com/2kfi/llm-pico/releases)
or build it:

```bash
go build -o llm-pico ./cmd/llm-pico
```

First run needs no setup step at all: a bare or empty config directory gets
a starter configuration written automatically (embedded defaults, a freshly
generated PROXY_KEYS shown on startup, and one placeholder upstream key to
fill in). An explicit `--init <dir>` does the same thing up front and exits
instead of booting; it never overwrites existing files.

```bash
./llm-pico                       # empty config dir: writes starters, boots
# edit ./keys.env: put your OpenAI API key in OPENAI_MAIN_KEY
./llm-pico --init myconfig       # or stage the starter config explicitly
```

A directory holding any config file is never auto-completed: missing files
then abort startup pointing at `--init`, so half a configuration cannot bind
a port on generated defaults.

Flags: `--config-dir` (default `.`), `--init <dir>`, `--host`, `--port`
(default 4000), `--verbose` (debug logs), `--version`.

Interactive configuration manager (providers and multi-key credentials, model discovery and capabilities, and client access keys):

```bash
./llm-pico config --config-dir .
```

It writes `provider.yaml`, `models.yaml`, and `keys.env`. Provider, API-key, configured-model and client-key menus use a dedicated scrollable picker with live type-to-filter search and a viewport that resizes with the terminal. While searching, press `Enter` to leave search; press it again to open the highlighted item. Use `↑`/`↓` to move, `Esc` once to return to the previous screen, and `Ctrl+U` to clear the search. The model catalog includes an explicit custom-ID path for unlisted models. Models marked `[configured]` can be selected again to reopen and update their saved settings; the separate configured-model manager also supports editing and deletion. Model setup keeps the selected upstream ID fixed while allowing a caller-facing alias and operation kind; capabilities are editable checkboxes. The configuration command never starts the HTTP server. Providers may be saved before they have keys or models; the server refuses to start until at least one provider and one model are configured. A running instance picks up saved changes on `SIGHUP` or restart.

Startup validates and loads all files first, then probes each configured model
slot in the background: probe failures are logged, never fatal, and retried with
backoff. `SIGHUP` reloads all config files, swaps the routing table without
touching in-flight requests, and triggers a fresh probe pass; a failed reload
keeps the previous configuration.
On shutdown (SIGINT/SIGTERM) the listener closes and streaming responses drain
before exit.

## Testing

```bash
go test ./... -count=1
go test -race ./...
go test -race -tags=stress ./internal/server -run TestStress -count=1 -timeout 10m
```

The last command is the optional stress run; the first two are the normal gate.
