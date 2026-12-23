package ogenslog

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/ogen-go/ogen/middleware"
)

// Middleware returns an ogen [middleware.Middleware] that coordinates with an
// outer [Wrap] or [WrapHandler] layer when present—attaching opt-in decoded
// parameters ([WithParams]), typed request bodies ([WithTypedBody]), typed
// responses ([WithTypedResponse]), and raw handler errors into the single
// unified access log—or emits standalone RPC-style operation logs when no outer
// wrapper is mounted.
func Middleware(opts ...Option) middleware.Middleware {
	standaloneCfg := newConfig(opts...)
	return func(req middleware.Request, next middleware.Next) (middleware.Response, error) {
		if st := stateFromContext(req.Context); st != nil && st.paired {
			return handlePairedMiddleware(req, next, st, opts)
		}
		return handleStandaloneMiddleware(req, next, standaloneCfg)
	}
}

func handlePairedMiddleware(
	req middleware.Request,
	next middleware.Next,
	state *requestState,
	localOpts []Option,
) (middleware.Response, error) {
	effCfg := state.cfg
	if len(localOpts) > 0 {
		effCfg = state.cfg.clone()
		effCfg.apply(localOpts...)
	}

	// Backfill operation metadata when mounted under WrapHandler (e.g. WebhookServer).
	currentRoute, _ := state.getRoute()
	if !currentRoute.Matched && (req.OperationName != "" || req.OperationID != "") {
		whRoute := RouteInfo{
			Name:        req.OperationName,
			OperationID: req.OperationID,
			Summary:     req.OperationSummary,
			Matched:     true,
		}
		logger := state.getLogger()
		routeLogged := false
		if opAttr, ok := buildOperationAttr(whRoute); ok && logger != nil {
			logger = logger.With(opAttr)
			routeLogged = true
			ctx := context.WithValue(req.Context, effCfg.contextKey, logger)
			req.SetContext(ctx)
		}
		state.backfillRoute(whRoute, logger, routeLogged)
	}

	if effCfg.withParams {
		if params, ok := extractParams(req); ok {
			state.setParams(effCfg.redactValue(params))
		}
	}
	if effCfg.withTypedBody && req.Body != nil {
		state.setTypedBody(effCfg.redactValue(req.Body))
	}

	resp, err := next(req)
	if err != nil {
		state.setError(err)
	}
	if effCfg.withTypedResponse && err == nil && resp.Type != nil {
		state.setTypedResponse(effCfg.redactValue(resp.Type))
	}
	return resp, err
}

func handleStandaloneMiddleware(
	req middleware.Request,
	next middleware.Next,
	cfg *config,
) (resp middleware.Response, err error) {
	start := time.Now()
	route := RouteInfo{
		Name:        req.OperationName,
		OperationID: req.OperationID,
		Summary:     req.OperationSummary,
		Matched:     req.OperationName != "" || req.OperationID != "",
	}

	var reqID string
	if cfg.withRequestID {
		if req.Raw != nil && cfg.requestIDHeader != "" {
			reqID = req.Raw.Header.Get(cfg.requestIDHeader)
		}
		if reqID == "" {
			reqID = cfg.requestIDGenerator()
		}
	}

	ctx := req.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ctxAttrs, routeLogged := buildContextAttrs(cfg, ctx, reqID, route)
	reqLogger := cfg.baseLogger()
	if len(ctxAttrs) > 0 {
		reqLogger = reqLogger.With(ctxAttrs...)
	}

	state := newRequestState(false, cfg, reqLogger, reqID, route, routeLogged)
	ctx = context.WithValue(ctx, stateKey, state)
	ctx = context.WithValue(ctx, cfg.contextKey, reqLogger)
	req.SetContext(ctx)

	shouldLog := cfg.shouldLogRequest(req.Raw, route)
	if shouldLog {
		if cfg.withParams {
			if params, ok := extractParams(req); ok {
				state.setParams(cfg.redactValue(params))
			}
		}
		if cfg.withTypedBody && req.Body != nil {
			state.setTypedBody(cfg.redactValue(req.Body))
		}
	}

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

		if err != nil {
			state.setError(err)
		}
		if shouldLog && cfg.withTypedResponse && err == nil && resp.Type != nil {
			state.setTypedResponse(cfg.redactValue(resp.Type))
		}

		snap := state.snapshot()
		panicked := snap.panicInfo != nil
		latency := time.Since(start)

		if shouldLog {
			level := cfg.resolveStandaloneLevel(snap.err, panicked)
			if reqLogger.Enabled(ctx, level) {
				msg := cfg.resolveStandaloneMessage(req.Raw, route, snap.err, panicked, level)
				attrs := buildStandaloneAttrs(cfg, req, snap, latency)
				reqLogger.LogAttrs(ctx, level, msg, attrs...)
			}
		}

		if recovered != nil {
			panic(recovered)
		}
	}()

	resp, err = next(req)
	return resp, err
}

func buildStandaloneAttrs(
	cfg *config,
	req middleware.Request,
	snap stateSnapshot,
	latency time.Duration,
) []slog.Attr {
	attrs := make([]slog.Attr, 0, 5+len(snap.customAttrs))

	if !snap.routeLogged {
		if opAttr, ok := buildOperationAttr(snap.route); ok {
			attrs = append(attrs, opAttr)
		}
	}

	var reqAttrs []slog.Attr
	if req.Raw != nil {
		var tracker *requestBodyTracker
		if len(req.RawBody) > 0 || cfg.withRequestBody {
			capped := req.RawBody[:min(len(req.RawBody), cfg.maxBodyBytes)]
			tracker = &requestBodyTracker{
				hasPeeked: cfg.withRequestBody,
				peeked:    capped,
				bytesRead: int64(len(req.RawBody)),
			}
		}
		reqAttrs = buildHTTPRequestGroupAttrs(cfg, req.Raw, tracker, snap)
	} else {
		if snap.hasParams {
			reqAttrs = append(reqAttrs, slog.Any("params", snap.params))
		}
		if snap.hasTypedBody {
			reqAttrs = append(reqAttrs, slog.Any("typed_body", snap.typedBody))
		}
	}
	if len(reqAttrs) > 0 {
		attrs = append(attrs, slog.Attr{
			Key:   "request",
			Value: slog.GroupValue(reqAttrs...),
		})
	}

	respAttrs := make([]slog.Attr, 0, 2)
	respAttrs = append(respAttrs, slog.Duration("latency", latency))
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

func extractParams(req middleware.Request) (any, bool) {
	if req.ParamsStruct != nil {
		return req.ParamsStruct, true
	}
	if len(req.Params) > 0 {
		return req.Params, true
	}
	return nil, false
}
