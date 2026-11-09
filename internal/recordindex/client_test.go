package recordindex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientRejectsUnsafeURLs(t *testing.T) {
	for _, raw := range []string{"http://example.com", "https://user:secret@example.com", "https://example.com?secret=yes", "https://example.com#fragment", "ftp://localhost", "https:///missing", "https://example.com?"} {
		if _, err := NewClient(raw, "pw"); err == nil {
			t.Fatal("accepted", raw)
		}
	}
	for _, raw := range []string{"https://index.example.com", "http://127.0.0.1:8080", "http://[::1]:8080", "http://localhost:8080"} {
		if _, err := NewClient(raw, "pw"); err != nil {
			t.Fatal(raw, err)
		}
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	contacted := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { contacted = true }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }))
	defer source.Close()
	c, err := NewClient(source.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Snapshot(context.Background(), ""); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
	if contacted {
		t.Fatal("redirect followed")
	}
}

func TestClientBoundsAndMalformedResponses(t *testing.T) {
	for _, test := range []struct{ name, body string }{{"malformed", `{"cursor":`}, {"trailing", `{"cursor":"x","records":[]} {}`}, {"missing_cursor", `{"records":[]}`}, {"oversized", strings.Repeat(" ", 16<<20) + " "}} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(test.body)) }))
			defer server.Close()
			c, err := NewClient(server.URL, "secret")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.Snapshot(context.Background(), ""); err == nil {
				t.Fatal("accepted invalid response")
			}
		})
	}
}

func TestClientCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	c, err := NewClient(server.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = c.Snapshot(ctx, ""); err != context.Canceled {
		t.Fatal(err)
	}
}

func TestPageByteBudgetMakesProgress(t *testing.T) {
	s := testStore(t, 20)
	first := snapshot(t, s, "", 200)
	for i := 1; i <= 12; i++ {
		r := testRecord(string(rune('a'+i)), uint64(i))
		r.Value = json.RawMessage(`{"$type":"` + testCollection + `","name":"` + strings.Repeat("x", MaxRecordBytes-200) + `"}`)
		apply(t, s, r)
	}
	server := httptest.NewServer(s.Handler("secret"))
	defer server.Close()
	c, err := NewClient(server.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	next := ""
	cursor := ""
	for i := 0; i < 5; i++ {
		p, e := c.Snapshot(context.Background(), next)
		if e != nil {
			t.Fatal(e)
		}
		total += len(p.Records)
		if cursor != "" && cursor != p.Cursor {
			t.Fatal("watermark changed")
		}
		cursor = p.Cursor
		next = p.Next
		if next == "" {
			break
		}
	}
	if total != 12 || next != "" {
		t.Fatal(total, next)
	}
	total = 0
	cursor = first.Cursor
	for i := 0; i < 5; i++ {
		p, e := c.Changes(context.Background(), cursor)
		if e != nil {
			t.Fatal(e)
		}
		total += len(p.Changes)
		cursor = p.Cursor
		if !p.HasMore {
			break
		}
	}
	if total != 12 {
		t.Fatal(total)
	}
}
