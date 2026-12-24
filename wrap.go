package ogenslog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"time"

	"go.opentelemetry.io/otel/trace"
)

// Route describes an ogen-generated OpenAPI route returned by FindPath.
// Optional methods (OperationGroup() string and Summary() string) are detected
// automatically via type assertions.
type Route interface {
	Name() string
	OperationID() string
	PathPattern() string
}

// Finder resolves an HTTP method and URL against ogen-generated OpenAPI routes.
type Finder[R Route] interface {
	FindPath(method string, u *url.URL) (R, bool)
}

// Router matches every ogen-generated *Server without reflection.
type Router[R Route] interface {
	http.Handler
	Finder[R]
}

// Wrap wraps an ogen-generated *Server (or any [Router]) in an HTTP logging
// middleware that resolves OpenAPI routes up front via FindPath, enriches the
// per-request [*slog.Logger] in r.Context(), and emits one structured access
// log record per request. It is equivalent to calling [WrapHandler] with
// [WithFinder](server) prepended to opts.
func Wrap[R Route](server Router[R], opts ...Option) http.Handler {
	allOpts := make([]Option, 0, len(opts)+1)
	allOpts = append(allOpts, WithFinder(server))
	allOpts = append(allOpts, opts...)
	return WrapHandler(server, allOpts...)
}

// WrapHandler wraps an [http.Handler] with the same request ID, tracing,
// context logger, panic coordination, and structured access logging as [Wrap].
// Pair with [WithFinder] when wrapping middleware chains around an ogen
// *Server, or use without [WithFinder] for standalone handlers such as
// WebhookServer.Handler(name), OpenAPI documentation endpoints, or health
// checks.
func WrapHandler(next http.Handler, opts ...Option) http.Handler {
	cfg := newConfig(opts...)
	return wrapHTTP(next, cfg)
}

func extractRouteInfo[R Route](r R) RouteInfo {
	info := RouteInfo{
		Name:        r.Name(),
		OperationID: r.OperationID(),
		PathPattern: r.PathPattern(),
		Matched:     true,
	}
	var anyRoute any = r
	if g, ok := anyRoute.(interface{ OperationGroup() string }); ok {
		info.OperationGroup = g.OperationGroup()
	}
	if s, ok := anyRoute.(interface{ Summary() string }); ok {
		info.Summary = s.Summary()
	}
	return info
}

func wrapHTTP(next http.Handler, cfg *config) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		var route RouteInfo
		if cfg.finder != nil {
			route = cfg.finder(r)
		}

		var reqID string
		if cfg.withRequestID {
			if cfg.requestIDHeader != "" {
				reqID = r.Header.Get(cfg.requestIDHeader)
			}
			if reqID == "" {
				reqID = cfg.requestIDGenerator()
			}
			if cfg.requestIDHeader != "" && reqID != "" {
				w.Header().Set(cfg.requestIDHeader, reqID)
			}
		}

		ctx := r.Context()
		ctxAttrs, routeLogged := buildContextAttrs(cfg, ctx, reqID, route)
		reqLogger := cfg.baseLogger()
		if len(ctxAttrs) > 0 {
			reqLogger = reqLogger.With(ctxAttrs...)
		}

		state := newRequestState(true, cfg, reqLogger, reqID, route, routeLogged)
		ctx = context.WithValue(ctx, stateKey, state)
		ctx = context.WithValue(ctx, cfg.contextKey, reqLogger)
		r = r.WithContext(ctx)

		shouldLogReq := cfg.shouldLogRequest(r, route)
		bodyTracker := wrapRequestBody(r, shouldLogReq && cfg.withRequestBody, cfg.maxBodyBytes)
		rw := newResponseWriter(w, shouldLogReq && cfg.withResponseBody, cfg.maxBodyBytes)

		defer func() {
			recovered := recover()
			if recovered != nil && isAbortHandler(recovered) {
				panic(recovered)
			}

			if recovered != nil {
				state.setPanic(&Panic{
					Value: recovered,
					Stack: debug.Stack(),
					Type:  fmt.Sprintf("%T", recovered),
				})
			}

			snap := state.snapshot()
			panicked := snap.panicInfo != nil
			status := rw.finalStatus(panicked)
			latency := time.Since(start)

			// Re-evaluate request filters if inner Middleware backfilled route metadata (e.g. webhooks).
			shouldLog := shouldLogReq
			if shouldLog && !route.Matched && snap.route.Matched {
				shouldLog = cfg.shouldLogRequest(r, snap.route)
			}
			if shouldLog && !cfg.shouldLogStatus(status) {
				shouldLog = false
			}

			if shouldLog {
				level := cfg.resolveLevel(status, snap.err, panicked)
				logger := snap.logger
				if logger == nil {
					logger = reqLogger
				}
				if logger.Enabled(ctx, level) {
					msg := cfg.resolveMessage(r, snap.route, status, panicked)
					attrs := buildHTTPAccessAttrs(cfg, r, rw, bodyTracker, snap, status, latency)
					logger.LogAttrs(ctx, level, msg, attrs...)
				}
			}

			if recovered != nil {
				panic(recovered)
			}
		}()

		next.ServeHTTP(rw, r)
	})
}

