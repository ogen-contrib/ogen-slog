package ogenslog

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync"
)

// ContextKey is a typed key for storing values in [context.Context].
type ContextKey struct {
	name string
}

// String returns the fully-qualified name of the context key.
func (k *ContextKey) String() string {
	return k.name
}

// LoggerKey is the default context key under which the enriched per-request
// [*slog.Logger] is stored. Use [GetLogger] to retrieve it from handlers or
// downstream adapters (such as pgxslog's Config.LoggerFromContext).
var LoggerKey = &ContextKey{
	name: reflect.TypeFor[ContextKey]().PkgPath() + "Logger",
}

var stateKey = &ContextKey{
	name: reflect.TypeFor[ContextKey]().PkgPath() + "State",
}

// RouteInfo holds resolved OpenAPI operation metadata for a request.
// Matched is false when the request did not match an ogen route.
type RouteInfo struct {
	Name           string
	OperationID    string
	OperationGroup string
	PathPattern    string
	Summary        string
	Matched        bool
}

func (r RouteInfo) effectiveID() string {
	if r.OperationID != "" {
		return r.OperationID
	}
	return r.Name
}

// Panic describes a panic recorded during request execution.
type Panic struct {
	Value any
	Stack []byte
	Type  string
}

type requestState struct {
	paired    bool
	cfg       *config
	requestID string

	mu               sync.Mutex
	logger           *slog.Logger
	route            RouteInfo
	routeLogged      bool
	customAttrs      []slog.Attr
	panicInfo        *Panic
	err              error
	hasParams        bool
	params           any
	hasTypedBody     bool
	typedBody        any
	hasTypedResponse bool
	typedResponse    any
}

func newRequestState(
	paired bool,
	cfg *config,
	logger *slog.Logger,
	requestID string,
	route RouteInfo,
	routeLogged bool,
) *requestState {
	return &requestState{
		paired:      paired,
		cfg:         cfg,
		requestID:   requestID,
		logger:      logger,
		route:       route,
		routeLogged: routeLogged,
	}
}

func stateFromContext(ctx context.Context) *requestState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(stateKey).(*requestState)
	return st
}

func (s *requestState) getLogger() *slog.Logger {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logger
}

func (s *requestState) getRoute() (RouteInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.route, s.routeLogged
}

func (s *requestState) backfillRoute(route RouteInfo, logger *slog.Logger, routeLogged bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.route = route
	if logger != nil {
		s.logger = logger
	}
	if routeLogged {
		s.routeLogged = true
	}
}

func (s *requestState) addAttrs(attrs ...slog.Attr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range attrs {
		if !a.Equal(slog.Attr{}) {
			s.customAttrs = append(s.customAttrs, a)
		}
	}
}

func (s *requestState) setPanic(p *Panic) {
	if p == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.panicInfo = p
}

func (s *requestState) getPanic() *Panic {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.panicInfo == nil {
		return nil
	}
	return &Panic{
		Value: s.panicInfo.Value,
		Stack: slices.Clone(s.panicInfo.Stack),
		Type:  s.panicInfo.Type,
	}
}

func (s *requestState) setError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *requestState) getError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *requestState) setParams(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hasParams = true
	s.params = v
}

func (s *requestState) setTypedBody(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hasTypedBody = true
	s.typedBody = v
}

func (s *requestState) setTypedResponse(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hasTypedResponse = true
	s.typedResponse = v
}

type stateSnapshot struct {
	logger           *slog.Logger
	route            RouteInfo
	routeLogged      bool
	customAttrs      []slog.Attr
	panicInfo        *Panic
	err              error
	hasParams        bool
	params           any
	hasTypedBody     bool
	typedBody        any
	hasTypedResponse bool
	typedResponse    any
}

func (s *requestState) snapshot() stateSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	var p *Panic
	if s.panicInfo != nil {
		p = &Panic{
			Value: s.panicInfo.Value,
			Stack: slices.Clone(s.panicInfo.Stack),
			Type:  s.panicInfo.Type,
		}
	}
	return stateSnapshot{
		logger:           s.logger,
		route:            s.route,
		routeLogged:      s.routeLogged,
		customAttrs:      slices.Clone(s.customAttrs),
		panicInfo:        p,
		err:              s.err,
		hasParams:        s.hasParams,
		params:           s.params,
		hasTypedBody:     s.hasTypedBody,
		typedBody:        s.typedBody,
		hasTypedResponse: s.hasTypedResponse,
		typedResponse:    s.typedResponse,
	}
}

// GetLogger retrieves the [*slog.Logger] stored in ctx (checking [LoggerKey]
// first, then any active ogenslog request state when a custom [WithContextKey]
// was configured), falling back to [slog.Default] if none is present.
func GetLogger(ctx context.Context) *slog.Logger {
	if ctx == nil {
		return slog.Default()
	}
	if logger, ok := ctx.Value(LoggerKey).(*slog.Logger); ok && logger != nil {
		return logger
	}
	if st := stateFromContext(ctx); st != nil {
		if logger := st.getLogger(); logger != nil {
			return logger
		}
	}
	return slog.Default()
}

// GetRequestID returns the request ID associated with ctx, or an empty string
// if request ID tracking is disabled or no ogenslog state is present.
func GetRequestID(ctx context.Context) string {
	if st := stateFromContext(ctx); st != nil {
		return st.requestID
	}
	return ""
}

// AddAttrs appends custom structured attributes to the final access or
// operation log record for the current request. It is safe for concurrent use
// across goroutines sharing the same request context.
func AddAttrs(ctx context.Context, attrs ...slog.Attr) {
	if st := stateFromContext(ctx); st != nil && len(attrs) > 0 {
		st.addAttrs(attrs...)
	}
}

// RecordPanic records a recovered panic value and optional stack trace into the
// active ogenslog request slot so an outer [Wrap] or [WrapHandler] logs the
// panic once without swallowing or double-logging it.
func RecordPanic(ctx context.Context, value any, stack []byte) {
	if value == nil {
		return
	}
	if st := stateFromContext(ctx); st != nil {
		st.setPanic(&Panic{
			Value: value,
			Stack: slices.Clone(stack),
			Type:  fmt.Sprintf("%T", value),
		})
	}
}

// GetPanic returns a copy of the [Panic] recorded in ctx, or nil if no panic
// was recorded.
func GetPanic(ctx context.Context) *Panic {
	if st := stateFromContext(ctx); st != nil {
		return st.getPanic()
	}
	return nil
}

// RecordError records an error (for example from an ogen Handler.NewError or
// WithErrorHandler hook on decode/validation failures) into the active request
// slot so it is attached to the final access log record.
func RecordError(ctx context.Context, err error) {
	if err == nil {
		return
	}
	if st := stateFromContext(ctx); st != nil {
		st.setError(err)
	}
}

// GetError returns the error recorded in ctx by [Middleware] or [RecordError],
// or nil if none was recorded.
func GetError(ctx context.Context) error {
	if st := stateFromContext(ctx); st != nil {
		return st.getError()
	}
	return nil
}
