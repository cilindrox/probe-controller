package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cilindrox/probe-controller/controllers"
	"github.com/cilindrox/probe-controller/internal/probe"
	"github.com/cilindrox/probe-controller/internal/provider"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
	version  = "dev"
)

// Register k8s types and Gateway API v1
func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))
}

func main() {
	var apiURL string
	var metricsAddr string
	var probeAddr string
	var providerName string
	var enableLeaderElection bool
	var showVersion bool

	flag.StringVar(&apiURL, "api-url", "", "External API URL.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&providerName, "provider", provider.Names()[0], "Uptime provider: "+strings.Join(provider.Names(), ", ")+".")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false, "Enable leader election for controller manager.")
	flag.BoolVar(&showVersion, "version", false, "Print version and exit.")
	flag.Parse()

	if showVersion {
		_, _ = fmt.Fprintln(os.Stdout, version)
		os.Exit(0)
	}

	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))

	if apiURL == "" {
		apiURL = os.Getenv("EXTERNAL_API_URL")
	}
	if apiURL == "" {
		setupLog.Error(nil, "missing required --api-url flag or EXTERNAL_API_URL environment variable")
		flag.Usage()
		os.Exit(2)
	}

	setupLog.Info("initializing the controller", "version", version)

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "probe-controller-leader",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	apiToken := os.Getenv("EXTERNAL_API_TOKEN")

	p, err := provider.New(providerName, probe.Config{
		BaseURL: apiURL,
		Token:   apiToken,
	})
	if err != nil {
		setupLog.Error(err, "invalid probe provider config")
		os.Exit(2)
	}

	// Register the HTTPRouteWatcher reconciler
	if err = (&controllers.HTTPRouteWatcher{
		Client:   mgr.GetClient(),
		Provider: p,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "HTTPRoute")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
