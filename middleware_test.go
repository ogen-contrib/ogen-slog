package ogenslog_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/ogen-go/ogen/middleware"
	"github.com/ogen-go/ogen/openapi"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ogen-contrib/ogen-slog"
)

type sampleParams struct {
	ItemID string `json:"item_id"`
}

type sampleInput struct {
	Name   string `json:"name"`
	Secret string `json:"secret"`
}

type sampleOutput struct {
	ID string `json:"id"`
}

type warnDomainError struct {
	msg string
}

func (e warnDomainError) Error() string     { return e.msg }
func (e warnDomainError) Level() slog.Level { return slog.LevelWarn }

var _ = Describe("ogen Middleware (Paired & Standalone)", func() {
	var capture *logCapture

	BeforeEach(func() {
		capture = newLogCapture()
	})

	Describe("paired inside Wrap", func() {
		It("attaches typed params, typed body, typed response, and raw handler error into ONE unified log record", func() {
			mw := ogenslog.Middleware()
			handlerErr := errors.New("db constraint violation")

			router := &stubRouter[fullRoute]{
				findFn: func(_ string, _ *url.URL) (fullRoute, bool) {
					return fullRoute{
						name:           "UpdateItem",
						operationID:    "Items_update",
						operationGroup: "Items",
						pathPattern:    "/v1/items/{item_id}",
					}, true
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					shouldFail := r.URL.Query().Get("fail") == "1"
					ogenReq := middleware.Request{
						Context:       r.Context(),
						OperationName: "UpdateItem",
						OperationID:   "Items_update",
						ParamsStruct:  sampleParams{ItemID: "item-1"},
						Body:          sampleInput{Name: "Widget", Secret: "top-secret"},
						Raw:           r,
					}
					_, err := mw(ogenReq, func(req middleware.Request) (middleware.Response, error) {
						if shouldFail {
							return middleware.Response{}, handlerErr
						}
						ogenslog.AddAttrs(req.Context, slog.String("source", "ogen-handler"))
						return middleware.Response{Type: sampleOutput{ID: "item-1"}}, nil
					})
					if err != nil {
						w.WriteHeader(http.StatusConflict)
						return
					}
					w.WriteHeader(http.StatusOK)
				}),
			}

			wrapped := ogenslog.Wrap(
				router,
				ogenslog.WithLogger(capture.Logger()),
				ogenslog.WithParams(true),
				ogenslog.WithTypedBody(true),
				ogenslog.WithTypedResponse(true),
				ogenslog.WithRedactor(func(v any) any {
					if in, ok := v.(sampleInput); ok {
						in.Secret = ogenslog.RedactedValue
						return in
					}
					return v
				}),
			)

			// Success request -> single unified log with params, redacted typed_body, and response.typed_body
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPatch, "/v1/items/item-1", nil))
			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["source"]).To(Equal("ogen-handler"))

			reqGroup := mapGroup(entries[0], "request")
			Expect(mapGroup(reqGroup, "params")["item_id"]).To(Equal("item-1"))
			Expect(mapGroup(reqGroup, "typed_body")).To(Equal(map[string]any{
				"name":   "Widget",
				"secret": ogenslog.RedactedValue,
			}))
			Expect(mapGroup(mapGroup(entries[0], "response"), "typed_body")).To(Equal(map[string]any{
				"id": "item-1",
			}))

			// Error request -> single unified log with raw handler error and no response.typed_body
			capture.Reset()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPatch, "/v1/items/item-1?fail=1", nil))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["level"]).To(Equal("WARN"))
			Expect(entries[0]["error"]).To(Equal("db constraint violation"))
			Expect(mapGroup(entries[0], "response")).NotTo(HaveKey("typed_body"))
		})

		It("backfills operation metadata into context logger and access log when paired inside WrapHandler (webhooks)", func() {
			mw := ogenslog.Middleware(ogenslog.WithParams(true))

			webhookHTTP := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ogenReq := middleware.Request{
					Context:          r.Context(),
					OperationName:    "ItemCreatedWebhook",
					OperationID:      "Webhooks_itemCreated",
					OperationSummary: "Item created event",
					Params: middleware.Parameters{
						{Name: "X-Signature", In: openapi.LocationHeader}: "sig-abc",
					},
					Raw: r,
				}
				_, err := mw(ogenReq, func(req middleware.Request) (middleware.Response, error) {
					// Inside the webhook handler, GetLogger(ctx) now carries operation.id!
					ogenslog.GetLogger(req.Context).InfoContext(req.Context, "processing webhook")
					return middleware.Response{}, nil
				})
				Expect(err).NotTo(HaveOccurred())
				w.WriteHeader(http.StatusNoContent)
			})

			wrapped := ogenslog.WrapHandler(webhookHTTP, ogenslog.WithLogger(capture.Logger()))
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/webhooks/item", nil))

			// Both logs carry operation.id without duplicate JSON keys!
			entries := capture.Entries()
			Expect(entries).To(HaveLen(2))
			Expect(entries[0]["msg"]).To(Equal("processing webhook"))
			Expect(mapGroup(entries[0], "operation")).To(Equal(map[string]any{
				"id": "Webhooks_itemCreated",
			}))
			Expect(entries[1]["msg"]).To(Equal("Incoming request"))
			Expect(mapGroup(entries[1], "operation")).To(Equal(map[string]any{
				"id": "Webhooks_itemCreated",
			}))
			Expect(mapGroup(entries[1], "request")).To(HaveKey("params"))

			// IgnoreOperationID on WrapHandler also filters backfilled webhook operations!
			capture.Reset()
			filtered := ogenslog.WrapHandler(
				webhookHTTP,
				ogenslog.WithLogger(capture.Logger()),
				ogenslog.IgnoreOperationID("Webhooks_itemCreated"),
			)
			filtered.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/webhooks/item", nil))
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1)) // Only the inner handler log, access log suppressed!
			Expect(entries[0]["msg"]).To(Equal("processing webhook"))
		})
	})

	Describe("standalone Middleware (without outer Wrap)", func() {
		It("logs operations like an RPC interceptor and honors slog.Leveler on direct and wrapped errors", func() {
			mw := ogenslog.Middleware(
				ogenslog.WithLogger(capture.Logger()),
				ogenslog.WithParams(true),
				ogenslog.WithTypedBody(true),
				ogenslog.WithTypedResponse(true),
				ogenslog.WithRequestBody(true),
				ogenslog.WithMaxBodyBytes(4),
			)

			// 1. Success without Raw http.Request
			rawReq := middleware.Request{
				Context:       context.Background(),
				OperationName: "CreateItem",
				OperationID:   "Items_create",
				ParamsStruct:  sampleParams{ItemID: "42"},
				Body:          sampleInput{Name: "Gear"},
			}
			resp, err := mw(rawReq, func(req middleware.Request) (middleware.Response, error) {
				Expect(ogenslog.GetRequestID(req.Context)).NotTo(BeEmpty())
				ogenslog.GetLogger(req.Context).InfoContext(req.Context, "standalone-inner")
				return middleware.Response{Type: sampleOutput{ID: "42"}}, nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Type).To(Equal(sampleOutput{ID: "42"}))

			entries := capture.Entries()
			Expect(entries).To(HaveLen(2))
			Expect(entries[0]["msg"]).To(Equal("standalone-inner"))
			Expect(entries[1]["level"]).To(Equal("INFO"))
			Expect(entries[1]["msg"]).To(Equal("Incoming request"))
			Expect(mapGroup(entries[1], "operation")["id"]).To(Equal("Items_create"))
			Expect(mapGroup(entries[1], "request")).To(HaveKey("params"))
			Expect(mapGroup(entries[1], "request")).To(HaveKey("typed_body"))
			Expect(mapGroup(entries[1], "response")).To(HaveKey("latency"))
			Expect(mapGroup(entries[1], "response")).To(HaveKey("typed_body"))
			Expect(mapGroup(entries[1], "response")).NotTo(HaveKey("status"))

			// 2. Wrapped slog.Leveler error -> WARN level + client error message, with Raw request & RawBody
			capture.Reset()
			httpReq := httptest.NewRequest(http.MethodPost, "/v1/items", nil)
			httpReq.ContentLength = -1
			httpReq.Header.Set("X-Request-ID", "standalone-req-99")
			wrappedWarnErr := fmt.Errorf("validation failed: %w", warnDomainError{msg: "bad display_name"})

			_, err = mw(middleware.Request{
				OperationName: "CreateItem",
				OperationID:   "Items_create",
				RawBody:       []byte("abcdef"),
				Raw:           httpReq,
			}, func(_ middleware.Request) (middleware.Response, error) {
				return middleware.Response{}, wrappedWarnErr
			})
			Expect(err).To(MatchError(wrappedWarnErr))

			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["level"]).To(Equal("WARN"))
			Expect(entries[0]["msg"]).To(Equal("Incoming request with client error"))
			Expect(entries[0]["request_id"]).To(Equal("standalone-req-99"))
			Expect(entries[0]["error"]).To(ContainSubstring("bad display_name"))
			Expect(mapGroup(entries[0], "request")["body"]).To(Equal("abcd"))
			Expect(mapGroup(entries[0], "request")["length"]).To(BeEquivalentTo(6))

			// 3. Non-Leveler error -> ERROR level + server error message
			capture.Reset()
			_, _ = mw(middleware.Request{
				Context:       context.Background(),
				OperationName: "CreateItem",
			}, func(_ middleware.Request) (middleware.Response, error) {
				return middleware.Response{}, errors.New("unexpected failure")
			})
			entries = capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["level"]).To(Equal("ERROR"))
			Expect(entries[0]["msg"]).To(Equal("Incoming request with server error"))
		})

		It("logs panics, respects http.ErrAbortHandler, and honors filters in standalone mode", func() {
			mw := ogenslog.Middleware(
				ogenslog.WithLogger(capture.Logger()),
				ogenslog.WithPanic(true),
				ogenslog.IgnoreOperationID("Ignored_op"),
			)

			// Filtered standalone call emits no log
			_, err := mw(middleware.Request{
				Context:       context.Background(),
				OperationName: "IgnoredOp",
				OperationID:   "Ignored_op",
			}, func(_ middleware.Request) (middleware.Response, error) {
				return middleware.Response{}, nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(capture.Entries()).To(BeEmpty())

			// http.ErrAbortHandler re-panics without logging
			Expect(func() {
				_, _ = mw(middleware.Request{
					Context:       context.Background(),
					OperationName: "AbortOp",
				}, func(_ middleware.Request) (middleware.Response, error) {
					panic(http.ErrAbortHandler)
				})
			}).To(PanicWith(http.ErrAbortHandler))
			Expect(capture.Entries()).To(BeEmpty())

			// Real panic logs once at ERROR and re-panics
			Expect(func() {
				_, _ = mw(middleware.Request{
					Context:       context.Background(),
					OperationName: "CrashOp",
					OperationID:   "Crash_op",
				}, func(_ middleware.Request) (middleware.Response, error) {
					panic("standalone-crash")
				})
			}).To(PanicWith("standalone-crash"))

			entries := capture.Entries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0]["level"]).To(Equal("ERROR"))
			Expect(entries[0]["msg"]).To(Equal("Incoming request panicked"))
			Expect(entries[0]["panic_type"]).To(Equal("string"))
			Expect(entries[0]["panic"]).To(Equal("standalone-crash"))
		})
	})
})
