package reverseproxy

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

type recordingAccessLogger struct {
	loggedRequests int
	loggedErrors   int
}

func (l *recordingAccessLogger) LogRequest(*http.Request, *http.Response) {
	l.loggedRequests++
}

func (l *recordingAccessLogger) LogError(*http.Request, error) {
	l.loggedErrors++
}

func (l *recordingAccessLogger) ShouldLog(*http.Request, *http.Response) bool {
	return true
}

func (l *recordingAccessLogger) Close() error {
	return nil
}

func TestProxyClosedSocketLogging(t *testing.T) {
	previous := log.Logger
	defer func() { log.Logger = previous }()
	var output bytes.Buffer
	log.Logger = zerolog.New(&output).Level(zerolog.ErrorLevel)
	req := httptest.NewRequest(http.MethodGet, "/api/stream", nil)
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	err := &net.OpError{Op: "read", Net: "tcp", Err: net.ErrClosed}
	p := &ReverseProxy{}
	p.errorHandler(httptest.NewRecorder(), req.WithContext(ctx), err, false)
	if output.Len() != 0 {
		t.Fatalf("logged canceled read: %s", output.String())
	}
	p.errorHandler(httptest.NewRecorder(), req, err, false)
	if !bytes.Contains(output.Bytes(), []byte("http proxy error")) {
		t.Fatal("missing live request failure")
	}
}

func TestReverseProxyWithOnTransportErrorHandled(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("dial tcp: connect: connection refused")
	rp := newTestReverseProxy(t, errorTransport{err: wantErr})
	logger := &recordingAccessLogger{}
	rp.AccessLogger = logger

	var gotErr error
	req := httptest.NewRequest(http.MethodGet, "http://proxy.local/", nil)
	req = req.WithContext(WithOnTransportError(req.Context(), func(err error) bool {
		gotErr = err
		return true
	}))
	rec := httptest.NewRecorder()

	rp.ServeHTTP(rec, req)

	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("callback err = %v, want %v", gotErr, wantErr)
	}
	if rec.Flushed || rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Fatalf("expected empty response when callback handles transport error, got code=%d headers=%v body=%q", rec.Code, rec.Header(), rec.Body.String())
	}
	if logger.loggedErrors != 0 || logger.loggedRequests != 0 {
		t.Fatalf("expected no access log entries, got requests=%d errors=%d", logger.loggedRequests, logger.loggedErrors)
	}
}

func TestReverseProxyWithOnTransportErrorUnhandledFallsThrough(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("dial tcp: connect: connection refused")
	rp := newTestReverseProxy(t, errorTransport{err: wantErr})

	called := false
	req := httptest.NewRequest(http.MethodGet, "http://proxy.local/", nil)
	req = req.WithContext(WithOnTransportError(req.Context(), func(err error) bool {
		called = true
		return false
	}))
	rec := httptest.NewRecorder()

	rp.ServeHTTP(rec, req)

	if !called {
		t.Fatal("expected callback to be invoked")
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status code = %d, want %d", rec.Code, http.StatusBadGateway)
	}
}

type earlyHintsThenErrorTransport struct {
	err error
}

func (t earlyHintsThenErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.Got1xxResponse != nil {
		_ = trace.Got1xxResponse(http.StatusEarlyHints, textproto.MIMEHeader{
			"Link": {"</style.css>; rel=preload; as=style"},
		})
	}
	return nil, t.err
}

func TestReverseProxyWithOnTransportErrorSkippedAfter1xx(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("unexpected EOF after 103")
	rp := newTestReverseProxy(t, earlyHintsThenErrorTransport{err: wantErr})

	called := false
	req := httptest.NewRequest(http.MethodPost, "http://proxy.local/", nil)
	req.Header.Set("Expect", "100-continue")
	req = req.WithContext(WithOnTransportError(req.Context(), func(err error) bool {
		called = true
		return true
	}))
	rec := httptest.NewRecorder()

	rp.ServeHTTP(rec, req)

	if called {
		t.Fatal("expected callback to be skipped after 1xx response was forwarded")
	}
}
