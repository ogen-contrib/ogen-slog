package ogenslog

import (
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"uuid"
)

const (
	// DefaultRequestIDHeader is the default HTTP header read and echoed for request IDs.
	DefaultRequestIDHeader = "X-Request-ID"
	// DefaultMaxBodyBytes is the default maximum byte length captured for opt-in request/response bodies (64 KiB).
	DefaultMaxBodyBytes = 64 * 1024
	// RedactedValue is the replacement string logged for redacted HTTP header values.
	RedactedValue = "[REDACTED]"
)

const (
	msgIncomingRequest      = "Incoming request"
	msgClientError          = "Incoming request with client error"
	msgServerError          = "Incoming request with server error"
	msgIncomingRequestPanic = "Incoming request panicked"
)

var defaultRedactedHeaders = []string{
	"authorization",
	"proxy-authorization",
	"cookie",
	"set-cookie",
	"x-api-key",
	"x-csrf-token",
}

// Option configures [Wrap], [WrapHandler], and [Middleware].
type Option func(*config)

type config struct {
	finder             func(r *http.Request) RouteInfo
	logger             *slog.Logger
	contextKey         any
	withRequestID      bool
	requestIDHeader    string
	requestIDGenerator func() string
	withTraceID        bool
	withSpanID         bool

	withPath            bool
	withQuery           bool
	withReferer         bool
	withUserAgent       bool
	withRemoteIP        bool
	withHost            bool
	withRequestHeaders  bool
	withResponseHeaders bool
	redactedHeaders     map[string]struct{}
	headerRedactor      func(key string, values []string) any
	withRequestBody     bool
	withResponseBody    bool
	maxBodyBytes        int

	withParams        bool
	withTypedBody     bool
	withTypedResponse bool
	redactor          func(value any) any

	withPanic bool
	withStack bool

	defaultLevel     slog.Level
	clientErrorLevel slog.Level
	serverErrorLevel slog.Level
	levelFunc        func(status int, err error, panicked bool) slog.Level
	messageFunc      func(r *http.Request, route RouteInfo, status int, panicked bool) string

	filters         []func(r *http.Request, route RouteInfo) bool
	ignoredStatuses map[int]struct{}
}

func defaultRequestIDGenerator() string {
	return uuid.NewV7().String()
}

func newConfig(opts ...Option) *config {
	redacted := make(map[string]struct{}, len(defaultRedactedHeaders))
	for _, h := range defaultRedactedHeaders {
		redacted[h] = struct{}{}
	}

	cfg := &config{
		contextKey:         LoggerKey,
		withRequestID:      true,
		requestIDHeader:    DefaultRequestIDHeader,
		requestIDGenerator: defaultRequestIDGenerator,
		withTraceID:        true,
		withSpanID:         true,
		redactedHeaders:    redacted,
		maxBodyBytes:       DefaultMaxBodyBytes,
		defaultLevel:       slog.LevelInfo,
		clientErrorLevel:   slog.LevelWarn,
		serverErrorLevel:   slog.LevelError,
		ignoredStatuses:    make(map[int]struct{}),
	}
	cfg.apply(opts...)
	return cfg
}

func (c *config) apply(opts ...Option) {
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
}

func (c *config) clone() *config {
	cp := *c
	cp.redactedHeaders = maps.Clone(c.redactedHeaders)
	cp.ignoredStatuses = maps.Clone(c.ignoredStatuses)
	cp.filters = slices.Clone(c.filters)
	return &cp
}

func (c *config) baseLogger() *slog.Logger {
	if c.logger != nil {
		return c.logger
	}
	return slog.Default()
}

func (c *config) shouldLogRequest(r *http.Request, route RouteInfo) bool {
	for _, f := range c.filters {
		if !f(r, route) {
			return false
		}
	}
	return true
}

func (c *config) shouldLogStatus(status int) bool {
	_, ignored := c.ignoredStatuses[status]
	return !ignored
}

func (c *config) resolveLevel(status int, err error, panicked bool) slog.Level {
	if c.levelFunc != nil {
		return c.levelFunc(status, err, panicked)
	}
	if panicked || status >= http.StatusInternalServerError {
		return c.serverErrorLevel
	}
	if status >= http.StatusBadRequest {
		return c.clientErrorLevel
	}
	return c.defaultLevel
}

func (c *config) resolveStandaloneLevel(err error, panicked bool) slog.Level {
	if c.levelFunc != nil {
		return c.levelFunc(0, err, panicked)
	}
	if panicked {
		return c.serverErrorLevel
	}
	if err != nil {
		var leveler slog.Leveler
		if errors.As(err, &leveler) {
			return leveler.Level()
		}
		return c.serverErrorLevel
	}
	return c.defaultLevel
}

