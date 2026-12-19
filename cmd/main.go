package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/Marauderrrr/nutanix-lb-operator/internal/controller"
	"github.com/Marauderrrr/nutanix-lb-operator/internal/nutanix"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	var (
		opts        controller.Options
		targetMode  string
		metricsAddr string
		probeAddr   string
		leaderElect bool
		concurrency int
		resync      time.Duration
		pcHost      string
		pcPort      int
		pcInsecure  bool
		pcCAFile    string
		hcInterval  int
		hcTimeout   int
		hcHealthy   int
		hcUnhealthy int
	)
	defPort, _ := strconv.Atoi(envOr("NUTANIX_PORT", "9440"))
	defInsecure, _ := strconv.ParseBool(envOr("NUTANIX_INSECURE", "false"))

	flag.StringVar(&opts.ClusterName, "cluster-name", envOr("CLUSTER_NAME", "kubernetes"), "Name of this Kubernetes cluster; prefixes and tags every Nutanix session so clusters can share one Prism Central.")
	flag.StringVar(&opts.LoadBalancerClass, "load-balancer-class", controller.DefaultLoadBalancerClass, "spec.loadBalancerClass served by this operator.")
	flag.BoolVar(&opts.HandleDefaultClass, "handle-default-class", false, "Also serve LoadBalancer Services with no loadBalancerClass. Only enable if no other LB implementation (e.g. Cilium LB IPAM) is active.")
	flag.StringVar(&opts.DefaultVPC, "default-vpc", os.Getenv("NUTANIX_VPC"), "Default Flow VPC UUID.")
	flag.StringVar(&opts.DefaultVIPSubnet, "default-vip-subnet", os.Getenv("NUTANIX_VIP_SUBNET"), "Default subnet UUID VIPs are allocated from.")
	flag.StringVar(&opts.DefaultTargetSubnet, "default-target-subnet", os.Getenv("NUTANIX_TARGET_SUBNET"), "Default subnet UUID used to pick the node VM NIC to target (optional).")
	flag.StringVar(&targetMode, "default-target-mode", "nics", "Default target mode: nics or category.")
	flag.StringVar(&opts.DefaultCategory, "default-target-category", os.Getenv("NUTANIX_TARGET_CATEGORY"), "Default key=value category for category target mode.")
	flag.IntVar(&hcInterval, "health-check-interval", 0, "Default health check interval in seconds (0 = Nutanix default).")
	flag.IntVar(&hcTimeout, "health-check-timeout", 0, "Default health check timeout in seconds (0 = Nutanix default).")
	flag.IntVar(&hcHealthy, "health-check-healthy-threshold", 0, "Default healthy threshold (0 = Nutanix default).")
	flag.IntVar(&hcUnhealthy, "health-check-unhealthy-threshold", 0, "Default unhealthy threshold (0 = Nutanix default).")

	flag.StringVar(&pcHost, "prism-central-host", os.Getenv("NUTANIX_ENDPOINT"), "Prism Central hostname or IP.")
	flag.IntVar(&pcPort, "prism-central-port", defPort, "Prism Central port.")
	flag.BoolVar(&pcInsecure, "prism-central-insecure", defInsecure, "Skip TLS verification of Prism Central.")
	flag.StringVar(&pcCAFile, "prism-central-ca-file", os.Getenv("NUTANIX_CA_FILE"), "Optional PEM CA bundle for Prism Central.")

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Metrics endpoint address (0 disables).")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Health probe address.")
	flag.BoolVar(&leaderElect, "leader-elect", true, "Enable leader election so only one replica acts.")
	flag.IntVar(&concurrency, "concurrency", 4, "Services reconciled in parallel.")
	flag.DurationVar(&resync, "resync-period", 10*time.Minute, "How often every Service is re-checked against Nutanix to correct drift.")

	zapOpts := zap.Options{}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	setupLog := ctrl.Log.WithName("setup")

	opts.DefaultTargetMode = controller.TargetMode(targetMode)
	opts.DefaultHealthCheck = controller.HealthCheckSpec{
		IntervalSecs: hcInterval, TimeoutSecs: hcTimeout, SuccessThreshold: hcHealthy, FailureThreshold: hcUnhealthy,
	}

	pcCfg := nutanix.Config{
		Host:     pcHost,
		Port:     pcPort,
		Username: os.Getenv("NUTANIX_USERNAME"),
		Password: os.Getenv("NUTANIX_PASSWORD"),
		Insecure: pcInsecure,
	}
	if pcCAFile != "" {
		b, err := os.ReadFile(pcCAFile)
		if err != nil {
			setupLog.Error(err, "reading CA file")
			os.Exit(1)
		}
		pcCfg.CACert = b
	}
	ntnx, err := nutanix.NewSDKClient(pcCfg)
	if err != nil {
		setupLog.Error(err, "configuring Nutanix client (set NUTANIX_ENDPOINT, NUTANIX_USERNAME, NUTANIX_PASSWORD)")
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "nutanix-lb-operator.lb.nutanix.com",
		Cache:                  cache.Options{SyncPeriod: &resync},
	})
	if err != nil {
		setupLog.Error(err, "creating manager")
		os.Exit(1)
	}

	r := &controller.ServiceReconciler{
		Client:   mgr.GetClient(),
		Nutanix:  ntnx,
		Recorder: mgr.GetEventRecorderFor("nutanix-lb-operator"),
		Opts:     opts,
	}
	if err := r.SetupWithManager(mgr, concurrency); err != nil {
		setupLog.Error(err, "setting up controller")
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		panic(err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		panic(err)
	}

	setupLog.Info(fmt.Sprintf("starting; serving loadBalancerClass %q (default class: %v), cluster %q",
		opts.LoadBalancerClass, opts.HandleDefaultClass, opts.ClusterName))
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "manager exited")
		os.Exit(1)
	}
}
