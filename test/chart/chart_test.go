// Package chart renders the Helm chart and applies it to an envtest API server
// with server-side dry-run, so schema errors fail CI before a release.
package chart

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const values = `
metrics: {serviceMonitor: {enabled: true}, prometheusRule: {enabled: true}}
networkPolicy: {enabled: true}
observability: {otlp: {endpoint: "http://otel:4317"}}
failoverAddresses:
  - name: public
    address: 192.0.2.10
    provider: {netcup: {credentialsSecret: netcup}}
    services: [{namespace: gateway, name: public}]
    health: {nodeProbes: [{name: ssh, tcp: {port: 22}}]}
    trafficProbes: [{name: edge, http: {scheme: HTTPS, port: 443, path: /healthz, host: health.example.com}}]
  - name: public-v6
    address: "2001:db8:1::10"
    provider: {netcup: {credentialsSecret: netcup}}
`

// Kinds whose CRDs are not installed in envtest.
var skip = map[string]bool{"ServiceMonitor": true, "PrometheusRule": true}

func TestChartRendersValidManifests(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set")
	}
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	cmd := exec.Command("helm", "template", "foip", "../../charts/foip-operator", "-n", "foip-system", "-f", "-")
	cmd.Stdin = bytes.NewBufferString(values)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}

	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = env.Stop() }()
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ns := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "foip-system"},
	}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}

	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	kinds := map[string]int{}
	for {
		var obj unstructured.Unstructured
		if err := dec.Decode(&obj.Object); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
		if obj.Object == nil || skip[obj.GetKind()] {
			kinds[obj.GetKind()]++
			continue
		}
		kinds[obj.GetKind()]++
		if err := c.Create(ctx, &obj, client.DryRunAll); err != nil {
			t.Errorf("%s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
	for _, k := range []string{
		"Deployment", "DaemonSet", "ClusterRole", "FailoverAddress",
		"PrometheusRule", "ServiceMonitor", "NetworkPolicy", "PodDisruptionBudget",
	} {
		if kinds[k] == 0 {
			t.Errorf("chart rendered no %s", k)
		}
	}
}
