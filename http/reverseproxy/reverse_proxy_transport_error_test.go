package reverseproxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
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
