package server

import (
	"bytes"
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"syscall"

	"github.com/quic-go/quic-go/http3"
	"github.com/rs/zerolog"
	slogzerolog "github.com/samber/slog-zerolog/v2"
	httputils "github.com/yusing/goutils/http"
	"github.com/yusing/goutils/http/httpheaders"
)

func advertiseHTTP3(handler http.Handler, h3 *http3.Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor < 3 {
			err := h3.SetQUICHeaders(w.Header())
			if err != nil {
				switch {
				case errors.Is(err, context.Canceled),
					errors.Is(err, syscall.EPIPE),
					errors.Is(err, syscall.ECONNRESET):
					return
				}
				httputils.LogError(r, err.Error())
				if httpheaders.IsWebsocket(r.Header) {
					return
				}
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}
		}
		handler.ServeHTTP(w, r)
	})
}

func proto[Server httpServer](srv Server) string {
	var proto string
	switch src := any(srv).(type) {
	case *http.Server:
		if src.TLSConfig == nil {
			proto = "http"
		} else {
			proto = "https"
		}
	case *http3.Server:
		proto = "h3"
	}
	return proto
}

func addr[Server httpServer](srv Server) string {
	var addr string
	switch src := any(srv).(type) {
	case *http.Server:
		addr = src.Addr
	case *http3.Server:
		addr = src.Addr
	}
	return addr
}

func getServeFunc[listener any](l listener, serve func(listener) error) func() error {
	return func() error {
		return serve(l)
	}
}

type httpErrorWriter struct {
	logger *zerolog.Logger
}

func (w httpErrorWriter) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte("http: TLS handshake error from ")) && bytes.HasSuffix(p, []byte(": EOF\n")) {
		w.logger.Debug().Msg(string(bytes.TrimSuffix(p, []byte("\n"))))
		return len(p), nil
	}
	if envServerDebug {
		return w.logger.Write(p)
	}
	return len(p), log.Output(2, string(p))
}

func setLogger[Server httpServer](srv Server, logger *zerolog.Logger) {
	switch srv := any(srv).(type) {
	case *http.Server:
		if envServerDebug || (srv.TLSConfig != nil && srv.ErrorLog == nil) {
			srv.ErrorLog = log.New(httpErrorWriter{logger}, "", 0)
		}
	case *http3.Server:
		if !envServerDebug {
			return
		}
		logOpts := slogzerolog.Option{Logger: logger}
		srv.Logger = slog.New(logOpts.NewZerologHandler())
	}
}

func logStarted[Server httpServer](srv Server, logger *zerolog.Logger) {
	logger.Info().Str("proto", proto(srv)).Str("addr", addr(srv)).Msg("server started")
}
