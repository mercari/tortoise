/*
MIT License

Copyright (c) 2023 mercari

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.

*/

package main

import (
	"context"
	"flag"
	"os"
	"time"

	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	v2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
	"k8s.io/client-go/informers"
	kube_client "k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"

	autoscalingv2 "github.com/mercari/tortoise/api/autoscaling/v2"
	v1 "github.com/mercari/tortoise/api/core/v1"
	autoscalingv1alpha1 "github.com/mercari/tortoise/api/v1alpha1"
	autoscalingv1beta3 "github.com/mercari/tortoise/api/v1beta3"
	"github.com/mercari/tortoise/internal/controller"
	"github.com/mercari/tortoise/pkg/config"
	"github.com/mercari/tortoise/pkg/hpa"
	"github.com/mercari/tortoise/pkg/metrics"
	"github.com/mercari/tortoise/pkg/pod"
	"github.com/mercari/tortoise/pkg/recommender"
	"github.com/mercari/tortoise/pkg/scaleops"
	"github.com/mercari/tortoise/pkg/scaletarget"
	"github.com/mercari/tortoise/pkg/tortoise"
	"github.com/mercari/tortoise/pkg/vpa"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(autoscalingv1alpha1.AddToScheme(scheme))
	utilruntime.Must(autoscalingv1beta3.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")

	// Tortoise specific flags
	var configPath string
	var logLevel string
	flag.StringVar(&configPath, "config", "", "The path to the config file.")
	flag.StringVar(&logLevel, "log-level", "DEBUG", "The log level: DEBUG, INFO, or ERROR")
	flag.Parse()

	level, err := zapcore.ParseLevel(logLevel)
	if err != nil {
		setupLog.Error(err, "failed to parse log level, valid values are DEBUG, INFO, or ERROR")
		os.Exit(1)
	}
	zapconfig := zap.NewProductionConfig()
	zapconfig.Level = zap.NewAtomicLevelAt(level)
	zapconfig.DisableStacktrace = true
	zapconfig.Sampling = nil
	zapconfig.OutputPaths = []string{"stdout"}
	zapconfig.ErrorOutputPaths = []string{"stderr"}
	l, err := zapconfig.Build()
	if err != nil {
		setupLog.Error(err, "failed to create logger")
		os.Exit(1)
	}

	ctrl.SetLogger(zapr.NewLogger(l))

	config, err := config.ParseConfig(configPath)
	if err != nil {
		setupLog.Error(err, "failed to load config")
		os.Exit(1)
	}

	setupLog.Info("config", "config", *config)

	// Set the global disable mode metric
	metrics.SetGlobalDisableMode(config.GlobalDisableMode)

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "76c4d78a.mercari.com",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
	eventRecorder := mgr.GetEventRecorderFor("tortoise-controller")

	// Initialize ScaleOps service for detecting ScaleOps-managed workloads
	scaleopsService := scaleops.New(mgr.GetClient())

	tortoiseService, err := tortoise.New(mgr.GetClient(), eventRecorder, config.RangeOfMinMaxReplicasRecommendationHours, config.TimeZone, config.TortoiseUpdateInterval, config.GatheringDataPeriodType, config.GlobalDisableMode, config.ExcludedNamespaces, scaleopsService)
	if err != nil {
		setupLog.Error(err, "unable to start tortoise service")
		os.Exit(1)
	}

	vpaClient, err := vpa.New(mgr.GetConfig(), eventRecorder)
	if err != nil {
		setupLog.Error(err, "unable to start vpa client")
		os.Exit(1)
	}

	hpaService, err := hpa.New(mgr.GetClient(), eventRecorder, config.ReplicaReductionFactor, config.MaximumTargetResourceUtilization, config.HPATargetUtilizationMaxIncrease, config.HPATargetUtilizationUpdateInterval, config.DefaultHPABehavior, config.MaximumMinReplicas, config.MaximumMaxReplicas, int32(config.MinimumMinReplicas), config.HPAExternalMetricExclusionRegex, config.EmergencyModeGracePeriod, config.GlobalDisableMode, config.ExcludedNamespaces, scaleopsService)
	if err != nil {
		setupLog.Error(err, "unable to start hpa service")
		os.Exit(1)
	}

	if err = (&controller.TortoiseReconciler{
		Scheme:             mgr.GetScheme(),
		HpaService:         hpaService,
		VpaService:         vpaClient,
		ScaleTargetService: scaletarget.New(mgr.GetClient(), config.IstioSidecarProxyDefaultCPU, config.IstioSidecarProxyDefaultMemory, eventRecorder),
		RecommenderService: recommender.New(
			config.MaxReplicasRecommendationMultiplier,
			config.MinReplicasRecommendationMultiplier,
			config.MaximumTargetResourceUtilization,
			config.MinimumTargetResourceUtilization,
			config.MinimumMinReplicas,
			config.PreferredMaxReplicas,
			config.MinimumCPURequest,
			config.MinimumMemoryRequest,
			config.MinimumCPURequestPerContainer,
			config.MinimumMemoryRequestPerContainer,
			config.MaximumCPURequest,
			config.MaximumMemoryRequest,
			config.MaximumMaxReplicas,
			config.MaxAllowedScalingDownRatio,
			config.BufferRatioOnVerticalResource,
			config.FeatureFlags,
			eventRecorder,
		),
		TortoiseService: tortoiseService,
		Interval:        config.TortoiseUpdateInterval,
		EventRecorder:   eventRecorder,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Tortoise")
		os.Exit(1)
	}
	if err = (&controller.ScheduledScalingReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ScheduledScaling")
		os.Exit(1)
	}
	if err = (&autoscalingv1beta3.Tortoise{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "Tortoise")
		os.Exit(1)
	}
	if err = (&autoscalingv1alpha1.ScheduledScaling{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "ScheduledScaling")
		os.Exit(1)
	}
	//+kubebuilder:scaffold:builder

	hpaWebhook := autoscalingv2.New(tortoiseService, hpaService)

	const (
		defaultResyncPeriod                        = 10 * time.Minute
		statusUpdateInterval                       = 10 * time.Second
		scaleCacheEntryLifetime      time.Duration = time.Hour
		scaleCacheEntryFreshnessTime time.Duration = 10 * time.Minute
		scaleCacheEntryJitterFactor  float64       = 1.
	)

	kubeClient := kube_client.NewForConfigOrDie(mgr.GetConfig())
	factory := informers.NewSharedInformerFactory(kubeClient, defaultResyncPeriod)

	controllerFetcher := controllerfetcher.NewControllerFetcher(mgr.GetConfig(), kubeClient, factory, scaleCacheEntryFreshnessTime, scaleCacheEntryLifetime, scaleCacheEntryJitterFactor)

	ctx, cancel := context.WithCancel(context.Background())
	controllerFetcher.Start(ctx, 1*time.Second)
	defer cancel()

	podService, err := pod.New(config.ResourceLimitMultiplier, config.MinimumCPULimit, controllerFetcher, config.FeatureFlags)
	if err != nil {
		setupLog.Error(err, "unable to create pod service")
		os.Exit(1)
	}
	podWebhook := v1.New(tortoiseService, podService)

	if err = ctrl.NewWebhookManagedBy(mgr).
		WithDefaulter(hpaWebhook).
		WithValidator(hpaWebhook).
		For(&v2.HorizontalPodAutoscaler{}).
		Complete(); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "HorizontalPodAutoscaler")
		os.Exit(1)
	}

	if err = ctrl.NewWebhookManagedBy(mgr).
		WithDefaulter(podWebhook).
		For(&corev1.Pod{}).
		Complete(); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "Pod")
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
