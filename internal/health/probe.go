// Package health runs probes and keeps per-node health verdicts with hysteresis.
package health

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
)

// Prober runs a probe against a host (an IP address).
type Prober interface {
	Probe(ctx context.Context, p foipv2.Probe, host string) error
}

// NetProber is the real Prober.
type NetProber struct{}

// Probe implements Prober. Errors are short and contain no response data.
func (NetProber) Probe(ctx context.Context, p foipv2.Probe, host string) error {
	timeout := time.Duration(p.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch {
	case p.TCP != nil:
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(p.TCP.Port))))
		if err != nil {
			return fmt.Errorf("tcp/%d: %w", p.TCP.Port, simplify(err))
		}
		return c.Close()
	case p.HTTP != nil:
		return probeHTTP(ctx, p.HTTP, host)
	default:
		return errors.New("probe has neither http nor tcp")
	}
}

// HealthCheckNodePort probes a Service's healthCheckNodePort, which kube-proxy and
// Cilium answer with 200 only when the node has a ready local endpoint.
func HealthCheckNodePort(ctx context.Context, prober Prober, host string, port int32) error {
	return prober.Probe(ctx, foipv2.Probe{
		Name: "healthchecknodeport", TimeoutSeconds: 2,
		HTTP: &foipv2.HTTPProbe{Scheme: "HTTP", Port: port, Path: "/healthz", ExpectedStatusMin: 200, ExpectedStatusMax: 299},
	}, host)
}

func probeHTTP(ctx context.Context, h *foipv2.HTTPProbe, host string) error {
	scheme := "http"
	if h.Scheme == "HTTPS" {
		scheme = "https"
	}
	path := h.Path
	if path == "" {
		path = "/"
	}
	url := scheme + "://" + net.JoinHostPort(host, strconv.Itoa(int(h.Port))) + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if h.Host != "" {
		req.Host = h.Host
	}
	serverName := h.ServerName
	if serverName == "" {
		serverName = h.Host
	}
	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			ServerName:         serverName,
			InsecureSkipVerify: h.InsecureSkipVerify, //nolint:gosec // opt-in per probe
		},
	}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("%s/%d: %w", scheme, h.Port, simplify(err))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	lo, hi := h.ExpectedStatusMin, h.ExpectedStatusMax
	if lo == 0 {
		lo = 200
	}
	if hi == 0 {
		hi = 399
	}
	if int32(resp.StatusCode) < lo || int32(resp.StatusCode) > hi {
		return fmt.Errorf("%s/%d: HTTP %d", scheme, h.Port, resp.StatusCode)
	}
	return nil
}

// simplify reduces network errors to a stable short form for status and events.
func simplify(err error) error {
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return errors.New("timeout")
	case errors.Is(err, syscall.ECONNREFUSED):
		return errors.New("connection refused")
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return errors.New("certificate verification failed")
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err
	}
	return err
}
