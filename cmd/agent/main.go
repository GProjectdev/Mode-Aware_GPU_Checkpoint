// Command agent executes the GPUCheckpoints assigned to its own node.
//
// It runs as a DaemonSet for two reasons and no others: the kubelet Checkpoint
// endpoint is per-node, and system mode needs hostPath access to
// /var/lib/gcr-data and the interceptor's signal directory.
package main

import (
	"flag"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/api/v1alpha1"
	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/internal/agent"
	"github.com/GProjectdev/Mode-Aware_GPU_Checkpoint/internal/kubelet"
)

var scheme = runtime.NewScheme()

func init() {
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		panic(err)
	}
}

func main() {
	var metricsAddr, probeAddr, nodeName string
	var checkpointTimeout time.Duration

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "metrics endpoint")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "probe endpoint")
	flag.StringVar(&nodeName, "node-name", os.Getenv("NODE_NAME"),
		"node this agent is responsible for (defaults to $NODE_NAME)")
	flag.DurationVar(&checkpointTimeout, "checkpoint-timeout", 10*time.Minute,
		"timeout for one kubelet Checkpoint API call")
	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog := ctrl.Log.WithName("setup")

	if nodeName == "" {
		setupLog.Error(nil, "node name is empty; set --node-name or NODE_NAME "+
			"(spec.nodeName via the downward API)")
		os.Exit(1)
	}

	kubeletClient, err := kubelet.NewClient()
	if err != nil {
		setupLog.Error(err, "unable to build kubelet client")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		// No leader election: every node runs one agent and each handles only
		// its own GPUCheckpoints.
		LeaderElection: false,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	reconciler := &agent.Reconciler{
		Client:            mgr.GetClient(),
		NodeName:          nodeName,
		GCR:               agent.NewGCRQuiescer(),
		FluidCR:           agent.NewFluidCRQuiescer(),
		Kubelet:           kubeletClient,
		CheckpointTimeout: checkpointTimeout,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to set up agent")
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

	setupLog.Info("starting agent", "node", nodeName)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "manager exited")
		os.Exit(1)
	}
}
