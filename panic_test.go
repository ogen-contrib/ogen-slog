package ogenslog_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime/debug"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ogen-contrib/ogen-slog"
)

func externalRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			if err, ok := recovered.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(recovered)
			}
			ogenslog.RecordPanic(r.Context(), recovered, debug.Stack())
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"type":"internal","status":500}`))
		}()
		next.ServeHTTP(w, r)
	})
}

var _ = Describe("Panic Coordination", func() {
	var capture *logCapture

	BeforeEach(func() {
		capture = newLogCapture()
	})

	It("logs identically whether recovery is mounted inside Wrap (via RecordPanic) or outside Wrap", func() {
		panickingApp := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			Expect(ogenslog.GetPanic(r.Context())).To(BeNil())
			panic("boom-secret-detail")
		})

		// Order 1: Recovery INSIDE Wrap (Wrap -> externalRecovery -> app)
		insideChain := ogenslog.WrapHandler(
			externalRecovery(panickingApp),
			ogenslog.WithLogger(capture.Logger()),
		)
		recInside := httptest.NewRecorder()
		Expect(func() {
			insideChain.ServeHTTP(recInside, httptest.NewRequest(http.MethodGet, "/inside", nil))
		}).NotTo(Panic())
		Expect(recInside.Code).To(Equal(http.StatusInternalServerError))

		insideEntries := capture.Entries()
		Expect(insideEntries).To(HaveLen(1))
		inEntry := insideEntries[0]
		Expect(inEntry["level"]).To(Equal("ERROR"))
		Expect(inEntry["msg"]).To(Equal("Incoming request panicked"))
		Expect(inEntry["panic_type"]).To(Equal("string"))
		Expect(inEntry).NotTo(HaveKey("panic"))
		Expect(inEntry).NotTo(HaveKey("stack"))
		Expect(mapGroup(inEntry, "response")["status"]).To(BeEquivalentTo(500))

		// Order 2: Recovery OUTSIDE Wrap (externalRecovery -> Wrap -> app)
		capture.Reset()
		outsideChain := externalRecovery(ogenslog.WrapHandler(
			panickingApp,
			ogenslog.WithLogger(capture.Logger()),
		))
		recOutside := httptest.NewRecorder()
		Expect(func() {
			outsideChain.ServeHTTP(recOutside, httptest.NewRequest(http.MethodGet, "/outside", nil))
		}).NotTo(Panic())
		Expect(recOutside.Code).To(Equal(http.StatusInternalServerError))

		outsideEntries := capture.Entries()
		Expect(outsideEntries).To(HaveLen(1))
		outEntry := outsideEntries[0]
		Expect(outEntry["level"]).To(Equal("ERROR"))
		Expect(outEntry["msg"]).To(Equal("Incoming request panicked"))
		Expect(outEntry["panic_type"]).To(Equal("string"))
		Expect(outEntry).NotTo(HaveKey("panic"))
		Expect(outEntry).NotTo(HaveKey("stack"))
		Expect(mapGroup(outEntry, "response")["status"]).To(BeEquivalentTo(500))
	})

	It("includes panic value and stack trace only when WithPanic and WithStack are enabled", func() {
		var capturedPanic *ogenslog.Panic
		inner := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			panic(errors.New("db-explosion"))
		})

		checkPanicMiddleware := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r)
				capturedPanic = ogenslog.GetPanic(r.Context())
			})
		}

		chain := ogenslog.WrapHandler(
			checkPanicMiddleware(externalRecovery(inner)),
			ogenslog.WithLogger(capture.Logger()),
			ogenslog.WithPanic(true),
			ogenslog.WithStack(true),
		)

		chain.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/panic", nil))

		Expect(capturedPanic).NotTo(BeNil())
		Expect(capturedPanic.Type).To(Equal("*errors.errorString"))
		Expect(capturedPanic.Stack).NotTo(BeEmpty())

		entries := capture.Entries()
		Expect(entries).To(HaveLen(1))
		Expect(entries[0]["panic_type"]).To(Equal("*errors.errorString"))
		Expect(entries[0]["panic"]).To(Equal("db-explosion"))
		Expect(entries[0]["stack"]).To(ContainSubstring("runtime/debug.Stack"))
	})

	It("preserves an already-written HTTP status when a panic occurs mid-stream", func() {
		chain := externalRecovery(ogenslog.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte("partial"))
				panic("stream-interrupted")
			}),
			ogenslog.WithLogger(capture.Logger()),
		))

		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/stream", nil))

		entries := capture.Entries()
		Expect(entries).To(HaveLen(1))
		Expect(entries[0]["level"]).To(Equal("ERROR"))
		Expect(entries[0]["msg"]).To(Equal("Incoming request panicked"))
		Expect(entries[0]["panic_type"]).To(Equal("string"))
		Expect(mapGroup(entries[0], "response")["status"]).To(BeEquivalentTo(http.StatusAccepted))
	})

	It("respects http.ErrAbortHandler (direct and wrapped) by re-panicking without logging", func() {
		direct := ogenslog.WrapHandler(
			http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				panic(http.ErrAbortHandler)
			}),
			ogenslog.WithLogger(capture.Logger()),
		)
		Expect(func() {
			direct.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/abort", nil))
		}).To(PanicWith(http.ErrAbortHandler))
		Expect(capture.Entries()).To(BeEmpty())

		wrappedAbort := fmt.Errorf("proxy abort: %w", http.ErrAbortHandler)
		wrappedHandler := ogenslog.WrapHandler(
			http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				panic(wrappedAbort)
			}),
			ogenslog.WithLogger(capture.Logger()),
		)
		Expect(func() {
			wrappedHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/abort-wrapped", nil))
		}).To(PanicWith(wrappedAbort))
		Expect(capture.Entries()).To(BeEmpty())
	})

	It("preserves panic propagation even when the request is filtered out", func() {
		filtered := ogenslog.WrapHandler(
			http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				panic("filtered-panic")
			}),
			ogenslog.WithLogger(capture.Logger()),
			ogenslog.IgnoreMethod(http.MethodGet),
		)

		Expect(func() {
			filtered.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/skip", nil))
		}).To(PanicWith("filtered-panic"))
		Expect(capture.Entries()).To(BeEmpty())
	})
})
