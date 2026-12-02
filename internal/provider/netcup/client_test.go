package netcup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thorion3006/foip-operator/internal/provider"
)

func server(t *testing.T, tokenStatus int, routeStatus int) (*Client, *atomic.Int32) {
	t.Helper()
	var tokens atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		tokens.Add(1)
		_ = r.ParseForm()
		if r.Form.Get("refresh_token") == "" || r.Form.Get("client_id") != "scp" {
			t.Errorf("bad token request: %v", r.Form)
		}
		w.WriteHeader(tokenStatus)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a", "refresh_token": "rotated", "expires_in": 300})
	})
	mux.HandleFunc("GET /api/v1/users/7/failoverips/v4", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer a" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 3, "ip": r.URL.Query().Get("ip"), "server": map[string]int{"id": 42}}})
	})
	mux.HandleFunc("GET /api/v1/users/7/failoverips/v6", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 8, "networkPrefix": "2001:db8:2::", "networkPrefixLength": 64},
			{"id": 9, "networkPrefix": "2001:db8:1::", "networkPrefixLength": 64, "server": map[string]int{"id": 43}},
		})
	})
	mux.HandleFunc("PATCH /api/v1/users/7/failoverips/{family}/{id}", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]int64
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["serverId"] == 0 {
			t.Error("missing serverId")
		}
		if routeStatus == 429 {
			w.Header().Set("Retry-After", "120")
		}
		w.WriteHeader(routeStatus)
		_ = json.NewEncoder(w).Encode(map[string]string{"uuid": "u-" + r.PathValue("family") + "-" + r.PathValue("id")})
	})
	mux.HandleFunc("GET /api/v1/tasks/{id}", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"state": "ERROR", "message": "boom"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return New(Config{UserID: 7, RefreshToken: "r", BaseURL: srv.URL, TokenURL: srv.URL + "/token"}), &tokens
}

func TestLookupRouteAndTask(t *testing.T) {
	c, tokens := server(t, 200, 202)
	ctx := context.Background()
	a, err := c.Lookup(ctx, netip.MustParseAddr("192.0.2.10"))
	if err != nil || a.ID != 3 || a.ServerID != 42 {
		t.Fatalf("v4 lookup = %+v, %v", a, err)
	}
	a, err = c.Lookup(ctx, netip.MustParseAddr("2001:db8:1::1"))
	if err != nil || a.ID != 9 || a.ServerID != 43 {
		t.Fatalf("v6 lookup = %+v, %v", a, err)
	}
	if _, err := c.Lookup(ctx, netip.MustParseAddr("2001:db8:3::1")); provider.ClassOf(err) != provider.ClassNotFound {
		t.Fatalf("expected not found, got %v", err)
	}
	task, err := c.Route(ctx, netip.MustParseAddr("2001:db8:1::1"), 9, 44)
	if err != nil || task != "u-v6-9" {
		t.Fatalf("route = %q, %v", task, err)
	}
	st, msg, err := c.Task(ctx, task)
	if err != nil || st != provider.TaskFailed || msg != "ERROR: boom" {
		t.Fatalf("task = %s %q %v", st, msg, err)
	}
	if tokens.Load() != 1 {
		t.Fatalf("token refreshed %d times, want 1 (cached)", tokens.Load())
	}
	if c.refreshToken != "rotated" {
		t.Fatal("rotated refresh token must be kept")
	}
}

func TestRateLimitIsClassified(t *testing.T) {
	c, _ := server(t, 200, 429)
	_, err := c.Route(context.Background(), netip.MustParseAddr("192.0.2.10"), 3, 44)
	if provider.ClassOf(err) != provider.ClassRateLimited || provider.RetryAfterOf(err) != 2*time.Minute {
		t.Fatalf("err = %v", err)
	}
}

func TestExpiredRefreshTokenIsAuthError(t *testing.T) {
	c, _ := server(t, 400, 202)
	_, err := c.Lookup(context.Background(), netip.MustParseAddr("192.0.2.10"))
	if provider.ClassOf(err) != provider.ClassAuth {
		t.Fatalf("err = %v", err)
	}
}
