// Command agent runs on every node and holds failover addresses as the controller directs.
package main

import (
	"context"
	"flag"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
	"github.com/thorion3006/foip-operator/internal/agent"
	"github.com/thorion3006/foip-operator/internal/metrics"
	"github.com/thorion3006/foip-operator/internal/tracing"
)

var version = "dev"

func main() {
	var metricsAddr, probeAddr string
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0",
		"Metrics address (0 disables). Host network: pick a free port.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8082", "Health probe address (host network).")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")

	node := os.Getenv("NODE_NAME")
	if node == "" {
		log.Error(nil, "NODE_NAME is not set")
		os.Exit(1)
	}
	shutdown, err := tracing.Setup(context.Background(), "foip-agent", version)
	if err != nil {
		log.Error(err, "Could not set up tracing")
		os.Exit(1)
	}
	defer func() { _ = shutdown(context.Background()) }()

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(foipv2.AddToScheme(scheme))
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Node{}:         {Field: fields.OneTermEqualSelector("metadata.name", node)},
			&foipv2.FailoverNode{}: {Field: fields.OneTermEqualSelector("metadata.name", node)},
		}},
	})
	if err != nil {
		log.Error(err, "Could not create manager")
		os.Exit(1)
	}
	metrics.RegisterAgent()
	a := &agent.Agent{Client: mgr.GetClient(), NodeName: node, Version: version, Interfaces: agent.Netlink{}}
	if err := a.SetupWithManager(mgr); err != nil {
		log.Error(err, "Could not set up agent")
		os.Exit(1)
	}
	utilruntime.Must(mgr.AddHealthzCheck("healthz", healthz.Ping))
	utilruntime.Must(mgr.AddReadyzCheck("readyz", healthz.Ping))
	log.Info("Starting agent", "node", node, "version", version)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "Manager stopped")
		os.Exit(1)
	}
}
