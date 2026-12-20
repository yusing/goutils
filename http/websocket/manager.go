package websocket

import (
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"
	"github.com/yusing/goutils/env"
	strutils "github.com/yusing/goutils/strings"
	"github.com/yusing/goutils/synk"
)

// Manager handles WebSocket connection state and ping-pong
type Manager struct {
	conn             *websocket.Conn
	ctx              context.Context
	cancel           context.CancelFunc
	pongWriteTimeout time.Duration
	pingCheckTicker  *time.Ticker
	lastPingTime     synk.Value[time.Time]
	readCh           chan []byte
	err              synk.Value[error]

	writeLock sync.Mutex
	errOnce   sync.Once
	closeOnce sync.Once
}

var envDebug = env.GetEnvBool("WEBSOCKET_DEBUG", false) || env.GetEnvBool("DEBUG", false)

var defaultUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		u, err := url.Parse(origin)
		if err != nil {
			return false
		}
		if u.Host == "" {
			return false
		}
		originHost := strings.ToLower(u.Hostname())
		reqHost := r.Host
		if h, _, e := net.SplitHostPort(reqHost); e == nil {
			reqHost = h
		}
		reqHost = strings.ToLower(reqHost)
		return originHost == reqHost
	},
	EnableCompression: true,
}

var (
	ErrReadTimeout  = errors.New("read timeout")
	ErrWriteTimeout = errors.New("write timeout")
)

const (
	TextMessage                    = websocket.TextMessage
	BinaryMessage                  = websocket.BinaryMessage
	CSRFSecWebSocketProtocolPrefix = "csrf."
)

// NewManagerWithUpgrade upgrades the HTTP connection to a WebSocket connection and returns a Manager.
// If the upgrade fails, the error is returned.
// If the upgrade succeeds, the Manager is returned.
//
// To use a custom upgrader, set the "upgrader" context value to the upgrader.
func NewManagerWithUpgrade(c *gin.Context) (*Manager, error) {
	actualUpgrader := &defaultUpgrader
	if upgrader, ok := c.Get("upgrader"); ok {
		actualUpgrader = upgrader.(*websocket.Upgrader)
	}

	conn, err := actualUpgrader.Upgrade(c.Writer, c.Request, websocketUpgradeResponseHeader(c.Request))
	if err != nil {
		return nil, err
	}

	conn.EnableWriteCompression(true)
	_ = conn.SetCompressionLevel(flate.BestSpeed)

	ctx, cancel := context.WithCancel(c.Request.Context())
	cm := &Manager{
		conn:             conn,
		ctx:              ctx,
		cancel:           cancel,
		pongWriteTimeout: 2 * time.Second,
		pingCheckTicker:  time.NewTicker(3 * time.Second),
		readCh:           make(chan []byte, 1),
	}
	cm.lastPingTime.Store(time.Now())

	conn.SetCloseHandler(func(code int, text string) error {
		if envDebug && code != websocket.CloseNormalClosure && code != websocket.CloseGoingAway {
			cm.setErrIfNil(fmt.Errorf("connection closed: code=%d, text=%s", code, text))
		}
		cm.Close()
		return nil
	})

	// only allow disabling ping in debug mode
	var noPing bool
	if gin.Mode() == gin.DebugMode {
		if v, _ := c.GetQuery("no-ping"); v == "true" || v == "1" {
			noPing = true
			cm.pingCheckTicker.Stop()
		}
	}
	if !noPing {
		go cm.pingCheckRoutine()
	}
	go cm.readRoutine()

	// Ensure resources are released when parent context is canceled.
	go func() {
		<-ctx.Done()
		cm.Close()
	}()

	return cm, nil
}

func websocketUpgradeResponseHeader(r *http.Request) http.Header {
	subprotocol := csrfWebSocketSubprotocol(r)
	if subprotocol == "" {
		return nil
	}
	return http.Header{
		"Sec-WebSocket-Protocol": []string{subprotocol},
	}
}

func csrfWebSocketSubprotocol(r *http.Request) string {
	for _, protocol := range websocket.Subprotocols(r) {
		if strings.HasPrefix(protocol, CSRFSecWebSocketProtocolPrefix) {
			return protocol
		}
	}
	return ""
}

func (cm *Manager) Context() context.Context {
	return cm.ctx
}

// Periodic writes data to the connection periodically, with deduplication.
// If the connection is closed, the error is returned.
// If the write timeout is reached, ErrWriteTimeout is returned.
func (cm *Manager) PeriodicWrite(interval time.Duration, getData func() (any, error), deduplicate ...DeduplicateFunc) error {
	var lastData any

	var equals DeduplicateFunc

	write := func() {
		data, err := getData()
		if err != nil {
			cm.setErrIfNil(err)
			cm.Close()
			return
		}

		// skip if the data is the same as the last data
		if equals != nil && equals(lastData, data) {
			return
		}

		lastData = data

		if err := cm.WriteJSON(data, interval); err != nil {
			if errors.Is(err, net.ErrClosed) && cm.ctx.Err() != nil {
				return
			}
			cm.setErrIfNil(err)
			cm.Close()
		}
	}

	// initial write before the ticker starts
	write()
	if err := cm.err.Load(); err != nil {
		return err
	}

	if len(deduplicate) > 0 {
		equals = deduplicate[0]
	} else {
		equals = DeepEqual
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-cm.ctx.Done():
			return cm.err.Load()
		case <-ticker.C:
			write()
			if err := cm.err.Load(); err != nil {
				return err
			}
		}
	}
}

