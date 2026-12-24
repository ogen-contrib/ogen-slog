package ogenslog_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime/debug"

	"github.com/ogen-go/ogen/middleware"

	"github.com/ogen-contrib/ogen-slog"
)

type exampleRoute struct {
	name, id, group, pattern string
}

func (r exampleRoute) Name() string           { return r.name }
func (r exampleRoute) OperationID() string    { return r.id }
func (r exampleRoute) OperationGroup() string { return r.group }
func (r exampleRoute) PathPattern() string    { return r.pattern }

type exampleServer struct {
	mw middleware.Middleware
}

func (s *exampleServer) FindPath(method string, u *url.URL) (exampleRoute, bool) {
	if method == http.MethodGet && u.Path == "/v1/items/42" {
		return exampleRoute{
			name:    "GetItem",
			id:      "Items_get",
			group:   "Items",
			pattern: "/v1/items/{item_id}",
		}, true
	}
	return exampleRoute{}, false
}

func (s *exampleServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	req := middleware.Request{
		Context:       r.Context(),
		OperationName: "GetItem",
		OperationID:   "Items_get",
		Raw:           r,
	}
	_, _ = s.mw(req, func(req middleware.Request) (middleware.Response, error) {
		ogenslog.GetLogger(req.Context).InfoContext(req.Context, "loaded item")
		return middleware.Response{}, nil
	})
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"id":"42"}`))
}

func deterministicLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey || a.Key == "latency" {
				return slog.Attr{}
			}
			return a
		},
	}))
}

func ExampleWrap() {
	logger := deterministicLogger()
	srv := &exampleServer{
		mw: ogenslog.Middleware(),
	}

	handler := ogenslog.Wrap(
		srv,
		ogenslog.WithLogger(logger),
		ogenslog.WithRequestIDGenerator(func() string { return "req-001" }),
	)

	req := httptest.NewRequest(http.MethodGet, "/v1/items/42", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	// Output:
	// level=INFO msg="loaded item" request_id=req-001 operation.id=Items_get operation.group=Items operation.route=/v1/items/{item_id}
	// level=INFO msg="Incoming request" request_id=req-001 operation.id=Items_get operation.group=Items operation.route=/v1/items/{item_id} request.method=GET request.length=0 response.status=200 response.length=11
}

func ExampleRecordPanic() {
	logger := deterministicLogger()

	recoverMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if recovered := recover(); recovered != nil {
					ogenslog.RecordPanic(r.Context(), recovered, debug.Stack())
					w.WriteHeader(http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}

	handler := ogenslog.WrapHandler(
		recoverMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			panic("unexpected nil pointer")
		})),
		ogenslog.WithLogger(logger),
		ogenslog.WithRequestID(false),
	)

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/boom", nil))

	// Output:
	// level=ERROR msg="Incoming request panicked" request.method=GET request.length=0 response.status=500 response.length=0 panic_type=string
}

func ExampleWithFinder() {
	logger := deterministicLogger()
	srv := &exampleServer{
		mw: ogenslog.Middleware(),
	}

	recoverMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if recovered := recover(); recovered != nil {
					ogenslog.RecordPanic(r.Context(), recovered, debug.Stack())
					w.WriteHeader(http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}

	handler := ogenslog.WrapHandler(
		recoverMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			panic("unexpected nil pointer")
		})),
		ogenslog.WithFinder(srv),
		ogenslog.WithLogger(logger),
		ogenslog.WithRequestIDGenerator(func() string { return "req-002" }),
	)

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/items/42", nil))

	// Output:
	// level=ERROR msg="Incoming request panicked" request_id=req-002 operation.id=Items_get operation.group=Items operation.route=/v1/items/{item_id} request.method=GET request.length=0 response.status=500 response.length=0 panic_type=string
}
