package h8c

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

const defaultTimeout = 10 * time.Second
const maxRespBytes = 16 << 20

// Client talks to hebi8XC's local Unix control.sock over HTTP without CGO.
type Client struct {
	socketPath string
	httpClient *http.Client
}

// NewClient constructs a Unix-socket HTTP client for the given control.sock path.
func NewClient(socketPath string) *Client {
	sock := strings.TrimSpace(socketPath)
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if sock == "" {
				return nil, fmt.Errorf("%w: empty socket path", ErrSocketUnavailable)
			}
			conn, err := dialer.DialContext(ctx, "unix", sock)
			if err != nil {
				if isUnavailable(err) {
					return nil, fmt.Errorf("%w: %v", ErrSocketUnavailable, err)
				}
				return nil, err
			}
			return conn, nil
		},
		DisableKeepAlives: true,
	}
	return &Client{
		socketPath: sock,
		httpClient: &http.Client{Transport: tr, Timeout: defaultTimeout},
	}
}

// SocketPath returns the configured Unix socket path.
func (c *Client) SocketPath() string {
	if c == nil {
		return ""
	}
	return c.socketPath
}

// Ping returns true if the local h8c control.sock responds to GET /v1/status.
func (c *Client) Ping(ctx context.Context) bool {
	if c == nil || c.socketPath == "" {
		return false
	}
	pingCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_, err := c.Status(pingCtx)
	return err == nil
}

func isUnavailable(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ENOTSOCK)
}

func (c *Client) doRaw(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error) {
	if c == nil || c.socketPath == "" {
		return nil, ErrSocketUnavailable
	}
	u := "http://h8c" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, ErrSocketUnavailable) || isUnavailable(err) {
			return nil, fmt.Errorf("%w: %v", ErrSocketUnavailable, err)
		}
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusGone {
		return nil, fmt.Errorf("%w: %s", ErrSessionPurged, strings.TrimSpace(string(data)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(data))}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return json.RawMessage(`{}`), nil
	}
	return json.RawMessage(data), nil
}

func (c *Client) Status(ctx context.Context) (RawObject, error) {
	return c.doRaw(ctx, http.MethodGet, "/v1/status", nil, nil)
}

func (c *Client) Forget(ctx context.Context, node, key string) (RawObject, error) {
	vals := url.Values{}
	addStr(vals, "node", node)
	addStr(vals, "key", key)
	return c.doRaw(ctx, http.MethodPost, "/v1/sessions/forget", vals, nil)
}

func (c *Client) IngestWebchat(ctx context.Context, req WebchatRequest) (WebchatResponse, error) {
	if req.Mode == "" {
		req.Mode = "snapshot"
	}
	if req.Messages == nil {
		req.Messages = []WebchatMessage{}
	}
	raw, err := c.doRaw(ctx, http.MethodPost, "/v1/sessions/webchat", nil, req)
	if err != nil {
		return WebchatResponse{}, err
	}
	var res WebchatResponse
	if err := json.Unmarshal(raw, &res); err != nil {
		return WebchatResponse{}, err
	}
	return res, nil
}

func addStr(vals url.Values, k, v string) {
	if s := strings.TrimSpace(v); s != "" {
		vals.Set(k, s)
	}
}
