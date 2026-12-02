// Package netcup implements provider.Provider against the netcup SCP REST API.
package netcup

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thorion3006/foip-operator/internal/metrics"
	"github.com/thorion3006/foip-operator/internal/provider"
)

const (
	// DefaultBaseURL is the production SCP REST API.
	DefaultBaseURL = "https://www.servercontrolpanel.de/scp-core"
	// DefaultTokenURL is the production SCP OpenID Connect token endpoint.
	DefaultTokenURL = "https://www.servercontrolpanel.de/realms/scp/protocol/openid-connect/token"
	clientID        = "scp"
	maxBody         = 1 << 20
)

// Config holds the credentials and endpoints of one SCP account.
type Config struct {
	UserID       int64
	RefreshToken string
	BaseURL      string
	TokenURL     string
	// SecretName labels token metrics; it is never sent anywhere.
	SecretName string
	HTTPClient *http.Client
}

// Client is a provider.Provider for one SCP account. It is safe for concurrent use.
type Client struct {
	cfg Config

	mu           sync.Mutex
	refreshToken string
	accessToken  string
	expiry       time.Time
}

var _ provider.Provider = (*Client)(nil)

// New returns a client. Empty endpoints default to production.
func New(cfg Config) *Client {
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = DefaultTokenURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{cfg: cfg, refreshToken: cfg.RefreshToken}
}

func classify(status int, header http.Header, msg string) *provider.Error {
	e := &provider.Error{StatusCode: status, Message: msg}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.Class = provider.ClassAuth
	case status == http.StatusTooManyRequests:
		e.Class = provider.ClassRateLimited
	case status == http.StatusNotFound:
		e.Class = provider.ClassNotFound
	case status >= 500:
		e.Class = provider.ClassTransient
	default:
		e.Class = provider.ClassInvalid
	}
	if header != nil {
		e.RetryAfter = parseRetryAfter(header.Get("Retry-After"), time.Now())
	}
	if e.Class == provider.ClassRateLimited && e.RetryAfter == 0 {
		e.RetryAfter = time.Minute
	}
	return e
}

func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

func (c *Client) token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accessToken != "" && time.Now().Before(c.expiry) {
		return c.accessToken, nil
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {c.refreshToken},
		"client_id":     {clientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		metrics.ProviderRequests.WithLabelValues("token", "transport_error").Inc()
		return "", &provider.Error{Class: provider.ClassTransient, Message: "SCP token refresh: transport error"}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return "", &provider.Error{Class: provider.ClassTransient, Message: "SCP token refresh: reading response"}
	}
	if resp.StatusCode/100 != 2 {
		metrics.ProviderRequests.WithLabelValues("token", strconv.Itoa(resp.StatusCode)).Inc()
		e := classify(resp.StatusCode, resp.Header, "SCP token refresh failed")
		// Keycloak answers 400 invalid_grant for an expired or revoked refresh token.
		if resp.StatusCode == http.StatusBadRequest {
			e.Class = provider.ClassAuth
			e.Message = "SCP token refresh rejected; the refresh token is expired or revoked (re-run netcup-auth)"
		}
		return "", e
	}
	var tr struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &tr); err != nil || tr.AccessToken == "" {
		return "", &provider.Error{Class: provider.ClassTransient, Message: "SCP token refresh: malformed response"}
	}
	metrics.ProviderRequests.WithLabelValues("token", "ok").Inc()
	metrics.ProviderTokenLastSuccess.WithLabelValues(c.cfg.SecretName).SetToCurrentTime()
	if tr.RefreshToken != "" {
		// Keep a rotated refresh token for the life of the process.
		c.refreshToken = tr.RefreshToken
	}
	c.accessToken = tr.AccessToken
	lifetime := max(time.Duration(tr.ExpiresIn)*time.Second-30*time.Second, 10*time.Second)
	c.expiry = time.Now().Add(lifetime)
	return c.accessToken, nil
}

func (c *Client) invalidateToken() {
	c.mu.Lock()
	c.accessToken = ""
	c.mu.Unlock()
}

