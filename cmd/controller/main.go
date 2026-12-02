// Command controller runs the foip-operator controller: ownership decisions,
// provider routing and the foip.noshoes.xyz/netcup loadBalancerClass.
package main

import (
	"context"
	"flag"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
	"github.com/thorion3006/foip-operator/internal/controller"
	"github.com/thorion3006/foip-operator/internal/health"
	"github.com/thorion3006/foip-operator/internal/metrics"
	"github.com/thorion3006/foip-operator/internal/provider/netcup"
	"github.com/thorion3006/foip-operator/internal/tracing"
)

var version = "dev"

func main() {
	var metricsAddr, probeAddr, namespace string
	var leaderElect, secureMetrics bool
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8443", "Metrics address (0 disables).")
	flag.BoolVar(&secureMetrics, "metrics-secure", true, "Serve metrics over HTTPS with authn/authz.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Health probe address.")
	flag.BoolVar(&leaderElect, "leader-elect", true, "Enable leader election.")
	flag.StringVar(&namespace, "namespace", os.Getenv("POD_NAMESPACE"), "Namespace that holds the credentials Secrets.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")

	if namespace == "" {
		log.Error(nil, "Namespace is not set (--namespace or POD_NAMESPACE)")
		os.Exit(1)
	}
	shutdown, err := tracing.Setup(context.Background(), "foip-controller", version)
	if err != nil {
		log.Error(err, "Could not set up tracing")
		os.Exit(1)
	}
	defer func() { _ = shutdown(context.Background()) }()

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(foipv2.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr, SecureServing: secureMetrics, FilterProvider: filterProvider(secureMetrics),
		},
		HealthProbeBindAddress:  probeAddr,
		LeaderElection:          leaderElect,
		LeaderElectionID:        "controller.foip.noshoes.xyz",
		LeaderElectionNamespace: namespace,
		// Only Secrets in our namespace are cached (and readable).
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}: {Namespaces: map[string]cache.Config{namespace: {}}},
		}},
	})
	if err != nil {
		log.Error(err, "Could not create manager")
		os.Exit(1)
	}
	metrics.RegisterController()

	tracker := health.NewTracker()
	trigger := make(chan event.GenericEvent, 64)
	loop := &controller.HealthLoop{Client: mgr.GetClient(), Tracker: tracker, Prober: health.NetProber{}, Trigger: trigger}
	if err := mgr.Add(loop); err != nil {
		log.Error(err, "Could not add health loop")
		os.Exit(1)
	}
	if err := (&controller.FailoverAddressReconciler{
		Client:    mgr.GetClient(),
		Recorder:  mgr.GetEventRecorder("foip-controller"),
		Providers: netcup.FactoryFromEnv(mgr.GetClient(), namespace),
		Tracker:   tracker,
		Trigger:   trigger,
	}).SetupWithManager(mgr); err != nil {
		log.Error(err, "Could not set up controller", "controller", "failoveraddress")
		os.Exit(1)
	}
	lb := &controller.ServiceReconciler{Client: mgr.GetClient(), Recorder: mgr.GetEventRecorder("foip-controller")}
	if err := lb.SetupWithManager(mgr); err != nil {
		log.Error(err, "Could not set up controller", "controller", "loadbalancer")
		os.Exit(1)
	}
	utilruntime.Must(mgr.AddHealthzCheck("healthz", healthz.Ping))
	utilruntime.Must(mgr.AddReadyzCheck("readyz", healthz.Ping))

	log.Info("Starting controller", "version", version, "namespace", namespace)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "Manager stopped")
		os.Exit(1)
	}
}
