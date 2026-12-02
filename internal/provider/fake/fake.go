// Package fake is an in-memory provider.Provider for tests. It enforces the
// netcup routing limits so budget handling can be tested.
package fake

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/thorion3006/foip-operator/internal/provider"
)

// Provider is a fake netcup account.
type Provider struct {
	mu sync.Mutex
	// Owners maps a failover address to its server ID.
	Owners map[netip.Addr]int64
	// RouteDelay is how long a route takes to show up.
	RouteDelay time.Duration
	// FailRoutes makes the next N routes fail with a transient error.
	FailRoutes int
	// LookupErr, when set, is returned by Lookup.
	LookupErr error
	// Now returns the current time (default time.Now).
	Now func() time.Time

	Routes  []RouteCall
	pending map[string]pendingRoute
	history []time.Time
	nextID  int
}

// RouteCall records one Route request.
type RouteCall struct {
	Addr     netip.Addr
	ServerID int64
	At       time.Time
}

type pendingRoute struct {
	addr   netip.Addr
	server int64
	at     time.Time
}

// New returns a fake with the given initial owners.
func New(owners map[netip.Addr]int64) *Provider {
	if owners == nil {
		owners = map[netip.Addr]int64{}
	}
	return &Provider{Owners: owners, pending: map[string]pendingRoute{}}
}

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Provider) settle() {
	now := p.now()
	for id, r := range p.pending {
		if !now.Before(r.at) {
			p.Owners[r.addr] = r.server
			delete(p.pending, id)
		}
	}
}

// Lookup implements provider.Provider.
func (p *Provider) Lookup(_ context.Context, addr netip.Addr) (provider.Assignment, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.LookupErr != nil {
		return provider.Assignment{}, p.LookupErr
	}
	p.settle()
	owner, ok := p.Owners[addr]
	if !ok {
		return provider.Assignment{}, &provider.Error{Class: provider.ClassNotFound, Message: "not found"}
	}
	return provider.Assignment{ID: 17, ServerID: owner}, nil
}

// Route implements provider.Provider and enforces 10 routes / 5 min and 20 / hour.
func (p *Provider) Route(_ context.Context, addr netip.Addr, _, serverID int64) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	in5, in60 := 0, 0
	for _, t := range p.history {
		if now.Sub(t) < 5*time.Minute {
			in5++
		}
		if now.Sub(t) < time.Hour {
			in60++
		}
	}
	if in5 >= 10 || in60 >= 20 {
		return "", &provider.Error{Class: provider.ClassRateLimited, StatusCode: 429, RetryAfter: time.Minute, Message: "rate limited"}
	}
	p.history = append(p.history, now)
	p.Routes = append(p.Routes, RouteCall{Addr: addr, ServerID: serverID, At: now})
	if p.FailRoutes > 0 {
		p.FailRoutes--
		return "", &provider.Error{Class: provider.ClassTransient, StatusCode: 503, Message: "unavailable"}
	}
	p.nextID++
	id := fmt.Sprintf("task-%d", p.nextID)
	p.pending[id] = pendingRoute{addr: addr, server: serverID, at: now.Add(p.RouteDelay)}
	p.settle()
	return id, nil
}

// Task implements provider.Provider.
func (p *Provider) Task(_ context.Context, id string) (provider.TaskState, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settle()
	if _, ok := p.pending[id]; ok {
		return provider.TaskRunning, "", nil
	}
	return provider.TaskFinished, "", nil
}

// SetOwner simulates an out-of-band route.
func (p *Provider) SetOwner(addr netip.Addr, serverID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Owners[addr] = serverID
}

// Owner returns the current owner of addr.
func (p *Provider) Owner(addr netip.Addr) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settle()
	return p.Owners[addr]
}

// RouteCount returns the number of Route calls.
func (p *Provider) RouteCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.Routes)
}
