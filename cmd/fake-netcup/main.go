// Command fake-netcup serves the subset of the netcup SCP API that the
// operator uses, with netcup's routing rate limits. It is for e2e tests only.
//
// FAKE_ADDRESSES is a comma-separated list of address=serverID (IPv6 entries
// are /64 prefixes, e.g. 2001:db8:1::/64=1). GET /state returns owners;
// POST /state?address=...&server=... simulates an out-of-band route.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thorion3006/foip-operator/internal/provider"
	"github.com/thorion3006/foip-operator/internal/provider/fake"
)

const msgKey = "message"

type server struct {
	mu       sync.Mutex
	p        *fake.Provider
	prefixes map[netip.Prefix]netip.Addr // v6 prefix -> key address in p
	ids      map[int64]netip.Addr
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-state" {
		printState()
		return
	}
	s := &server{p: fake.New(nil), prefixes: map[netip.Prefix]netip.Addr{}, ids: map[int64]netip.Addr{}}
	if d, err := time.ParseDuration(os.Getenv("FAKE_ROUTE_DELAY")); err == nil {
		s.p.RouteDelay = d
	}
	var id int64 = 100
	for entry := range strings.SplitSeq(os.Getenv("FAKE_ADDRESSES"), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok {
			continue
		}
		owner, _ := strconv.ParseInt(v, 10, 64)
		key := netip.Addr{}
		if pfx, err := netip.ParsePrefix(k); err == nil {
			key = pfx.Addr()
			s.prefixes[pfx.Masked()] = key
		} else if a, err := netip.ParseAddr(k); err == nil {
			key = a
		} else {
			log.Fatalf("bad FAKE_ADDRESSES entry %q", entry)
		}
		s.p.Owners[key] = owner
		id++
		s.ids[id] = key
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"access_token": "fake", "expires_in": 300})
	})
	mux.HandleFunc("GET /api/v1/users/{user}/failoverips/{family}", s.list)
	mux.HandleFunc("PATCH /api/v1/users/{user}/failoverips/{family}/{id}", s.route)
	mux.HandleFunc("GET /api/v1/tasks/{id}", s.task)
	mux.HandleFunc("GET /state", s.state)
	mux.HandleFunc("POST /state", s.setState)
	srv := &http.Server{Addr: ":" + envOr("PORT", "8080"), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("fake netcup listening on %s", srv.Addr)
	log.Fatal(srv.ListenAndServe())
}

// printState prints address=owner lines from a running fake (the image has no curl).
func printState() {
	resp, err := http.Get("http://127.0.0.1:" + envOr("PORT", "8080") + "/state") // #nosec G107 -- fixed local URL
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var st struct {
		Owners map[string]int64 `json:"owners"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		log.Fatal(err)
	}
	keys := make([]string, 0, len(st.Owners))
	for k := range st.Owners {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("%s=%d\n", k, st.Owners[k])
	}
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) idOf(key netip.Addr) int64 {
	for id, k := range s.ids {
		if k == key {
			return id
		}
	}
	return 0
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	for id, key := range s.ids {
		owner := s.p.Owner(key)
		var srv any
		if owner != 0 {
			srv = map[string]int64{"id": owner}
		}
		switch r.PathValue("family") {
		case "v4":
			if key.Is4() && (r.URL.Query().Get("ip") == "" || r.URL.Query().Get("ip") == key.String()) {
				out = append(out, map[string]any{"id": id, "ip": key.String(), "cidrSuffix": 32, "server": srv})
			}
		case "v6":
			for pfx, k := range s.prefixes {
				if k == key {
					out = append(out, map[string]any{
						"id": id, "networkPrefix": pfx.Addr().String(), "networkPrefixLength": pfx.Bits(), "server": srv,
					})
				}
			}
		}
	}
	writeJSON(w, 200, out)
}

func (s *server) route(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		ServerID int64 `json:"serverId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ServerID == 0 {
		writeJSON(w, 400, map[string]string{msgKey: "bad request"})
		return
	}
	s.mu.Lock()
	key, ok := s.ids[id]
	s.mu.Unlock()
	if !ok {
		writeJSON(w, 404, map[string]string{msgKey: "not found"})
		return
	}
	task, err := s.p.Route(r.Context(), key, id, body.ServerID)
	var pe *provider.Error
	if errors.As(err, &pe) && pe.Class == provider.ClassRateLimited {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, 429, map[string]string{msgKey: "Too many failover IP routing requests"})
		return
	}
	if err != nil {
		writeJSON(w, 503, map[string]string{msgKey: "unavailable"})
		return
	}
	writeJSON(w, 202, map[string]string{"uuid": task, "state": "PENDING"})
}

func (s *server) task(w http.ResponseWriter, r *http.Request) {
	state, _, _ := s.p.Task(r.Context(), r.PathValue("id"))
	out := "RUNNING"
	if state == provider.TaskFinished {
		out = "FINISHED"
	}
	writeJSON(w, 200, map[string]string{"uuid": r.PathValue("id"), "state": out})
}

func (s *server) state(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	owners := map[string]int64{}
	for _, key := range s.ids {
		owners[key.String()] = s.p.Owner(key)
	}
	writeJSON(w, 200, map[string]any{"owners": owners, "routes": s.p.RouteCount()})
}

func (s *server) setState(w http.ResponseWriter, r *http.Request) {
	a, err := netip.ParseAddr(r.URL.Query().Get("address"))
	srv, err2 := strconv.ParseInt(r.URL.Query().Get("server"), 10, 64)
	if err != nil || err2 != nil {
		writeJSON(w, 400, map[string]string{msgKey: "address and server are required"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idOf(a) == 0 {
		writeJSON(w, 404, map[string]string{msgKey: "unknown address"})
		return
	}
	s.p.SetOwner(a, srv)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}
