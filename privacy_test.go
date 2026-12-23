package ogenslog_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ogen-contrib/ogen-slog"
)

type errAfterBytesReader struct {
	data []byte
	pos  int
	err  error
}

func (r *errAfterBytesReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

var _ = Describe("Privacy Defaults & Opt-In Fields", func() {
	var capture *logCapture

	BeforeEach(func() {
		capture = newLogCapture()
	})

	It("omits all high-cardinality and sensitive HTTP fields by default", func() {
		router := &stubRouter[fullRoute]{
			findFn: func(_ string, _ *url.URL) (fullRoute, bool) {
				return fullRoute{
					name:        "GetSecret",
					operationID: "Secrets_get",
					pathPattern: "/v1/secrets/{secret_id}",
				}, true
			},
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Set-Cookie", "sid=topsecret")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"token":"sensitive-response"}`))
			}),
		}

		wrapped := ogenslog.Wrap(router, ogenslog.WithLogger(capture.Logger()))
		req := httptest.NewRequest(http.MethodPost, "https://api.example.com/v1/secrets/my-raw-id?api_key=12345", strings.NewReader(`{"password":"123"}`))
		req.RemoteAddr = "198.51.100.7:43210"
		req.Header.Set("Referer", "https://portal.example.com/private")
		req.Header.Set("User-Agent", "TestAgent/1.0")
		req.Header.Set("Authorization", "Bearer super-secret-jwt")

		wrapped.ServeHTTP(httptest.NewRecorder(), req)

		entries := capture.Entries()
		Expect(entries).To(HaveLen(1))

		reqGroup := mapGroup(entries[0], "request")
		Expect(reqGroup).To(Equal(map[string]any{
			"method": "POST",
			"length": float64(len(`{"password":"123"}`)),
		}))
		Expect(reqGroup).NotTo(HaveKey("path"))
		Expect(reqGroup).NotTo(HaveKey("query"))
		Expect(reqGroup).NotTo(HaveKey("referer"))
		Expect(reqGroup).NotTo(HaveKey("user_agent"))
		Expect(reqGroup).NotTo(HaveKey("ip"))
		Expect(reqGroup).NotTo(HaveKey("host"))
		Expect(reqGroup).NotTo(HaveKey("headers"))
		Expect(reqGroup).NotTo(HaveKey("body"))

		respGroup := mapGroup(entries[0], "response")
		Expect(respGroup).NotTo(HaveKey("headers"))
		Expect(respGroup).NotTo(HaveKey("body"))
	})

	It("includes opted-in fields, redacts default + extra sensitive headers, and caps body bytes", func() {
		fullPayload := "0123456789abcdefghijklmnopqrstuvwxyz"
		fullResp := "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

		var handlerReadBody string
		handler := ogenslog.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				Expect(err).NotTo(HaveOccurred())
				handlerReadBody = string(b)

				w.Header().Set("Set-Cookie", "session=secret-cookie")
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(fullResp[:10]))
				_, _ = w.Write([]byte(fullResp[10:]))
			}),
			ogenslog.WithLogger(capture.Logger()),
			ogenslog.WithPath(true),
			ogenslog.WithQuery(true),
			ogenslog.WithReferer(true),
			ogenslog.WithUserAgent(true),
			ogenslog.WithRemoteIP(true),
			ogenslog.WithHost(true),
			ogenslog.WithRequestHeaders(true),
			ogenslog.WithResponseHeaders(true),
			ogenslog.RedactHeaders("X-Tenant-Secret"),
			ogenslog.WithRequestBody(true),
			ogenslog.WithResponseBody(true),
			ogenslog.WithMaxBodyBytes(16),
		)

		req := httptest.NewRequest(http.MethodPost, "https://api.example.com/v1/echo?page=2", strings.NewReader(fullPayload))
		req.RemoteAddr = "203.0.113.42:55123"
		req.Header.Set("Referer", "https://app.example.com")
		req.Header.Set("User-Agent", "OgenClient/2.0")
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Proxy-Authorization", "Basic secret")
		req.Header.Set("Cookie", "a=b")
		req.Header.Set("X-Api-Key", "key-123")
		req.Header.Set("X-Csrf-Token", "csrf-123")
		req.Header.Set("X-Tenant-Secret", "tenant-xyz")
		req.Header.Set("X-Public", "visible")
		req.Header.Add("Accept", "application/json")
		req.Header.Add("Accept", "text/plain")

		handler.ServeHTTP(httptest.NewRecorder(), req)

		// Handler must still receive the entire un-truncated request stream.
		Expect(handlerReadBody).To(Equal(fullPayload))

		entries := capture.Entries()
		Expect(entries).To(HaveLen(1))

		reqGroup := mapGroup(entries[0], "request")
		Expect(reqGroup["path"]).To(Equal("/v1/echo"))
		Expect(reqGroup["query"]).To(Equal("page=2"))
		Expect(reqGroup["referer"]).To(Equal("https://app.example.com"))
		Expect(reqGroup["user_agent"]).To(Equal("OgenClient/2.0"))
		Expect(reqGroup["ip"]).To(Equal("203.0.113.42"))
		Expect(reqGroup["host"]).To(Equal("api.example.com"))
		Expect(reqGroup["body"]).To(Equal(fullPayload[:16]))

		reqHeaders := mapGroup(reqGroup, "headers")
		Expect(reqHeaders["authorization"]).To(Equal(ogenslog.RedactedValue))
		Expect(reqHeaders["proxy-authorization"]).To(Equal(ogenslog.RedactedValue))
		Expect(reqHeaders["cookie"]).To(Equal(ogenslog.RedactedValue))
		Expect(reqHeaders["x-api-key"]).To(Equal(ogenslog.RedactedValue))
		Expect(reqHeaders["x-csrf-token"]).To(Equal(ogenslog.RedactedValue))
		Expect(reqHeaders["x-tenant-secret"]).To(Equal(ogenslog.RedactedValue))
		Expect(reqHeaders["x-public"]).To(Equal("visible"))
		Expect(reqHeaders["accept"]).To(Equal([]any{"application/json", "text/plain"}))

		respGroup := mapGroup(entries[0], "response")
		Expect(respGroup["body"]).To(Equal(fullResp[:16]))
		respHeaders := mapGroup(respGroup, "headers")
		Expect(respHeaders["set-cookie"]).To(Equal(ogenslog.RedactedValue))
		Expect(respHeaders["content-type"]).To(Equal("text/plain"))
	})

	It("supports WithHeaderRedactor, bare RemoteAddr without port, unread bodies, negative MaxBodyBytes, and body read errors", func() {
		handler := ogenslog.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				// Intentionally do not read r.Body (e.g. early 404/415 rejection).
				w.WriteHeader(http.StatusUnsupportedMediaType)
			}),
			ogenslog.WithLogger(capture.Logger()),
			ogenslog.WithRemoteIP(true),
			ogenslog.WithRequestHeaders(true),
			ogenslog.WithHeaderRedactor(func(key string, values []string) any {
				if strings.EqualFold(key, "X-Mask-Len") {
					return len(values[0])
				}
				return values[0]
			}),
			ogenslog.WithRequestBody(true),
			ogenslog.WithMaxBodyBytes(5),
		)

		req := httptest.NewRequest(http.MethodPost, "/early-reject", strings.NewReader("hello-world"))
		req.RemoteAddr = "192.0.2.99" // No port
		req.Header.Set("X-Mask-Len", "secret123")
		handler.ServeHTTP(httptest.NewRecorder(), req)

		entries := capture.Entries()
		Expect(entries).To(HaveLen(1))
		reqGroup := mapGroup(entries[0], "request")
		Expect(reqGroup["ip"]).To(Equal("192.0.2.99"))
		Expect(reqGroup["body"]).To(Equal("hello"))
		Expect(mapGroup(reqGroup, "headers")["x-mask-len"]).To(BeEquivalentTo(9))

		// Negative WithMaxBodyBytes clamps to 0; stream error during peek propagates to handler Read.
		capture.Reset()
		boom := errors.New("broken stream")
		errHandler := ogenslog.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, readErr := io.ReadAll(r.Body)
				Expect(readErr).To(MatchError(boom))
				w.WriteHeader(http.StatusBadRequest)
			}),
			ogenslog.WithLogger(capture.Logger()),
			ogenslog.WithRequestBody(true),
			ogenslog.WithMaxBodyBytes(64),
		)
		brokenReq := httptest.NewRequest(http.MethodPost, "/broken", io.NopCloser(&errAfterBytesReader{
			data: []byte("abc"),
			err:  boom,
		}))
		errHandler.ServeHTTP(httptest.NewRecorder(), brokenReq)
		Expect(mapGroup(capture.Entries()[0], "request")["body"]).To(Equal("abc"))

		capture.Reset()
		zeroCapHandler := ogenslog.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(data)).To(Equal("still-readable"))
				w.WriteHeader(http.StatusOK)
			}),
			ogenslog.WithLogger(capture.Logger()),
			ogenslog.WithRequestBody(true),
			ogenslog.WithMaxBodyBytes(-1),
		)
		zeroCapHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/zero", strings.NewReader("still-readable")))
		Expect(mapGroup(capture.Entries()[0], "request")["body"]).To(Equal(""))
	})
})
