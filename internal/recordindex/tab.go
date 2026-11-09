package recordindex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type recordApplier interface {
	Apply(context.Context, Record) error
}

type TabConsumer struct {
	endpoint  string
	password  string
	store     recordApplier
	connected atomic.Bool
}

func NewTabConsumer(endpoint, password string, store recordApplier) (*TabConsumer, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("invalid Tab URL")
	}
	if parsed.Scheme != "wss" && (parsed.Scheme != "ws" || !loopbackHost(parsed.Hostname())) {
		return nil, errors.New("Tab URL must use wss, except ws on loopback")
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/channel"
	}
	if password == "" || len(password) > 8192 || strings.ContainsAny(password, "\r\n\x00") {
		return nil, errors.New("Tab password must be a nonempty single line of at most 8192 bytes")
	}
	if store == nil {
		return nil, errors.New("Tab record store is required")
	}
	return &TabConsumer{endpoint: parsed.String(), password: password, store: store}, nil
}

func loopbackHost(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

func (c *TabConsumer) Connected() bool {
	return c.connected.Load()
}

func (c *TabConsumer) Run(ctx context.Context) {
	delay := time.Second
	for ctx.Err() == nil {
		began := time.Now()
		err := c.consume(ctx)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("Tab intake disconnected; uncommitted events remain unacknowledged", "error", err)
		if time.Since(began) > time.Minute {
			delay = time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, 30*time.Second)
	}
}

func (c *TabConsumer) consume(ctx context.Context) error {
	headers := http.Header{}
	headers.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("admin:"+c.password)))
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	connection, _, err := dialer.DialContext(ctx, c.endpoint, headers)
	if err != nil {
		return errors.New("Tab connection failed")
	}
	defer connection.Close()
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	c.connected.Store(true)
	defer c.connected.Store(false)
	connection.SetReadLimit(MaxRecordBytes + 64*1024)
	if err := connection.SetReadDeadline(time.Now().Add(90 * time.Second)); err != nil {
		return errors.New("Tab read deadline failed")
	}
	connection.SetPongHandler(func(string) error {
		return connection.SetReadDeadline(time.Now().Add(90 * time.Second))
	})
	pingCtx, cancelPing := context.WithCancel(ctx)
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-pingCtx.Done():
				return
			case <-ticker.C:
				if err := connection.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
					_ = connection.Close()
					return
				}
			}
		}
	}()
	defer func() { cancelPing(); <-pingDone }()
	for {
		messageType, payload, err := connection.ReadMessage()
		if err != nil {
			return errors.New("Tab read failed")
		}
		if messageType != websocket.TextMessage {
			return errors.New("Tab sent an unsupported frame")
		}
		var event struct {
			ID     uint64  `json:"id"`
			Type   string  `json:"type"`
			Record *Record `json:"record"`
		}
		if err := json.Unmarshal(payload, &event); err != nil || event.ID == 0 {
			return errors.New("Tab sent a malformed event; acknowledgment withheld")
		}
		switch event.Type {
		case "record":
			if event.Record == nil {
				return errors.New("Tab record payload missing; acknowledgment withheld")
			}
			if err := c.store.Apply(ctx, *event.Record); err != nil {
				return fmt.Errorf("Tab record persistence failed; acknowledgment withheld: %w", err)
			}
		case "identity":
			// Unverified account hints must never delete records or operational state.
		default:
			return errors.New("Tab event type unsupported; acknowledgment withheld")
		}
		if err := connection.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return errors.New("Tab write deadline failed")
		}
		if err := connection.WriteJSON(struct {
			Type string `json:"type"`
			ID   uint64 `json:"id"`
		}{Type: "ack", ID: event.ID}); err != nil {
			return errors.New("Tab acknowledgment failed")
		}
	}
}
