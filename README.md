# ogen-slog

[![CI](https://github.com/ogen-contrib/ogen-slog/actions/workflows/ci.yml/badge.svg)](https://github.com/ogen-contrib/ogen-slog/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/ogen-contrib/ogen-slog?include_prereleases)](https://github.com/ogen-contrib/ogen-slog/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/ogen-contrib/ogen-slog.svg)](https://pkg.go.dev/github.com/ogen-contrib/ogen-slog)
[![License](https://img.shields.io/github/license/ogen-contrib/ogen-slog)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![ogen](https://img.shields.io/badge/ogen-v1-blue)](https://github.com/ogen-go/ogen)

`ogenslog` is an [ogen](https://github.com/ogen-go/ogen)-native [`log/slog`](https://pkg.go.dev/log/slog) middleware library that resolves OpenAPI operations up front via `FindPath`, pre-enriches per-request context loggers with `request_id`, OpenTelemetry `trace_id`/`span_id`, and `operation` metadata, and defaults to low-cardinality, privacy-safe HTTP access logs.

## Features

- **Two coordinated layers (`Wrap` + `Middleware`):** Resolves `operation.{id, group, route}` before ogen decodes parameters or calls `Handler.NewError`, while emitting **one** unified access log record per request.
- **Privacy-first defaults:** Logs `operation.route` (`/v1/items/{item_id}`) instead of raw URLs, queries, headers, or bodies; sensitive fields are strictly opt-in with automatic header redaction and body size caps.
- **Seamless context logger sharing:** Stores the pre-enriched `*slog.Logger` in context (`ogenslog.GetLogger`), ready for handlers and downstream adapters such as [`pgxslog`](https://github.com/pgx-contrib/pgxslog) via `pgxslog.WithLoggerFromContext`.
- **Logging-only panic coordination:** Works whether external panic recovery (e.g. RFC 9457 Problem handlers) is mounted inside `Wrap` via `ogenslog.RecordPanic` or outside `Wrap`, while respecting `http.ErrAbortHandler`.
- **Minimal runtime dependencies:** Only `github.com/ogen-go/ogen` and `go.opentelemetry.io/otel/trace` (uses Go 1.27's standard library `uuid.NewV7()`).

## Installation

```bash
go get github.com/ogen-contrib/ogen-slog
```

## Usage

### Wrapping an ogen `*Server`

Mount `ogenslog.Middleware()` inside `NewServer` and wrap the generated `*Server` with `ogenslog.Wrap`:

```go
server, err := petstore.NewServer(
    handler,
    petstore.WithMiddleware(ogenslog.Middleware()),
)
if err != nil {
    panic(err)
}

httpHandler := ogenslog.Wrap(
    server,
    ogenslog.IgnoreOperationID("Health_check"),
)
```

For non-`FindPath` handlers such as `WebhookServer.Handler(name)`, OpenAPI documentation endpoints, or standalone probes, use `ogenslog.WrapHandler(next, opts...)`.

### Composing `WrapHandler` with `WithFinder`

When wrapping inner HTTP middlewares (such as `ogen-recover`) around an ogen `*Server`, pass `ogenslog.WithFinder(server)` to `ogenslog.WrapHandler` so `r.Context()` carries `request_id`, `GetLogger`, and `operation.{id, group, route}` inside those inner middlewares while keeping route resolution to a single `FindPath` call:

```go
handler := ogenrecover.Wrap(server, ...)
handler = ogenslog.WrapHandler(handler, ogenslog.WithFinder(server))
handler = ogenotel.WrapHandler(handler, ogenotel.WithFinder(server))
```

`ogenslog.Wrap(server, opts...)` is equivalent to calling `ogenslog.WrapHandler(server, append([]ogenslog.Option{ogenslog.WithFinder(server)}, opts...)...)`.

### Sharing the per-request logger with handlers & `pgxslog`

Inside any operation handler, `Handler.NewError`, or database call, retrieve the pre-enriched `*slog.Logger` (already carrying `request_id`, `tracing`, and `operation`):

```go
// In handlers:
ogenslog.GetLogger(ctx).InfoContext(ctx, "item created")
ogenslog.AddAttrs(ctx, slog.String("tenant_id", tenantID))

// With pgxslog (nests SQL fields under "db" while keeping request_id,
// tracing, and operation at top level):
poolConfig.ConnConfig.Tracer = &tracelog.TraceLog{
    Logger: pgxslog.New(
        pgxslog.WithLoggerFromContext(func(ctx context.Context) *slog.Logger {
            return ogenslog.GetLogger(ctx).WithGroup("db")
        }),
    ),
    LogLevel: tracelog.LogLevelInfo,
}
```

### Panic recovery coordination

`ogenslog` never writes HTTP 500 responses itself so your application retains full control over error formatting (such as RFC 9457 `application/problem+json`):

- **Recovery inside `Wrap`:** Call `ogenslog.RecordPanic(r.Context(), recovered, debug.Stack())` inside your recovery middleware before writing the 500 Problem response. `Wrap` logs the panic once at `ERROR` level with `panic_type`.
- **Recovery outside `Wrap`:** `Wrap` recovers, logs the panic once at `ERROR` level, and re-panics so the outer recovery middleware writes the HTTP response.

Use `ogenslog.WithPanic(true)` and `ogenslog.WithStack(true)` to opt into logging the raw panic value and stack trace.

## Log Schema & Privacy Defaults

| Field / Group | Default | Option |
| --- | --- | --- |
| `request_id` | Enabled (`X-Request-ID` / UUIDv7) | `WithRequestID(bool)`, `WithRequestIDHeader(string)`, `WithRequestIDGenerator(fn)` |
| `tracing.{trace_id, span_id}` | Enabled (when valid OTel span present) | `WithTraceID(bool)`, `WithSpanID(bool)` |
| `operation.{id, group, route}` | Enabled (when matched) | Automatic via `Wrap` / `WithFinder(finder)` / `Middleware` |
| `request.{method, length}` | Enabled | Automatic |
| `response.{status, length, latency}` | Enabled | Automatic (`slog.Duration` latency) |
| `error` | Enabled (when recorded) | Automatic via `Middleware` or `RecordError(ctx, err)` |
| `panic_type` | Enabled (on panic) | Automatic; `panic` / `stack` gated by `WithPanic(bool)` / `WithStack(bool)` |
| `request.{path, query, referer, user_agent, ip, host}` | Disabled | `WithPath`, `WithQuery`, `WithReferer`, `WithUserAgent`, `WithRemoteIP`, `WithHost` |
| `request.headers` / `response.headers` | Disabled | `WithRequestHeaders`, `WithResponseHeaders`, `RedactHeaders(...)`, `WithHeaderRedactor(fn)` |
| `request.body` / `response.body` | Disabled | `WithRequestBody`, `WithResponseBody`, `WithMaxBodyBytes(int)` (default 64 KiB) |
| `request.{params, typed_body}` / `response.typed_body` | Disabled | `WithParams`, `WithTypedBody`, `WithTypedResponse`, `WithRedactor(fn)` |

When header logging is enabled, `Authorization`, `Proxy-Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key`, and `X-Csrf-Token` are redacted to `"[REDACTED]"` by default.

## Development

### Nix

```bash
nix develop
make lint
make test
```

### Run tests

```bash
go tool ginkgo run -v -r --race -coverprofile=coverage.out -covermode=atomic ./...
```

## License

[MIT](LICENSE)
