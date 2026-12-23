package ogenslog

import (
	"bytes"
	"io"
	"net/http"
)

type responseWriter struct {
	http.ResponseWriter
	status       int
	wroteHeader  bool
	bytesWritten int64
	captureBody  bool
	maxBodyBytes int
	bodyBuf      bytes.Buffer
}

func newResponseWriter(w http.ResponseWriter, captureBody bool, maxBodyBytes int) *responseWriter {
	return &responseWriter{
		ResponseWriter: w,
		captureBody:    captureBody,
		maxBodyBytes:   maxBodyBytes,
	}
}

func (w *responseWriter) WriteHeader(statusCode int) {
	if statusCode >= 100 && statusCode <= 199 {
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}
	if !w.wroteHeader {
		w.status = statusCode
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	if w.captureBody && w.maxBodyBytes > 0 {
		if rem := w.maxBodyBytes - w.bodyBuf.Len(); rem > 0 {
			_, _ = w.bodyBuf.Write(b[:min(len(b), rem)])
		}
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytesWritten += int64(n)
	return n, err
}

func (w *responseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *responseWriter) finalStatus(panicked bool) int {
	if w.wroteHeader {
		return w.status
	}
	if panicked {
		return http.StatusInternalServerError
	}
	return http.StatusOK
}

func (w *responseWriter) capturedBody() string {
	return w.bodyBuf.String()
}

type requestBodyTracker struct {
	orig      io.ReadCloser
	peeked    []byte
	offset    int
	peekErr   error
	hasPeeked bool
	bytesRead int64
}

func wrapRequestBody(r *http.Request, captureBody bool, maxBodyBytes int) *requestBodyTracker {
	if r == nil || r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	if !captureBody && r.ContentLength >= 0 {
		return nil
	}

	tracker := &requestBodyTracker{
		orig: r.Body,
	}
	if captureBody {
		tracker.hasPeeked = true
		if maxBodyBytes > 0 {
			buf := make([]byte, maxBodyBytes)
			n, err := io.ReadFull(r.Body, buf)
			tracker.peeked = buf[:n]
			tracker.bytesRead = int64(n)
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				tracker.peekErr = err
			}
		}
	}
	r.Body = tracker
	return tracker
}

func (t *requestBodyTracker) Read(p []byte) (int, error) {
	if t.hasPeeked && t.offset < len(t.peeked) {
		n := copy(p, t.peeked[t.offset:])
		t.offset += n
		return n, nil
	}
	if t.peekErr != nil {
		err := t.peekErr
		t.peekErr = nil
		return 0, err
	}
	n, err := t.orig.Read(p)
	t.bytesRead += int64(n)
	return n, err
}

func (t *requestBodyTracker) Close() error {
	return t.orig.Close()
}

func (t *requestBodyTracker) requestLength(contentLength int64) int64 {
	if contentLength >= 0 {
		return contentLength
	}
	if t == nil {
		return 0
	}
	return t.bytesRead
}

func (t *requestBodyTracker) capturedBody() string {
	if t == nil || !t.hasPeeked {
		return ""
	}
	return string(t.peeked)
}
