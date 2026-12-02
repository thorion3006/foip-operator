//go:build e2e

// Package e2e runs the operator on a multi-node kind cluster against the fake
// netcup API. Agents really add and remove the address on the kind node
// interfaces, and kube-proxy really serves the healthCheckNodePort.
package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	ns      = "foip-system"
	addr    = "198.51.100.10"
	image   = "localhost/foip-operator:e2e"
	release = "foip-operator"
)

var (
	containerTool = env("CONTAINER_TOOL", "docker")
	kindBin       = env("KIND", "kind")
	cluster       = env("KIND_CLUSTER", "foip-operator-test-e2e")
	workers       []string
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

func kubectl(t *testing.T, args ...string) string { t.Helper(); return run(t, "kubectl", args...) }

func eventually(t *testing.T, timeout time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

type status struct {
	Phase   string   `json:"phase"`
	Owner   string   `json:"owner"`
	Holders []string `json:"holders"`
}

func faStatus(t *testing.T) status {
	out, err := exec.Command("kubectl", "get", "failoveraddress", "public", "-o", "jsonpath={.status}").Output()
	var s status
	if err == nil {
		_ = json.Unmarshal(out, &s)
	}
	return s
}

// providerOwner asks the fake netcup API (through the controller's network).
func providerOwner(t *testing.T) string {
	out, err := exec.Command("kubectl", "-n", ns, "exec", "deploy/fake-netcup", "--", "/fake-netcup", "-state").CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func nodeHolds(t *testing.T, node string) bool {
	out, err := exec.Command(containerTool, "exec", node, "ip", "-o", "addr", "show").CombinedOutput()
	return err == nil && strings.Contains(string(out), " "+addr+"/32 ")
}

func moveGateway(t *testing.T, node string) {
	kubectl(t, "-n", "e2e-gateway", "patch", "deploy", "gateway", "--type=merge",
		"-p", fmt.Sprintf(`{"spec":{"template":{"spec":{"nodeSelector":{"kubernetes.io/hostname":%q}}}}}`, node))
	kubectl(t, "-n", "e2e-gateway", "rollout", "status", "deploy/gateway", "--timeout=120s")
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func setup(t *testing.T) {
	root, _ := filepath.Abs("../..")
	tar := filepath.Join(t.TempDir(), "image.tar")
	run(t, containerTool, "build", "--target", "e2e", "-t", image, root)
	run(t, containerTool, "save", "-o", tar, image)
	run(t, kindBin, "load", "image-archive", tar, "--name", cluster)

	names := strings.Fields(kubectl(t, "get", "nodes", "-l", "!node-role.kubernetes.io/control-plane", "-o", "jsonpath={.items[*].metadata.name}"))
	slices.Sort(names)
	if len(names) < 3 {
		t.Fatalf("need 3 workers, got %v", names)
	}
	workers = names[:3]
	for i, n := range workers {
		kubectl(t, "annotate", "node", n, "--overwrite", fmt.Sprintf("foip.noshoes.xyz/server-id=%d", i+1))
	}
	_ = exec.Command("kubectl", "create", "namespace", ns).Run()

	m, err := os.ReadFile("manifests.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The provider starts out routing to worker 2, which has no gateway endpoint.
	r := strings.NewReplacer("__IMAGE__", image, "__ADDRESSES__", addr+"=2", "__GATEWAY_NODE__", workers[0])
	f := filepath.Join(t.TempDir(), "m.yaml")
	if err := os.WriteFile(f, []byte(r.Replace(string(m))), 0o600); err != nil {
		t.Fatal(err)
	}
	kubectl(t, "apply", "-f", f)
	kubectl(t, "-n", ns, "rollout", "status", "deploy/fake-netcup", "--timeout=120s")
	kubectl(t, "-n", "e2e-gateway", "rollout", "status", "deploy/gateway", "--timeout=180s")

	run(t, "helm", "upgrade", "--install", release, filepath.Join(root, "charts/foip-operator"), "-n", ns, "--wait", "--timeout", "180s",
		"--set", "image.repository=localhost/foip-operator", "--set", "image.tag=e2e", "--set", "image.pullPolicy=Never",
		"--set", "logLevel=debug",
		"--set-json", `controller.extraEnv=[{"name":"NETCUP_API_BASE_URL","value":"http://fake-netcup.foip-system:8080"}]`,
		"--set-json", `failoverAddresses=[{"name":"public","address":"`+addr+`","provider":{"netcup":{"credentialsSecret":"netcup-scp"},"minRouteIntervalSeconds":0,"syncSeconds":10},"health":{"intervalSeconds":2,"failureThreshold":3,"successThreshold":2},"releaseDelaySeconds":5}]`)
}

func TestFailover(t *testing.T) {
	setup(t)
	a, b, c := workers[0], workers[1], workers[2]

	t.Run("owner without local endpoints is replaced", func(t *testing.T) {
		// Adopts worker 2 (provider owner), finds it has no endpoint, moves to worker 1.
		eventually(t, 120*time.Second, "failover to "+a, func() bool {
			s := faStatus(t)
			return s.Owner == a && s.Phase == "Ready" && providerOwner(t) == addr+"=1"
		})
		eventually(t, 60*time.Second, "address only on "+a, func() bool {
			return nodeHolds(t, a) && !nodeHolds(t, b) && !nodeHolds(t, c)
		})
		ip := kubectl(t, "-n", "e2e-gateway", "get", "svc", "gateway", "-o", "jsonpath={.status.loadBalancer.ingress[0].ip}")
		if ip != addr {
			t.Fatalf("Service status IP = %q", ip)
		}
	})

	t.Run("gateway moves, all nodes stay Ready", func(t *testing.T) {
		moveGateway(t, c)
		eventually(t, 120*time.Second, "failover to "+c, func() bool {
			s := faStatus(t)
			return s.Owner == c && s.Phase == "Ready" && providerOwner(t) == addr+"=3" && slices.Equal(s.Holders, []string{c})
		})
		eventually(t, 60*time.Second, "address moved to "+c, func() bool { return nodeHolds(t, c) && !nodeHolds(t, a) })
	})

	t.Run("agent restart keeps the address", func(t *testing.T) {
		kubectl(t, "-n", ns, "delete", "pod", "-l", "app.kubernetes.io/component=agent", "--field-selector", "spec.nodeName="+c, "--wait=true")
		if !nodeHolds(t, c) {
			t.Fatal("agent shutdown must not remove the address")
		}
	})

	t.Run("deletion releases everywhere", func(t *testing.T) {
		kubectl(t, "delete", "failoveraddress", "public", "--wait=true", "--timeout=120s")
		for _, n := range workers {
			if nodeHolds(t, n) {
				t.Fatalf("%s still holds the address", n)
			}
		}
		ip := kubectl(t, "-n", "e2e-gateway", "get", "svc", "gateway", "-o", "jsonpath={.status.loadBalancer.ingress}")
		if ip != "" {
			t.Fatalf("Service status not cleared: %s", ip)
		}
	})
}