// do performs an authenticated request and decodes a 2xx JSON response into out.
func (c *Client) do(ctx context.Context, op, method, path string, body any, wantStatus int, out any) error {
	tok, err := c.token(ctx)
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		metrics.ProviderRequests.WithLabelValues(op, "transport_error").Inc()
		return &provider.Error{Class: provider.ClassTransient, Message: fmt.Sprintf("SCP %s: transport error", op)}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return &provider.Error{Class: provider.ClassTransient, Message: fmt.Sprintf("SCP %s: reading response", op)}
	}
	if resp.StatusCode != wantStatus {
		metrics.ProviderRequests.WithLabelValues(op, strconv.Itoa(resp.StatusCode)).Inc()
		if resp.StatusCode == http.StatusUnauthorized {
			c.invalidateToken()
		}
		return classify(resp.StatusCode, resp.Header, fmt.Sprintf("SCP %s failed", op))
	}
	metrics.ProviderRequests.WithLabelValues(op, "ok").Inc()
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return &provider.Error{Class: provider.ClassTransient, Message: fmt.Sprintf("SCP %s: malformed response", op)}
		}
	}
	return nil
}

type serverRef struct {
	ID int64 `json:"id"`
}

type failoverV4 struct {
	ID     int64      `json:"id"`
	IP     string     `json:"ip"`
	Server *serverRef `json:"server"`
}

type failoverV6 struct {
	ID                  int64      `json:"id"`
	NetworkPrefix       string     `json:"networkPrefix"`
	NetworkPrefixLength int        `json:"networkPrefixLength"`
	Server              *serverRef `json:"server"`
}

func family(addr netip.Addr) string {
	if addr.Is4() {
		return "v4"
	}
	return "v6"
}

// Lookup implements provider.Provider.
func (c *Client) Lookup(ctx context.Context, addr netip.Addr) (provider.Assignment, error) {
	addr = addr.Unmap()
	if addr.Is4() {
		var list []failoverV4
		path := fmt.Sprintf("/api/v1/users/%d/failoverips/v4?ip=%s", c.cfg.UserID, url.QueryEscape(addr.String()))
		if err := c.do(ctx, "lookup", http.MethodGet, path, nil, http.StatusOK, &list); err != nil {
			return provider.Assignment{}, err
		}
		for _, f := range list {
			if ip, err := netip.ParseAddr(f.IP); err == nil && ip == addr {
				return assignment(f.ID, f.Server), nil
			}
		}
		return provider.Assignment{}, notFound(addr)
	}
	// The v6 filter matches prefixes, not host addresses: list all and match client-side.
	for offset := 0; ; offset += 200 {
		var list []failoverV6
		path := fmt.Sprintf("/api/v1/users/%d/failoverips/v6?limit=200&offset=%d", c.cfg.UserID, offset)
		if err := c.do(ctx, "lookup", http.MethodGet, path, nil, http.StatusOK, &list); err != nil {
			return provider.Assignment{}, err
		}
		for _, f := range list {
			p, err := netip.ParseAddr(f.NetworkPrefix)
			if err != nil || f.NetworkPrefixLength <= 0 {
				continue
			}
			if pfx, err := p.Prefix(f.NetworkPrefixLength); err == nil && pfx.Contains(addr) {
				return assignment(f.ID, f.Server), nil
			}
		}
		if len(list) < 200 {
			return provider.Assignment{}, notFound(addr)
		}
	}
}

func assignment(id int64, s *serverRef) provider.Assignment {
	a := provider.Assignment{ID: id}
	if s != nil {
		a.ServerID = s.ID
	}
	return a
}

func notFound(addr netip.Addr) error {
	return &provider.Error{Class: provider.ClassNotFound, Message: fmt.Sprintf("failover %s %s not found in the netcup account", family(addr), addr)}
}

// Route implements provider.Provider.
func (c *Client) Route(ctx context.Context, addr netip.Addr, id, serverID int64) (string, error) {
	var task struct {
		UUID string `json:"uuid"`
	}
	path := fmt.Sprintf("/api/v1/users/%d/failoverips/%s/%d", c.cfg.UserID, family(addr.Unmap()), id)
	if err := c.do(ctx, "route", http.MethodPatch, path, map[string]int64{"serverId": serverID}, http.StatusAccepted, &task); err != nil {
		return "", err
	}
	return task.UUID, nil
}

// Task implements provider.Provider.
func (c *Client) Task(ctx context.Context, taskID string) (provider.TaskState, string, error) {
	if taskID == "" {
		return provider.TaskFinished, "", nil
	}
	var task struct {
		State   string `json:"state"`
		Message string `json:"message"`
	}
	if err := c.do(ctx, "task", http.MethodGet, "/api/v1/tasks/"+url.PathEscape(taskID), nil, http.StatusOK, &task); err != nil {
		return "", "", err
	}
	switch task.State {
	case "FINISHED":
		return provider.TaskFinished, task.Message, nil
	case "ERROR", "CANCELED", "ROLLBACK", "WAITING_FOR_CANCEL":
		return provider.TaskFailed, task.State + ": " + task.Message, nil
	default:
		return provider.TaskRunning, task.Message, nil
	}
}
