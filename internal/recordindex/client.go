package recordindex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	base     *url.URL
	password string
	http     *http.Client
}

func NewClient(baseURL, password string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, errors.New("invalid record index URL")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.Host == "" {
		return nil, errors.New("invalid record index URL")
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if u.Scheme != "https" && (u.Scheme != "http" || !(strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback()))) {
		return nil, errors.New("record index requires HTTPS except loopback")
	}
	if password == "" {
		return nil, errors.New("record index password required")
	}
	return &Client{base: u, password: password, http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *Client) get(ctx context.Context, path, key, value string, destination any) error {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawPath = ""
	q := url.Values{}
	q.Set("limit", fmt.Sprint(MaxPageSize))
	if value != "" {
		q.Set(key, value)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return errors.New("invalid record index request")
	}
	req.SetBasicAuth("arabica", c.password)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("record index request failed")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusGone:
		return ErrCursorExpired
	case http.StatusBadRequest:
		return ErrInvalidCursor
	default:
		return fmt.Errorf("record index returned HTTP %d", resp.StatusCode)
	}
	const maxResponseBytes = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return errors.New("read record index response failed")
	}
	if len(raw) > maxResponseBytes {
		return errors.New("record index response too large")
	}
	if err = json.Unmarshal(raw, destination); err != nil {
		return errors.New("invalid record index response")
	}
	return nil
}

func (c *Client) Snapshot(ctx context.Context, next string) (SnapshotPage, error) {
	var page SnapshotPage
	if err := c.get(ctx, "/v1/snapshot", "next", next, &page); err != nil {
		return page, err
	}
	if len(page.Records) > MaxPageSize || page.Cursor == "" || len(page.Cursor) > 4096 || len(page.Next) > 4096 || (next != "" && page.Next == next) {
		return SnapshotPage{}, errors.New("invalid snapshot response")
	}
	for _, record := range page.Records {
		if len(record.Value) > MaxRecordBytes {
			return SnapshotPage{}, errors.New("record too large")
		}
	}
	return page, nil
}

func (c *Client) Changes(ctx context.Context, cursor string) (ChangesPage, error) {
	var page ChangesPage
	if err := c.get(ctx, "/v1/changes", "cursor", cursor, &page); err != nil {
		return page, err
	}
	if len(page.Changes) > MaxPageSize || page.Cursor == "" || len(page.Cursor) > 4096 || (page.HasMore && len(page.Changes) == 0) || (len(page.Changes) > 0 && page.Cursor == cursor) {
		return ChangesPage{}, errors.New("invalid changes response")
	}
	var last int64
	for _, change := range page.Changes {
		if change.Position <= last || len(change.Record.Value) > MaxRecordBytes {
			return ChangesPage{}, errors.New("invalid change response")
		}
		last = change.Position
	}
	return page, nil
}
