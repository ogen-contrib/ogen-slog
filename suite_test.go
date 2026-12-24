package ogenslog_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ogen-contrib/ogen-slog"
)

func TestLogger(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ogenslog Suite")
}

// syncBuffer is a concurrency-safe buffer wrapping slog.JSONHandler so every
// test exercises real slog group/attribute serialization and duplicate-key checks.
type logCapture struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	levelVar *slog.LevelVar
	logger   *slog.Logger
}

func newLogCapture() *logCapture {
	lv := &slog.LevelVar{}
	lv.Set(slog.LevelDebug - 8)
	c := &logCapture{
		levelVar: lv,
	}
	handler := slog.NewJSONHandler(&lockedWriter{mu: &c.mu, w: &c.buf}, &slog.HandlerOptions{
		Level: lv,
	})
	c.logger = slog.New(handler)
	return c
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}

func (c *logCapture) Logger() *slog.Logger {
	return c.logger
}

func (c *logCapture) SetLevel(level slog.Level) {
	c.levelVar.Set(level)
}

func (c *logCapture) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf.Reset()
}

func (c *logCapture) Entries() []map[string]any {
	c.mu.Lock()
	raw := c.buf.String()
	c.mu.Unlock()

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	entries := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		assertNoDuplicateJSONKeys([]byte(line))
		var m map[string]any
		Expect(json.Unmarshal([]byte(line), &m)).To(Succeed())
		entries = append(entries, m)
	}
	return entries
}

// assertNoDuplicateJSONKeys parses raw JSON tokens recursively and fails the
// spec if any JSON object contains duplicate keys at the same nesting level.
func assertNoDuplicateJSONKeys(data []byte) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	Expect(err).NotTo(HaveOccurred())
	Expect(tok).To(Equal(json.Delim('{')))
	checkObjectTokens(dec, "")
}

func checkObjectTokens(dec *json.Decoder, path string) {
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		Expect(err).NotTo(HaveOccurred())
		key, ok := keyTok.(string)
		Expect(ok).To(BeTrue())

		fullKey := key
		if path != "" {
			fullKey = path + "." + key
		}
		_, duplicate := seen[key]
		Expect(duplicate).To(BeFalse(), fmt.Sprintf("duplicate JSON log key %q", fullKey))
		seen[key] = struct{}{}

		checkValueToken(dec, fullKey)
	}
	endTok, err := dec.Token()
	Expect(err).NotTo(HaveOccurred())
	Expect(endTok).To(Equal(json.Delim('}')))
}

func checkArrayTokens(dec *json.Decoder, path string) {
	for dec.More() {
		checkValueToken(dec, path+"[]")
	}
	endTok, err := dec.Token()
	Expect(err).NotTo(HaveOccurred())
	Expect(endTok).To(Equal(json.Delim(']')))
}

func checkValueToken(dec *json.Decoder, path string) {
	tok, err := dec.Token()
	Expect(err).NotTo(HaveOccurred())
	if delim, ok := tok.(json.Delim); ok {
		switch delim {
		case '{':
			checkObjectTokens(dec, path)
		case '[':
			checkArrayTokens(dec, path)
		}
	}
}

func mapGroup(m map[string]any, key string) map[string]any {
	val, ok := m[key]
	if !ok || val == nil {
		return nil
	}
	sub, _ := val.(map[string]any)
	return sub
}

// fullRoute models an ogen-generated Route including optional OperationGroup and Summary methods.
type fullRoute struct {
	name           string
	operationID    string
	operationGroup string
	pathPattern    string
	summary        string
}

func (r fullRoute) Name() string           { return r.name }
func (r fullRoute) OperationID() string    { return r.operationID }
func (r fullRoute) OperationGroup() string { return r.operationGroup }
func (r fullRoute) PathPattern() string    { return r.pathPattern }
func (r fullRoute) Summary() string        { return r.summary }

// minimalRoute models a Route without optional OperationGroup or Summary methods.
type minimalRoute struct {
	name        string
	operationID string
	pathPattern string
}

func (r minimalRoute) Name() string        { return r.name }
func (r minimalRoute) OperationID() string { return r.operationID }
func (r minimalRoute) PathPattern() string { return r.pathPattern }

type stubRouter[R ogenslog.Route] struct {
	findFn    func(method string, u *url.URL) (R, bool)
	findCalls atomic.Int64
	handler   http.Handler
}

func (s *stubRouter[R]) FindPath(method string, u *url.URL) (R, bool) {
	s.findCalls.Add(1)
	if s.findFn == nil {
		var zero R
		return zero, false
	}
	return s.findFn(method, u)
}

func (s *stubRouter[R]) FindCalls() int64 {
	return s.findCalls.Load()
}

func (s *stubRouter[R]) ResetFindCalls() {
	s.findCalls.Store(0)
}

func (s *stubRouter[R]) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}