func buildContextAttrs(
	cfg *config,
	ctx context.Context,
	reqID string,
	route RouteInfo,
) ([]any, bool) {
	var attrs []any
	if cfg.withRequestID && reqID != "" {
		attrs = append(attrs, slog.String("request_id", reqID))
	}
	if cfg.withTraceID || cfg.withSpanID {
		if spanCtx := trace.SpanContextFromContext(ctx); spanCtx.IsValid() {
			var traceAttrs []slog.Attr
			if cfg.withTraceID && spanCtx.HasTraceID() {
				traceAttrs = append(traceAttrs, slog.String("trace_id", spanCtx.TraceID().String()))
			}
			if cfg.withSpanID && spanCtx.HasSpanID() {
				traceAttrs = append(traceAttrs, slog.String("span_id", spanCtx.SpanID().String()))
			}
			if len(traceAttrs) > 0 {
				attrs = append(attrs, slog.Attr{
					Key:   "tracing",
					Value: slog.GroupValue(traceAttrs...),
				})
			}
		}
	}

	routeLogged := false
	if opAttr, ok := buildOperationAttr(route); ok {
		attrs = append(attrs, opAttr)
		routeLogged = true
	}
	return attrs, routeLogged
}

func buildOperationAttr(route RouteInfo) (slog.Attr, bool) {
	if !route.Matched {
		return slog.Attr{}, false
	}
	var opAttrs []slog.Attr
	if id := route.effectiveID(); id != "" {
		opAttrs = append(opAttrs, slog.String("id", id))
	}
	if route.OperationGroup != "" {
		opAttrs = append(opAttrs, slog.String("group", route.OperationGroup))
	}
	if route.PathPattern != "" {
		opAttrs = append(opAttrs, slog.String("route", route.PathPattern))
	}
	if len(opAttrs) == 0 {
		return slog.Attr{}, false
	}
	return slog.Attr{
		Key:   "operation",
		Value: slog.GroupValue(opAttrs...),
	}, true
}

func buildHTTPAccessAttrs(
	cfg *config,
	r *http.Request,
	rw *responseWriter,
	bodyTracker *requestBodyTracker,
	snap stateSnapshot,
	status int,
	latency time.Duration,
) []slog.Attr {
	attrs := make([]slog.Attr, 0, 6+len(snap.customAttrs))

	if !snap.routeLogged {
		if opAttr, ok := buildOperationAttr(snap.route); ok {
			attrs = append(attrs, opAttr)
		}
	}

	reqAttrs := buildHTTPRequestGroupAttrs(cfg, r, bodyTracker, snap)
	attrs = append(attrs, slog.Attr{
		Key:   "request",
		Value: slog.GroupValue(reqAttrs...),
	})

	respAttrs := make([]slog.Attr, 0, 6)
	respAttrs = append(respAttrs,
		slog.Int("status", status),
		slog.Int64("length", rw.bytesWritten),
		slog.Duration("latency", latency),
	)
	if cfg.withResponseHeaders {
		respAttrs = append(respAttrs, cfg.formatHeaders(rw.Header()))
	}
	if cfg.withResponseBody {
		respAttrs = append(respAttrs, slog.String("body", rw.capturedBody()))
	}
	if snap.hasTypedResponse {
		respAttrs = append(respAttrs, slog.Any("typed_body", snap.typedResponse))
	}
	attrs = append(attrs, slog.Attr{
		Key:   "response",
		Value: slog.GroupValue(respAttrs...),
	})

	attrs = appendOutcomeAttrs(attrs, cfg, snap)
	return attrs
}

func buildHTTPRequestGroupAttrs(
	cfg *config,
	r *http.Request,
	bodyTracker *requestBodyTracker,
	snap stateSnapshot,
) []slog.Attr {
	reqAttrs := make([]slog.Attr, 0, 12)
	reqAttrs = append(reqAttrs,
		slog.String("method", r.Method),
		slog.Int64("length", bodyTracker.requestLength(r.ContentLength)),
	)
	if cfg.withPath && r.URL != nil {
		reqAttrs = append(reqAttrs, slog.String("path", r.URL.Path))
	}
	if cfg.withQuery && r.URL != nil {
		reqAttrs = append(reqAttrs, slog.String("query", r.URL.RawQuery))
	}
	if cfg.withReferer {
		reqAttrs = append(reqAttrs, slog.String("referer", r.Referer()))
	}
	if cfg.withUserAgent {
		reqAttrs = append(reqAttrs, slog.String("user_agent", r.UserAgent()))
	}
	if cfg.withRemoteIP {
		reqAttrs = append(reqAttrs, slog.String("ip", extractRemoteIP(r.RemoteAddr)))
	}
	if cfg.withHost {
		reqAttrs = append(reqAttrs, slog.String("host", r.Host))
	}
	if cfg.withRequestHeaders {
		reqAttrs = append(reqAttrs, cfg.formatHeaders(r.Header))
	}
	if cfg.withRequestBody {
		reqAttrs = append(reqAttrs, slog.String("body", bodyTracker.capturedBody()))
	}
	if snap.hasParams {
		reqAttrs = append(reqAttrs, slog.Any("params", snap.params))
	}
	if snap.hasTypedBody {
		reqAttrs = append(reqAttrs, slog.Any("typed_body", snap.typedBody))
	}
	return reqAttrs
}

func appendOutcomeAttrs(attrs []slog.Attr, cfg *config, snap stateSnapshot) []slog.Attr {
	if snap.err != nil {
		attrs = append(attrs, slog.Any("error", snap.err))
	}
	if snap.panicInfo != nil {
		attrs = append(attrs, slog.String("panic_type", snap.panicInfo.Type))
		if cfg.withPanic {
			attrs = append(attrs, slog.Any("panic", snap.panicInfo.Value))
		}
		if cfg.withStack && len(snap.panicInfo.Stack) > 0 {
			attrs = append(attrs, slog.String("stack", string(snap.panicInfo.Stack)))
		}
	}
	if len(snap.customAttrs) > 0 {
		attrs = append(attrs, snap.customAttrs...)
	}
	return attrs
}

func extractRemoteIP(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

func isAbortHandler(recovered any) bool {
	err, ok := recovered.(error)
	return ok && errors.Is(err, http.ErrAbortHandler)
}
