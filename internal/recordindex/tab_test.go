package recordindex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type tabApplyFunc func(context.Context, Record) error

func (f tabApplyFunc) Apply(ctx context.Context, r Record) error { return f(ctx, r) }

func TestTabAcknowledgesOnlyAfterPersistence(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	acknowledged := make(chan error, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "admin" || password != "tab-secret" {
			acknowledged <- errors.New("missing auth")
			w.WriteHeader(401)
			return
		}
		connection, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			acknowledged <- err
			return
		}
		defer connection.Close()
		if err := connection.WriteJSON(map[string]any{"id": 42, "type": "record", "record": Record{DID: "did:plc:test", Collection: "social.arabica.alpha.bean", RKey: "rkey", Rev: "revision", Action: "create", Value: json.RawMessage(`{"name":"coffee"}`)}}); err != nil {
			acknowledged <- err
			return
		}
		_ = connection.SetReadDeadline(time.Now().Add(5 * time.Second))
		var ack struct {
			Type string `json:"type"`
			ID   uint64 `json:"id"`
		}
		err = connection.ReadJSON(&ack)
		if err == nil && (ack.Type != "ack" || ack.ID != 42) {
			err = errors.New("wrong acknowledgment")
		}
		acknowledged <- err
	}))
	defer server.Close()
	consumer, err := NewTabConsumer("ws"+strings.TrimPrefix(server.URL, "http")+"/channel", "tab-secret", tabApplyFunc(func(ctx context.Context, r Record) error {
		if r.RKey != "rkey" {
			return errors.New("wrong record")
		}
		close(entered)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- consumer.consume(ctx) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("record not delivered")
	}
	select {
	case err := <-acknowledged:
		t.Fatalf("acknowledged before commit: %v", err)
	default:
	}
	close(release)
	select {
	case err := <-acknowledged:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("missing ACK")
	}
	<-done
	if consumer.Connected() {
		t.Fatal("still connected after EOF")
	}
}

func TestTabFailureWithholdsAcknowledgment(t *testing.T) {
	result := make(chan error, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			result <- err
			return
		}
		defer connection.Close()
		_ = connection.WriteJSON(map[string]any{"id": 1, "type": "record", "record": Record{Action: "create"}})
		_ = connection.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _, err = connection.ReadMessage()
		if err == nil {
			result <- errors.New("ACK received despite failed persistence")
			return
		}
		result <- nil
	}))
	defer server.Close()
	consumer, err := NewTabConsumer("ws"+strings.TrimPrefix(server.URL, "http"), "secret", tabApplyFunc(func(context.Context, Record) error { return errors.New("database unavailable") }))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := consumer.consume(ctx); err == nil || !strings.Contains(err.Error(), "acknowledgment withheld") {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestTabIdentityDoesNotMutateRecords(t *testing.T) {
	result := make(chan error, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			result <- err
			return
		}
		defer connection.Close()
		_ = connection.WriteJSON(map[string]any{"id": 3, "type": "identity", "identity": map[string]any{"did": "did:plc:victim", "status": "deleted"}})
		_ = connection.SetReadDeadline(time.Now().Add(3 * time.Second))
		var ack map[string]any
		err = connection.ReadJSON(&ack)
		if err == nil && ack["type"] != "ack" {
			err = errors.New("missing identity ACK")
		}
		result <- err
	}))
	defer server.Close()
	consumer, err := NewTabConsumer("ws"+strings.TrimPrefix(server.URL, "http"), "secret", tabApplyFunc(func(context.Context, Record) error { return errors.New("identity reached record writer") }))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = consumer.consume(ctx)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestTabCancellationClosesIdleConnection(t *testing.T) {
	connected := make(chan struct{})
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer connection.Close()
		close(connected)
		_, _, _ = connection.ReadMessage()
	}))
	defer server.Close()
	consumer, err := NewTabConsumer("ws"+strings.TrimPrefix(server.URL, "http"), "secret", tabApplyFunc(func(context.Context, Record) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { consumer.Run(ctx); close(done) }()
	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("not connected")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation blocked")
	}
}

func TestTabURLAndCredentialBoundaries(t *testing.T) {
	applier := tabApplyFunc(func(context.Context, Record) error { return nil })
	for _, endpoint := range []string{"ws://public.example/channel", "https://example.test/channel", "wss://user:secret@example.test/channel", "wss://example.test/channel?token=secret", "wss://example.test/channel#secret", "invalid"} {
		if _, err := NewTabConsumer(endpoint, "secret", applier); err == nil {
			t.Fatalf("accepted %q", endpoint)
		}
	}
	for _, password := range []string{"", "two\nlines", strings.Repeat("x", 8193)} {
		if _, err := NewTabConsumer("ws://127.0.0.1/channel", password, applier); err == nil {
			t.Fatal("accepted invalid password")
		}
	}
	for _, endpoint := range []string{"ws://127.0.0.1/channel", "ws://[::1]/channel", "wss://index.example.test/channel"} {
		if _, err := NewTabConsumer(endpoint, "secret", applier); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadPasswordFileBoundedAndPrivateErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "password")
	for _, value := range []string{"", "\n", "secret\nsecond-line", strings.Repeat("x", 8195), "secret\x00"} {
		if err := os.WriteFile(file, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPasswordFile(file); err == nil {
			t.Fatal("accepted invalid password")
		}
	}
	if err := os.WriteFile(file, []byte("secret\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	value, err := ReadPasswordFile(file)
	if err != nil || value != "secret" {
		t.Fatalf("credential read failed: %v", err)
	}
}