func (c *config) resolveMessage(r *http.Request, route RouteInfo, status int, panicked bool) string {
	if c.messageFunc != nil {
		return c.messageFunc(r, route, status, panicked)
	}
	if panicked {
		return msgIncomingRequestPanic
	}
	if status >= http.StatusInternalServerError {
		return msgServerError
	}
	if status >= http.StatusBadRequest {
		return msgClientError
	}
	return msgIncomingRequest
}

func (c *config) resolveStandaloneMessage(
	r *http.Request,
	route RouteInfo,
	err error,
	panicked bool,
	level slog.Level,
) string {
	if c.messageFunc != nil {
		return c.messageFunc(r, route, 0, panicked)
	}
	if panicked {
		return msgIncomingRequestPanic
	}
	if err != nil {
		if level >= slog.LevelError {
			return msgServerError
		}
		if level >= slog.LevelWarn {
			return msgClientError
		}
	}
	return msgIncomingRequest
}

func (c *config) redactValue(v any) any {
	if c.redactor != nil {
		return c.redactor(v)
	}
	return v
}

func (c *config) formatHeaders(h http.Header) slog.Attr {
	keys := make([]string, 0, len(h))
	for k, vals := range h {
		if len(vals) > 0 {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	attrs := make([]slog.Attr, 0, len(keys))
	for _, k := range keys {
		vals := h[k]
		lowerKey := strings.ToLower(k)
		if c.headerRedactor != nil {
			attrs = append(attrs, slog.Any(lowerKey, c.headerRedactor(k, slices.Clone(vals))))
			continue
		}
		if _, redacted := c.redactedHeaders[lowerKey]; redacted {
			attrs = append(attrs, slog.String(lowerKey, RedactedValue))
			continue
		}
		if len(vals) == 1 {
			attrs = append(attrs, slog.String(lowerKey, vals[0]))
			continue
		}
		attrs = append(attrs, slog.Any(lowerKey, slices.Clone(vals)))
	}
	return slog.Attr{
		Key:   "headers",
		Value: slog.GroupValue(attrs...),
	}
}

// WithFinder configures an ogen route [Finder] (such as a generated *Server) so
// [WrapHandler] resolves OpenAPI routes up front via FindPath before invoking
// inner HTTP middlewares. Passing a nil finder is a safe no-op.
func WithFinder[R Route](finder Finder[R]) Option {
	if isNilFinder(finder) {
		return nil
	}
	return func(c *config) {
		c.finder = func(r *http.Request) RouteInfo {
			if r == nil || r.URL == nil {
				return RouteInfo{}
			}
			matched, ok := finder.FindPath(r.Method, r.URL)
			if !ok {
				return RouteInfo{}
			}
			return extractRouteInfo(matched)
		}
	}
}

func isNilFinder[R Route](finder Finder[R]) bool {
	if finder == nil {
		return true
	}
	v := reflect.ValueOf(finder)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// WithLogger sets the base [*slog.Logger]. When nil or unset, [slog.Default] is
// used dynamically on each request.
func WithLogger(logger *slog.Logger) Option {
	return func(c *config) {
		c.logger = logger
	}
}

// WithContextKey sets the context key under which the enriched per-request
// [*slog.Logger] is stored (defaults to [LoggerKey]).
func WithContextKey(key any) Option {
	return func(c *config) {
		if key != nil {
			c.contextKey = key
		}
	}
}

// WithRequestID enables or disables request ID extraction, generation, response
// header echoing, and logging (enabled by default).
func WithRequestID(enabled bool) Option {
	return func(c *config) {
		c.withRequestID = enabled
	}
}

// WithRequestIDHeader sets the HTTP header name used to read incoming request
// IDs and echo them on the response (defaults to [DefaultRequestIDHeader]).
func WithRequestIDHeader(header string) Option {
	return func(c *config) {
		c.requestIDHeader = header
	}
}

// WithRequestIDGenerator sets a custom request ID generator used when no
// incoming request ID header is present (defaults to RFC 9562 UUIDv7 via stdlib
// [uuid.NewV7]).
func WithRequestIDGenerator(fn func() string) Option {
	return func(c *config) {
		if fn != nil {
			c.requestIDGenerator = fn
		}
	}
}

// WithTraceID enables or disables logging OpenTelemetry trace IDs under
// tracing.trace_id when a valid span context is present (enabled by default).
func WithTraceID(enabled bool) Option {
	return func(c *config) {
		c.withTraceID = enabled
	}
}

// WithSpanID enables or disables logging OpenTelemetry span IDs under
// tracing.span_id when a valid span context is present (enabled by default).
func WithSpanID(enabled bool) Option {
	return func(c *config) {
		c.withSpanID = enabled
	}
}

// WithPath enables or disables logging the raw URL path under request.path
// (disabled by default).
func WithPath(enabled bool) Option {
	return func(c *config) {
		c.withPath = enabled
	}
}

// WithQuery enables or disables logging the raw URL query string under
// request.query (disabled by default).
func WithQuery(enabled bool) Option {
	return func(c *config) {
		c.withQuery = enabled
	}
}

// WithReferer enables or disables logging the HTTP Referer header under
// request.referer (disabled by default).
func WithReferer(enabled bool) Option {
	return func(c *config) {
		c.withReferer = enabled
	}
}

// WithUserAgent enables or disables logging the HTTP User-Agent header under
// request.user_agent (disabled by default).
func WithUserAgent(enabled bool) Option {
	return func(c *config) {
		c.withUserAgent = enabled
	}
}

// WithRemoteIP enables or disables logging the client peer IP address under
// request.ip (disabled by default).
func WithRemoteIP(enabled bool) Option {
	return func(c *config) {
		c.withRemoteIP = enabled
	}
}

// WithHost enables or disables logging the HTTP Host under request.host
// (disabled by default).
func WithHost(enabled bool) Option {
	return func(c *config) {
		c.withHost = enabled
	}
}

// WithRequestHeaders enables or disables logging request headers under
// request.headers with sensitive header redaction (disabled by default).
func WithRequestHeaders(enabled bool) Option {
	return func(c *config) {
		c.withRequestHeaders = enabled
	}
}

// WithResponseHeaders enables or disables logging response headers under
// response.headers with sensitive header redaction (disabled by default).
func WithResponseHeaders(enabled bool) Option {
	return func(c *config) {
		c.withResponseHeaders = enabled
	}
}

// RedactHeaders adds header names (matched case-insensitively) to the default
// set of sensitive headers redacted as [RedactedValue] (Authorization,
// Proxy-Authorization, Cookie, Set-Cookie, X-Api-Key, X-Csrf-Token).
func RedactHeaders(headers ...string) Option {
	return func(c *config) {
		for _, h := range headers {
			if name := strings.ToLower(strings.TrimSpace(h)); name != "" {
				c.redactedHeaders[name] = struct{}{}
			}
		}
	}
}

// WithHeaderRedactor sets a custom function to transform or redact header
// values when [WithRequestHeaders] or [WithResponseHeaders] is enabled.
func WithHeaderRedactor(fn func(key string, values []string) any) Option {
	return func(c *config) {
		c.headerRedactor = fn
	}
}

// WithRequestBody enables or disables logging the raw HTTP request body under
// request.body, capped at [WithMaxBodyBytes] (disabled by default).
func WithRequestBody(enabled bool) Option {
	return func(c *config) {
		c.withRequestBody = enabled
	}
}

// WithResponseBody enables or disables logging the raw HTTP response body under
// response.body, capped at [WithMaxBodyBytes] (disabled by default).
func WithResponseBody(enabled bool) Option {
	return func(c *config) {
		c.withResponseBody = enabled
	}
}

// WithMaxBodyBytes sets the maximum number of bytes captured for opt-in raw
// request and response bodies (defaults to [DefaultMaxBodyBytes], 64 KiB).
func WithMaxBodyBytes(n int) Option {
	return func(c *config) {
		if n < 0 {
			c.maxBodyBytes = 0
			return
		}
		c.maxBodyBytes = n
	}
}

// WithParams enables or disables logging decoded ogen parameters under
// request.params via [Middleware] (disabled by default).
func WithParams(enabled bool) Option {
	return func(c *config) {
		c.withParams = enabled
	}
}

// WithTypedBody enables or disables logging decoded ogen request bodies under
// request.typed_body via [Middleware] (disabled by default).
func WithTypedBody(enabled bool) Option {
	return func(c *config) {
		c.withTypedBody = enabled
	}
}

// WithTypedResponse enables or disables logging typed ogen operation responses
// under response.typed_body via [Middleware] (disabled by default).
func WithTypedResponse(enabled bool) Option {
	return func(c *config) {
		c.withTypedResponse = enabled
	}
}

// WithRedactor sets a transformation hook applied to opt-in typed parameters,
// request bodies, and responses captured by [Middleware] before logging.
func WithRedactor(fn func(value any) any) Option {
	return func(c *config) {
		c.redactor = fn
	}
}

// WithPanic enables or disables logging the recovered panic value under panic
// when a panic occurs (disabled by default; panic_type is always logged).
func WithPanic(enabled bool) Option {
	return func(c *config) {
		c.withPanic = enabled
	}
}

// WithStack enables or disables logging the panic stack trace under stack when
// a panic occurs (disabled by default).
func WithStack(enabled bool) Option {
	return func(c *config) {
		c.withStack = enabled
	}
}

// WithDefaultLevel sets the log level for successful (< 400) requests
// (defaults to [slog.LevelInfo]).
func WithDefaultLevel(level slog.Level) Option {
	return func(c *config) {
		c.defaultLevel = level
	}
}

// WithClientErrorLevel sets the log level for client error (400..499) requests
// (defaults to [slog.LevelWarn]).
func WithClientErrorLevel(level slog.Level) Option {
	return func(c *config) {
		c.clientErrorLevel = level
	}
}

// WithServerErrorLevel sets the log level for server error (>= 500) and
// panicked requests (defaults to [slog.LevelError]).
func WithServerErrorLevel(level slog.Level) Option {
	return func(c *config) {
		c.serverErrorLevel = level
	}
}

// WithLevelFunc overrides level selection for access and operation logs.
func WithLevelFunc(fn func(status int, err error, panicked bool) slog.Level) Option {
	return func(c *config) {
		c.levelFunc = fn
	}
}

// WithMessageFunc overrides log message selection for access and operation logs.
func WithMessageFunc(fn func(r *http.Request, route RouteInfo, status int, panicked bool) string) Option {
	return func(c *config) {
		c.messageFunc = fn
	}
}

// WithFilter registers a predicate that controls whether an access or operation
// log record is emitted. Returning false suppresses the log record while
// keeping request ID generation, context logger injection, and panic
// propagation active. Multiple filters compose via logical AND.
func WithFilter(fn func(r *http.Request, route RouteInfo) bool) Option {
	return func(c *config) {
		if fn != nil {
			c.filters = append(c.filters, fn)
		}
	}
}

// IgnoreOperationID suppresses access/operation logs for requests matching any
// of the given OpenAPI operation IDs (or operation names when operationId is
// unset).
func IgnoreOperationID(ids ...string) Option {
	set := makeSet(ids, false)
	if len(set) == 0 {
		return nil
	}
	return WithFilter(func(_ *http.Request, route RouteInfo) bool {
		if !route.Matched {
			return true
		}
		if _, ok := set[route.OperationID]; ok {
			return false
		}
		_, ok := set[route.effectiveID()]
		return !ok
	})
}

// IgnoreOperationGroup suppresses access/operation logs for requests matching
// any of the given x-ogen-operation-group names.
func IgnoreOperationGroup(groups ...string) Option {
	set := makeSet(groups, false)
	if len(set) == 0 {
		return nil
	}
	return WithFilter(func(_ *http.Request, route RouteInfo) bool {
		if !route.Matched || route.OperationGroup == "" {
			return true
		}
		_, ok := set[route.OperationGroup]
		return !ok
	})
}

// IgnorePathPattern suppresses access/operation logs for requests matching any
// of the given OpenAPI path patterns (for example, "/healthz").
func IgnorePathPattern(patterns ...string) Option {
	set := makeSet(patterns, false)
	if len(set) == 0 {
		return nil
	}
	return WithFilter(func(_ *http.Request, route RouteInfo) bool {
		if !route.Matched || route.PathPattern == "" {
			return true
		}
		_, ok := set[route.PathPattern]
		return !ok
	})
}

// IgnoreStatus suppresses access logs whose final HTTP status code matches any
// of the given codes.
func IgnoreStatus(codes ...int) Option {
	return func(c *config) {
		for _, code := range codes {
			c.ignoredStatuses[code] = struct{}{}
		}
	}
}

// IgnoreMethod suppresses access/operation logs whose HTTP method matches any
// of the given methods (case-insensitive).
func IgnoreMethod(methods ...string) Option {
	set := makeSet(methods, true)
	if len(set) == 0 {
		return nil
	}
	return WithFilter(func(r *http.Request, _ RouteInfo) bool {
		if r == nil {
			return true
		}
		_, ok := set[strings.ToUpper(r.Method)]
		return !ok
	})
}

func makeSet(items []string, upper bool) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item == "" {
			continue
		}
		if upper {
			item = strings.ToUpper(item)
		}
		set[item] = struct{}{}
	}
	return set
}
