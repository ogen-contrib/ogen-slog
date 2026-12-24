package ogenslog_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ogen-go/ogen/middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/trace"

	"github.com/ogen-contrib/ogen-slog"
)

type flushHijackDeadlineWriter struct {
	*httptest.ResponseRecorder
	flushed       bool
	hijacked      bool
	readDeadline  time.Time
	writeDeadline time.Time
	statuses      []int
}

func (w *flushHijackDeadlineWriter) WriteHeader(code int) {
	w.statuses = append(w.statuses, code)
	if code >= 100 && code <= 199 {
		return
	}
	w.ResponseRecorder.WriteHeader(code)
}

func (w *flushHijackDeadlineWriter) Flush() {
	w.flushed = true
}

func (w *flushHijackDeadlineWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, bufio.NewReadWriter(bufio.NewReader(c1), bufio.NewWriter(c1)), nil
}

func (w *flushHijackDeadlineWriter) SetReadDeadline(t time.Time) error {
	w.readDeadline = t
	return nil
}

func (w *flushHijackDeadlineWriter) SetWriteDeadline(t time.Time) error {
	w.writeDeadline = t
	return nil
}

var _ = Describe("Wrap & WrapHandler", func() {
	var (
		capture     *logCapture
		origDefault *slog.Logger
	)

	BeforeEach(func() {
		capture = newLogCapture()
		origDefault = slog.Default()
		slog.SetDefault(capture.Logger())
	})

	AfterEach(func() {
		slog.SetDefault(origDefault)
	})

	Describe("route matching and default access log schema", func() {
		It("logs operation, request_id, request, and response across 2xx, 4xx, 5xx, and unmatched 404/405", func() {
			router := &stubRouter[fullRoute]{
				findFn: func(method string, u *url.URL) (fullRoute, bool) {
					if method == http.MethodGet && strings.HasPrefix(u.Path, "/v1/items/") {
						return fullRoute{
							name:           "GetItem",
							operationID:    "Items_get",
							operationGroup: "Items",
							pathPattern:    "/v1/items/{item_id}",
							summary:        "Get an item",
						}, true
					}
					if method == http.MethodPost && u.Path == "/v1/unnamed" {
						return fullRoute{
							name:        "UnnamedOp",
							pathPattern: "/v1/unnamed",
						}, true
					}
					return fullRoute{}, false
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v1/items/ok":
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(`{"id":"ok"}`))
					case "/v1/items/bad":
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"status":400}`))
					case "/v1/items/fail":
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = w.Write([]byte(`{"status":500}`))
					case "/v1/unnamed":
						w.WriteHeader(http.StatusCreated)
					case "/v1/items/ok-wrong-method":
						w.WriteHeader(http.StatusMethodNotAllowed)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}),
			}

			wrapped := ogenslog.Wrap(router)

			// 1. 200 OK matched
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/items/ok", nil)
			wrapped.ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusOK))
			reqID := rec.Header().Get("X-Request-ID")
			Expect(reqID).To(MatchRegexp(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`))

			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			entry := entries[0]
			Expect(entry["level"]).To(Equal("INFO"))
			Expect(entry["msg"]).To(Equal("Incoming request"))
			Expect(entry["request_id"]).To(Equal(reqID))

			op := mapGroup(entry, "operation")
			Expect(op).To(Equal(map[string]any{
				"id":    "Items_get",
				"group": "Items",
				"route": "/v1/items/{item_id}",
			}))
			reqGroup := mapGroup(entry, "request")
			Expect(reqGroup["method"]).To(Equal("GET"))
			Expect(reqGroup["length"]).To(BeEquivalentTo(0))

			respGroup := mapGroup(entry, "response")
			Expect(respGroup["status"]).To(BeEquivalentTo(200))
			Expect(respGroup["length"]).To(BeEquivalentTo(len(`{"id":"ok"}`)))
			Expect(respGroup["latency"]).To(BeNumerically(">=", 0))

			// 2. 400 client error
			capture.Reset()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/items/bad", nil))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["level"]).To(Equal("WARN"))
			Expect(entries[0]["msg"]).To(Equal("Incoming request with client error"))
			Expect(mapGroup(entries[0], "response")["status"]).To(BeEquivalentTo(400))

			// 3. 500 server error
			capture.Reset()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/items/fail", nil))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["level"]).To(Equal("ERROR"))
			Expect(entries[0]["msg"]).To(Equal("Incoming request with server error"))
			Expect(mapGroup(entries[0], "response")["status"]).To(BeEquivalentTo(500))

			// 4. Matched route without operationId or group falls back to Name() and omits group
			capture.Reset()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/unnamed", strings.NewReader("abc")))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(mapGroup(entries[0], "operation")).To(Equal(map[string]any{
				"id":    "UnnamedOp",
				"route": "/v1/unnamed",
			}))
			Expect(mapGroup(entries[0], "request")["length"]).To(BeEquivalentTo(3))

			// 5. Unmatched 404 & 405 omit operation group
			capture.Reset()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/unknown", nil))
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/v1/items/ok-wrong-method", nil))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(2))
			Expect(entries[0]).NotTo(HaveKey("operation"))
			Expect(mapGroup(entries[0], "response")["status"]).To(BeEquivalentTo(404))
			Expect(entries[1]).NotTo(HaveKey("operation"))
			Expect(mapGroup(entries[1], "response")["status"]).To(BeEquivalentTo(405))
		})

		It("supports minimal Route types without optional OperationGroup/Summary methods and WrapHandler", func() {
			minRouter := &stubRouter[minimalRoute]{
				findFn: func(_ string, _ *url.URL) (minimalRoute, bool) {
					return minimalRoute{
						name:        "GetPing",
						operationID: "Ping_get",
						pathPattern: "/ping",
					}, true
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					// Implicit 200 OK when handler returns without Write/WriteHeader.
				}),
			}

			ogenslog.Wrap(minRouter).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ping", nil))
			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(mapGroup(entries[0], "operation")).To(Equal(map[string]any{
				"id":    "Ping_get",
				"route": "/ping",
			}))
			Expect(mapGroup(entries[0], "response")["status"]).To(BeEquivalentTo(200))

			capture.Reset()
			plain := ogenslog.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("docs"))
			}))
			plain.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/docs", nil))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]).NotTo(HaveKey("operation"))
			Expect(mapGroup(entries[0], "response")["length"]).To(BeEquivalentTo(4))
		})

		It("counts chunked request bytes when ContentLength is -1", func() {
			plain := ogenslog.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(data)).To(Equal("chunked-payload"))
				w.WriteHeader(http.StatusNoContent)
			}))

			req := httptest.NewRequest(http.MethodPost, "/upload", io.NopCloser(strings.NewReader("chunked-payload")))
			req.ContentLength = -1
			plain.ServeHTTP(httptest.NewRecorder(), req)

			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(mapGroup(entries[0], "request")["length"]).To(BeEquivalentTo(len("chunked-payload")))
		})
	})

	Describe("context logger, request ID, OTel tracing, custom attrs, and error hook", func() {
		It("enriches GetLogger(ctx) before ServeHTTP without duplicate keys and supports custom ContextKey", func() {
			type customKeyType struct{}
			customKey := customKeyType{}

			traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
			Expect(err).NotTo(HaveOccurred())
			spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
			Expect(err).NotTo(HaveOccurred())
			spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    traceID,
				SpanID:     spanID,
				TraceFlags: trace.FlagsSampled,
			})

			decodeErr := errors.New("invalid uuid parameter")
			router := &stubRouter[fullRoute]{
				findFn: func(_ string, _ *url.URL) (fullRoute, bool) {
					return fullRoute{
						name:           "GetItem",
						operationID:    "Items_get",
						operationGroup: "Items",
						pathPattern:    "/v1/items/{id}",
					}, true
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := r.Context()
					Expect(ogenslog.GetRequestID(ctx)).To(Equal("incoming-req-123"))

					// Available both under customKey (e.g. for pgxslog) and via ogenslog.GetLogger(ctx).
					viaKey, ok := ctx.Value(customKey).(*slog.Logger)
					Expect(ok).To(BeTrue())
					Expect(viaKey).NotTo(BeNil())

					ogenslog.GetLogger(ctx).InfoContext(ctx, "handler log")

					// Concurrent AddAttrs calls must be race-free.
					var wg sync.WaitGroup
					for i := range 4 {
						wg.Add(1)
						go func(idx int) {
							defer wg.Done()
							ogenslog.AddAttrs(ctx, slog.Int(fmt.Sprintf("worker_%d", idx), idx), slog.Attr{})
						}(i)
					}
					wg.Wait()

					ogenslog.RecordError(ctx, decodeErr)
					Expect(ogenslog.GetError(ctx)).To(MatchError(decodeErr))
					w.WriteHeader(http.StatusBadRequest)
				}),
			}

			wrapped := ogenslog.Wrap(
				router,
				ogenslog.WithLogger(capture.Logger()),
				ogenslog.WithContextKey(customKey),
			)

			req := httptest.NewRequest(http.MethodGet, "/v1/items/bad", nil)
			req.Header.Set("X-Request-ID", "incoming-req-123")
			req = req.WithContext(trace.ContextWithSpanContext(req.Context(), spanCtx))

			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, req)

			Expect(rec.Header().Get("X-Request-ID")).To(Equal("incoming-req-123"))

			// Entries() verifies zero duplicate JSON keys on BOTH handler log and access log.
			entries := capture.Entries()
			Expect(entries).To(HaveLen(2))

			for _, e := range entries {
				Expect(e["request_id"]).To(Equal("incoming-req-123"))
				Expect(mapGroup(e, "tracing")).To(Equal(map[string]any{
					"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
					"span_id":  "00f067aa0ba902b7",
				}))
				Expect(mapGroup(e, "operation")).To(Equal(map[string]any{
					"id":    "Items_get",
					"group": "Items",
					"route": "/v1/items/{id}",
				}))
			}

			Expect(entries[0]["msg"]).To(Equal("handler log"))
			Expect(entries[1]["msg"]).To(Equal("Incoming request with client error"))
			Expect(entries[1]["error"]).To(Equal("invalid uuid parameter"))
			for i := range 4 {
				Expect(entries[1][fmt.Sprintf("worker_%d", i)]).To(BeEquivalentTo(i))
			}
		})

		It("supports disabling request ID, customizing header/generator, and toggling trace/span IDs", func() {
			traceID, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
			spanID, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
			spanCtx := trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID})

			// Disabled request ID and span ID, custom trace ID only
			h1 := ogenslog.WrapHandler(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Expect(ogenslog.GetRequestID(r.Context())).To(BeEmpty())
					w.WriteHeader(http.StatusOK)
				}),
				ogenslog.WithRequestID(false),
				ogenslog.WithSpanID(false),
			)
			rec1 := httptest.NewRecorder()
			req1 := httptest.NewRequest(http.MethodGet, "/test", nil)
			req1 = req1.WithContext(trace.ContextWithSpanContext(req1.Context(), spanCtx))
			h1.ServeHTTP(rec1, req1)

			Expect(rec1.Header().Get("X-Request-ID")).To(BeEmpty())
			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]).NotTo(HaveKey("request_id"))
			Expect(mapGroup(entries[0], "tracing")).To(Equal(map[string]any{
				"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
			}))

			// Custom header & generator, trace ID disabled
			capture.Reset()
			h2 := ogenslog.WrapHandler(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}),
				ogenslog.WithRequestIDHeader("X-Correlation-ID"),
				ogenslog.WithRequestIDGenerator(func() string { return "custom-id-42" }),
				ogenslog.WithTraceID(false),
			)
			rec2 := httptest.NewRecorder()
			req2 := httptest.NewRequest(http.MethodGet, "/test", nil)
			req2 = req2.WithContext(trace.ContextWithSpanContext(req2.Context(), spanCtx))
			h2.ServeHTTP(rec2, req2)

			Expect(rec2.Header().Get("X-Correlation-ID")).To(Equal("custom-id-42"))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["request_id"]).To(Equal("custom-id-42"))
			Expect(mapGroup(entries[0], "tracing")).To(Equal(map[string]any{
				"span_id": "00f067aa0ba902b7",
			}))
		})

		It("handles context helper fallbacks safely on empty or nil contexts", func() {
			//nolint:staticcheck // Deliberately testing nil context defensive fallback.
			Expect(ogenslog.GetLogger(nil)).To(Equal(slog.Default()))
			Expect(ogenslog.GetLogger(context.Background())).To(Equal(slog.Default()))
			Expect(ogenslog.GetRequestID(context.Background())).To(BeEmpty())
			Expect(ogenslog.GetPanic(context.Background())).To(BeNil())
			Expect(ogenslog.GetError(context.Background())).To(BeNil())
			Expect(ogenslog.LoggerKey.String()).To(ContainSubstring("ogen-slog"))

			// No-ops on plain context
			ogenslog.AddAttrs(context.Background(), slog.String("k", "v"))
			ogenslog.RecordPanic(context.Background(), "boom", nil)
			ogenslog.RecordError(context.Background(), errors.New("err"))
		})
	})

	Describe("ResponseWriter status tracking and http.ResponseController compatibility", func() {
		It("preserves the first non-1xx WriteHeader status and ignores 1xx informational statuses", func() {
			handler := ogenslog.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusContinue)
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusCreated)
				// Late duplicate WriteHeader must never overwrite recorded 201 status.
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("created"))
			}))

			base := &flushHijackDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
			handler.ServeHTTP(base, httptest.NewRequest(http.MethodPost, "/items", nil))

			Expect(base.statuses[:3]).To(Equal([]int{100, 103, 201}))
			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["level"]).To(Equal("INFO"))
			Expect(mapGroup(entries[0], "response")["status"]).To(BeEquivalentTo(http.StatusCreated))
		})

		It("locks status to 200 on first Write even if WriteHeader(500) is called afterward", func() {
			handler := ogenslog.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("stream-start"))
				w.WriteHeader(http.StatusInternalServerError)
			}))

			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/stream", nil))
			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(mapGroup(entries[0], "response")["status"]).To(BeEquivalentTo(http.StatusOK))
		})

		It("preserves Flusher, Hijacker, and deadlines through http.ResponseController via Unwrap", func() {
			readDL := time.Now().Add(5 * time.Second).Round(time.Millisecond)
			writeDL := time.Now().Add(10 * time.Second).Round(time.Millisecond)

			handler := ogenslog.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				rc := http.NewResponseController(w)
				Expect(rc.Flush()).To(Succeed())
				Expect(rc.SetReadDeadline(readDL)).To(Succeed())
				Expect(rc.SetWriteDeadline(writeDL)).To(Succeed())
				conn, _, err := rc.Hijack()
				Expect(err).NotTo(HaveOccurred())
				_ = conn.Close()
			}))

			base := &flushHijackDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
			handler.ServeHTTP(base, httptest.NewRequest(http.MethodGet, "/ws", nil))

			Expect(base.flushed).To(BeTrue())
			Expect(base.hijacked).To(BeTrue())
			Expect(base.readDeadline).To(Equal(readDL))
			Expect(base.writeDeadline).To(Equal(writeDL))
		})
	})

	Describe("custom levels, messages, and filters", func() {
		It("applies custom levels, WithLevelFunc, WithMessageFunc, and skips disabled levels", func() {
			handler := ogenslog.WrapHandler(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/ok":
						w.WriteHeader(http.StatusOK)
					case "/400":
						w.WriteHeader(http.StatusBadRequest)
					default:
						w.WriteHeader(http.StatusServiceUnavailable)
					}
				}),
				ogenslog.WithDefaultLevel(slog.LevelDebug),
				ogenslog.WithClientErrorLevel(slog.LevelInfo),
				ogenslog.WithServerErrorLevel(slog.LevelWarn),
			)

			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ok", nil))
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/400", nil))
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/503", nil))

			entries := capture.Entries()
			Expect(entries).To(HaveLen(3))
			Expect(entries[0]["level"]).To(Equal("DEBUG"))
			Expect(entries[1]["level"]).To(Equal("INFO"))
			Expect(entries[2]["level"]).To(Equal("WARN"))

			// Disabled level fast-path emits nothing.
			capture.Reset()
			capture.SetLevel(slog.LevelError)
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ok", nil))
			Expect(capture.Entries()).To(BeEmpty())

			// WithLevelFunc + WithMessageFunc override
			capture.SetLevel(slog.LevelDebug)
			custom := ogenslog.WrapHandler(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusTeapot)
				}),
				ogenslog.WithLevelFunc(func(status int, _ error, _ bool) slog.Level {
					if status == http.StatusTeapot {
						return slog.LevelDebug
					}
					return slog.LevelInfo
				}),
				ogenslog.WithMessageFunc(func(r *http.Request, _ ogenslog.RouteInfo, status int, _ bool) string {
					return r.Method + " completed"
				}),
			)
			custom.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/tea", nil))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["level"]).To(Equal("DEBUG"))
			Expect(entries[0]["msg"]).To(Equal("POST completed"))
		})

		It("suppresses access logs on filters while keeping request_id and context logger active", func() {
			routes := map[string]fullRoute{
				"/healthz": {name: "Health", operationID: "Health_check", operationGroup: "Ops", pathPattern: "/healthz"},
				"/metrics": {name: "Metrics", operationID: "Metrics_get", operationGroup: "Telemetry", pathPattern: "/metrics"},
				"/readyz":  {name: "Ready", operationGroup: "Probes", pathPattern: "/readyz"},
				"/items":   {name: "ListItems", operationID: "Items_list", operationGroup: "Items", pathPattern: "/items"},
			}

			var seenReqID string
			var handlerLogged bool
			router := &stubRouter[fullRoute]{
				findFn: func(_ string, u *url.URL) (fullRoute, bool) {
					r, ok := routes[u.Path]
					return r, ok
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					seenReqID = ogenslog.GetRequestID(r.Context())
					if r.URL.Query().Get("emit_inner") == "1" {
						ogenslog.GetLogger(r.Context()).InfoContext(r.Context(), "inner-still-works")
						handlerLogged = true
					}
					if r.URL.Path == "/items" && r.URL.Query().Get("empty") == "1" {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					w.WriteHeader(http.StatusOK)
				}),
			}

			wrapped := ogenslog.Wrap(
				router,
				ogenslog.IgnoreOperationID("Health_check"),
				ogenslog.IgnoreOperationGroup("Telemetry"),
				ogenslog.IgnorePathPattern("/readyz"),
				ogenslog.IgnoreMethod("options"),
				ogenslog.IgnoreStatus(http.StatusNoContent),
				ogenslog.WithFilter(func(r *http.Request, _ ogenslog.RouteInfo) bool {
					return r.Header.Get("X-Skip-Log") == ""
				}),
			)

			// Filtered by IgnoreOperationID — still echoes X-Request-ID and enriches inner context logger!
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz?emit_inner=1", nil))
			Expect(rec.Header().Get("X-Request-ID")).NotTo(BeEmpty())
			Expect(seenReqID).To(Equal(rec.Header().Get("X-Request-ID")))
			Expect(handlerLogged).To(BeTrue())
			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["msg"]).To(Equal("inner-still-works"))
			Expect(entries[0]["request_id"]).To(Equal(seenReqID))

			// Filtered by IgnoreOperationGroup, IgnorePathPattern, IgnoreMethod, IgnoreStatus, WithFilter
			capture.Reset()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/readyz", nil))
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodOptions, "/items", nil))
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items?empty=1", nil))
			skipReq := httptest.NewRequest(http.MethodGet, "/items", nil)
			skipReq.Header.Set("X-Skip-Log", "1")
			wrapped.ServeHTTP(httptest.NewRecorder(), skipReq)
			Expect(capture.Entries()).To(BeEmpty())

			// Unfiltered request logs normally
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items", nil))
			Expect(capture.Entries()).To(HaveLen(1))
		})
	})

	Describe("WrapHandler composition & WithFinder", func() {
		It("enriches r.Context() for inner middlewares (including panic recovery) and calls FindPath once", func() {
			traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
			Expect(err).NotTo(HaveOccurred())
			spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
			Expect(err).NotTo(HaveOccurred())
			spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    traceID,
				SpanID:     spanID,
				TraceFlags: trace.FlagsSampled,
			})

			mw := ogenslog.Middleware()
			router := &stubRouter[fullRoute]{
				findFn: func(method string, u *url.URL) (fullRoute, bool) {
					if method == http.MethodPost && u.Path == "/v1/orders" {
						return fullRoute{
							name:           "CreateOrder",
							operationID:    "Orders_create",
							operationGroup: "Orders",
							pathPattern:    "/v1/orders",
						}, true
					}
					return fullRoute{}, false
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("bad") == "1" {
						// Decode error happens before ogen Middleware runs.
						ogenslog.RecordError(r.Context(), errors.New("invalid payload"))
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					req := middleware.Request{
						Context:       r.Context(),
						OperationName: "CreateOrder",
						OperationID:   "Orders_create",
						Raw:           r,
					}
					_, _ = mw(req, func(req middleware.Request) (middleware.Response, error) {
						if r.URL.Query().Get("panic") == "1" {
							panic("handler-explosion")
						}
						ogenslog.GetLogger(req.Context).InfoContext(req.Context, "order created")
						return middleware.Response{}, nil
					})
					w.WriteHeader(http.StatusCreated)
				}),
			}

			var recoverySawReqID string
			recoverMW := func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer func() {
						if rec := recover(); rec != nil {
							recoverySawReqID = ogenslog.GetRequestID(r.Context())
							ogenslog.GetLogger(r.Context()).ErrorContext(r.Context(), "panic recovered")
							ogenslog.RecordPanic(r.Context(), rec, nil)
							w.WriteHeader(http.StatusInternalServerError)
						}
					}()
					next.ServeHTTP(w, r)
				})
			}

			wrapped := ogenslog.WrapHandler(
				recoverMW(router),
				ogenslog.WithFinder(router),
				ogenslog.WithRequestIDGenerator(func() string { return "req-finder-1" }),
			)

			// 1. Normal request with inner ogenslog.Middleware(): FindPath called once, zero duplicate keys
			req := httptest.NewRequest(http.MethodPost, "/v1/orders", nil)
			req = req.WithContext(trace.ContextWithSpanContext(req.Context(), spanCtx))
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusCreated))
			Expect(router.FindCalls()).To(Equal(int64(1)))

			entries := capture.Entries()
			Expect(entries).To(HaveLen(2))
			for _, e := range entries {
				Expect(e["request_id"]).To(Equal("req-finder-1"))
				Expect(mapGroup(e, "tracing")).To(Equal(map[string]any{
					"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
					"span_id":  "00f067aa0ba902b7",
				}))
				Expect(mapGroup(e, "operation")).To(Equal(map[string]any{
					"id":    "Orders_create",
					"group": "Orders",
					"route": "/v1/orders",
				}))
			}

			// 2. Decode/client error before Middleware still carries operation metadata
			capture.Reset()
			router.ResetFindCalls()
			recBad := httptest.NewRecorder()
			wrapped.ServeHTTP(recBad, httptest.NewRequest(http.MethodPost, "/v1/orders?bad=1", nil))

			Expect(recBad.Code).To(Equal(http.StatusBadRequest))
			Expect(router.FindCalls()).To(Equal(int64(1)))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["error"]).To(Equal("invalid payload"))
			Expect(mapGroup(entries[0], "operation")).To(Equal(map[string]any{
				"id":    "Orders_create",
				"group": "Orders",
				"route": "/v1/orders",
			}))

			// 3. Panic recovered by inner middleware sees request_id, enriched logger, and operation
			capture.Reset()
			router.ResetFindCalls()
			recPanic := httptest.NewRecorder()
			panicReq := httptest.NewRequest(http.MethodPost, "/v1/orders?panic=1", nil)
			panicReq = panicReq.WithContext(trace.ContextWithSpanContext(panicReq.Context(), spanCtx))
			wrapped.ServeHTTP(recPanic, panicReq)

			Expect(recPanic.Code).To(Equal(http.StatusInternalServerError))
			Expect(router.FindCalls()).To(Equal(int64(1)))
			Expect(recoverySawReqID).To(Equal("req-finder-1"))

			entries = capture.Entries()
			Expect(entries).To(HaveLen(2))
			Expect(entries[0]["msg"]).To(Equal("panic recovered"))
			Expect(entries[1]["msg"]).To(Equal("Incoming request panicked"))
			Expect(entries[1]["panic_type"]).To(Equal("string"))
			for _, e := range entries {
				Expect(e["request_id"]).To(Equal("req-finder-1"))
				Expect(mapGroup(e, "tracing")).To(Equal(map[string]any{
					"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
					"span_id":  "00f067aa0ba902b7",
				}))
				Expect(mapGroup(e, "operation")).To(Equal(map[string]any{
					"id":    "Orders_create",
					"group": "Orders",
					"route": "/v1/orders",
				}))
			}
		})

		It("applies route-based ignore filters in WrapHandler when WithFinder is set", func() {
			routes := map[string]fullRoute{
				"/healthz": {name: "Health", operationID: "Health_check", operationGroup: "Ops", pathPattern: "/healthz"},
				"/metrics": {name: "Metrics", operationID: "Metrics_get", operationGroup: "Telemetry", pathPattern: "/metrics"},
				"/readyz":  {name: "Ready", operationGroup: "Probes", pathPattern: "/readyz"},
				"/orders":  {name: "ListOrders", operationID: "Orders_list", operationGroup: "Orders", pathPattern: "/orders"},
			}
			router := &stubRouter[fullRoute]{
				findFn: func(_ string, u *url.URL) (fullRoute, bool) {
					r, ok := routes[u.Path]
					return r, ok
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}),
			}

			wrapped := ogenslog.WrapHandler(
				router,
				ogenslog.WithFinder(router),
				ogenslog.IgnoreOperationID("Health_check"),
				ogenslog.IgnoreOperationGroup("Telemetry"),
				ogenslog.IgnorePathPattern("/readyz"),
			)

			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/readyz", nil))
			Expect(capture.Entries()).To(BeEmpty())

			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orders", nil))
			Expect(capture.Entries()).To(HaveLen(1))
			Expect(mapGroup(capture.Entries()[0], "operation")).To(Equal(map[string]any{
				"id":    "Orders_list",
				"group": "Orders",
				"route": "/orders",
			}))
		})

		It("treats untyped nil finders, typed nil finders, and nil Request.URL safely as no-ops", func() {
			var nilRouter *stubRouter[minimalRoute]
			base := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			// Untyped nil finder
			ogenslog.WrapHandler(base, ogenslog.WithFinder[minimalRoute](nil)).
				ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/untyped-nil", nil))
			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]).NotTo(HaveKey("operation"))

			// Typed-nil pointer finder
			capture.Reset()
			ogenslog.WrapHandler(base, ogenslog.WithFinder(nilRouter)).
				ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/typed-nil", nil))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]).NotTo(HaveKey("operation"))

			// Defensive nil r.URL check with Finder configured
			capture.Reset()
			router := &stubRouter[minimalRoute]{handler: base}
			nilURLReq := &http.Request{Method: http.MethodGet, Header: make(http.Header)}
			ogenslog.WrapHandler(router, ogenslog.WithFinder(router)).
				ServeHTTP(httptest.NewRecorder(), nilURLReq)
			Expect(router.FindCalls()).To(Equal(int64(0)))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]).NotTo(HaveKey("operation"))
		})
	})
})