// WriteJSON writes a JSON message to the connection using encoding/json/v2 via goutils/strings.
// If the connection is closed, the error is returned.
// If the write timeout is reached, ErrWriteTimeout is returned.
func (cm *Manager) WriteJSON(data any, timeout time.Duration) error {
	bytes, err := strutils.MarshalJSON(data)
	if err != nil {
		return err
	}
	return cm.WriteData(websocket.TextMessage, bytes, timeout)
}

// WriteData writes a raw WebSocket message (e.g. JSON bytes from MarshalJSON).
// If the connection is closed, the error is returned.
// If the write timeout is reached, ErrWriteTimeout is returned.
func (cm *Manager) WriteData(typ int, data []byte, timeout time.Duration) error {
	select {
	case <-cm.ctx.Done():
		return cm.closedError()
	default:
		cm.writeLock.Lock()
		defer cm.writeLock.Unlock()
		if cm.ctx.Err() != nil {
			return cm.closedError()
		}

		if err := cm.conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
			return err
		}
		err := cm.conn.WriteMessage(typ, data)
		if err != nil {
			if errors.Is(err, websocket.ErrCloseSent) {
				return cm.closedError()
			}
			timeoutErr, isNetError := errors.AsType[net.Error](err)
			if errors.Is(err, context.DeadlineExceeded) || (isNetError && timeoutErr.Timeout()) {
				return ErrWriteTimeout
			}
			return err
		}
		return nil
	}
}

func (cm *Manager) ReadCh() <-chan []byte {
	return cm.readCh
}

// ReadJSON reads a JSON message from the connection and unmarshals it with encoding/json/v2 via goutils/strings.
// If the connection is closed, the error is returned.
// If the message fails to unmarshal, the error is returned.
// If the read timeout is reached, ErrReadTimeout is returned.
func (cm *Manager) ReadJSON(out any, timeout time.Duration) error {
	select {
	case <-cm.ctx.Done():
		return cm.closedError()
	case data := <-cm.readCh:
		return strutils.UnmarshalJSON(data, out)
	case <-time.After(timeout):
		return ErrReadTimeout
	}
}

func (cm *Manager) ReadBinary(timeout time.Duration) ([]byte, error) {
	select {
	case <-cm.ctx.Done():
		return nil, cm.closedError()
	case data := <-cm.readCh:
		return data, nil
	case <-time.After(timeout):
		return nil, ErrReadTimeout
	}
}

func (cm *Manager) closedError() error {
	if err := cm.err.Load(); err != nil {
		return err
	}
	return net.ErrClosed
}

// Close closes the connection and cancels the context
func (cm *Manager) Close() {
	cm.closeOnce.Do(cm.close)
}

func (cm *Manager) close() {
	cm.cancel()

	cm.writeLock.Lock()
	defer cm.writeLock.Unlock()

	_ = cm.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_ = cm.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	cm.conn.Close()

	cm.pingCheckTicker.Stop()

	if err := cm.err.Load(); err != nil {
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, net.ErrClosed):
		default:
			log.Debug().Caller(4).Err(err).Msg("Closing WebSocket connection with error")
		}
	}
}

// Done returns a channel that is closed when the context is done or the connection is closed
func (cm *Manager) Done() <-chan struct{} {
	return cm.ctx.Done()
}

func (cm *Manager) pingCheckRoutine() {
	for {
		select {
		case <-cm.ctx.Done():
			return
		case <-cm.pingCheckTicker.C:
			if time.Since(cm.lastPingTime.Load()) > 15*time.Second {
				if envDebug {
					cm.setErrIfNil(errors.New("no ping received in 15 seconds, closing connection"))
				}
				cm.Close()
				return
			}
		}
	}
}

func (cm *Manager) readRoutine() {
	for {
		select {
		case <-cm.ctx.Done():
			return
		default:
			typ, data, err := cm.conn.ReadMessage()
			if err != nil {
				if cm.ctx.Err() == nil { // connection is not closed
					cm.setErrIfNil(fmt.Errorf("failed to read message: %w", err))
					cm.Close()
				}
				return
			}

			if typ == websocket.TextMessage && string(data) == "ping" {
				cm.lastPingTime.Store(time.Now())
				if err := cm.WriteData(websocket.TextMessage, []byte("pong"), cm.pongWriteTimeout); err != nil {
					if errors.Is(err, net.ErrClosed) && cm.ctx.Err() != nil {
						return
					}
					cm.setErrIfNil(fmt.Errorf("failed to write pong message: %w", err))
					cm.Close()
					return
				}
				continue
			}

			if typ == websocket.TextMessage || typ == websocket.BinaryMessage {
				select {
				case <-cm.ctx.Done():
					return
				case cm.readCh <- data:
				}
			}
		}
	}
}

// setErrIfNil preserves the first error reported by concurrent connection routines.
func (cm *Manager) setErrIfNil(err error) {
	if err == nil {
		return
	}
	cm.errOnce.Do(func() {
		cm.err.Store(err)
	})
}
