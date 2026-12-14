/*
Copyright 2026 The nested-provisioner Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"
	"path/filepath"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	nestedv1alpha1 "github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/phase/fabric"
	"github.com/jcpowermac/nested-provisioner/internal/phase/preflight"
	"github.com/jcpowermac/nested-provisioner/internal/phase/vcenter"
	"github.com/jcpowermac/nested-provisioner/internal/phase/vms"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/ensure"
	"github.com/vmware/govmomi/find"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(nestedv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	var maxConcurrentReconciles int
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", 8,
		"How many NestedEnvironments to reconcile at once. Must cover peak concurrent vSphere jobs "+
			"or new environments queue behind a 20-40 minute OVF deploy (design §14.1).")
	var sweepInterval time.Duration
	flag.DurationVar(&sweepInterval, "sweep-interval", 30*time.Minute,
		"How often to reclaim nested VMs whose NestedEnvironment and ci-op namespace are both gone. "+
			"0 disables the sweep (design §14.6).")
	var sweepCredentialsSecret string
	flag.StringVar(&sweepCredentialsSecret, "sweep-credentials-secret", "nested-vcenter",
		"Secret in --namespace holding one \"<vcenter>.username\"/\"<vcenter>.password\" pair per "+
			"hosting vCenter, for the sweep. It is configuration because the environments that named "+
			"it may be gone, and its key set is also which vCenters the sweep scans (design §14.6).")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	// The environments live in the controller's own namespace, and the
	// deployed RBAC is a Role apart from one read-only namespace existence check
	// (design §13.6), so the watch has to be namespaced too. Empty keeps the
	// cluster-wide watch the laptop uses.
	watchNamespace := flag.String("namespace", os.Getenv("WATCH_NAMESPACE"),
		"Namespace to watch; empty watches every namespace.")
	// -v is what people type (the klog habit), so it lands on the same knob as
	// --zap-log-level rather than being an unknown flag the pod dies on.
	verbosity := flag.Int("v", 0,
		"Verbosity, an alias for --zap-log-level: 0 is info, 1 or more is debug.")
	opts := zap.Options{
		Development: true,
		// Development mode defaults the stack trace threshold to WARN, which is
		// why every phase failure arrived buried under a controller-runtime
		// trace. Stacks are for errors that are actually bugs.
		StacktraceLevel: zapcore.ErrorLevel,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	// An explicit --zap-log-level wins, so a Deployment can pin the level.
	if level, ok := zapLevel(*verbosity, flagSet(flag.CommandLine, "v"), flagSet(flag.CommandLine, "zap-log-level")); ok {
		// The values are ours, so this cannot fail.
		_ = flag.CommandLine.Set("zap-log-level", level)
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Create watchers for metrics and webhooks certificates
	var metricsCertWatcher, webhookCertWatcher *certwatcher.CertWatcher

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		var err error
		webhookCertWatcher, err = certwatcher.New(
			filepath.Join(webhookCertPath, webhookCertName),
			filepath.Join(webhookCertPath, webhookCertKey),
		)
		if err != nil {
			setupLog.Error(err, "Failed to initialize webhook certificate watcher")
			os.Exit(1)
		}

		webhookTLSOpts = append(webhookTLSOpts, func(config *tls.Config) {
			config.GetCertificate = webhookCertWatcher.GetCertificate
		})
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: webhookTLSOpts,
	})

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	// No FilterProvider: the authn/authz filter for the metrics endpoint is what
	// pulls k8s.io/apiserver -- and with it grpc and the otel SDK -- into this
	// binary, for a metrics endpoint this Deployment does not serve
	// (--metrics-bind-address defaults to "0"). Deleting it removes that whole
	// dependency graph and nine reachable vulnerabilities with it. If metrics are
	// ever exposed, add the filter back and accept the graph.

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		var err error
		metricsCertWatcher, err = certwatcher.New(
			filepath.Join(metricsCertPath, metricsCertName),
			filepath.Join(metricsCertPath, metricsCertKey),
		)
		if err != nil {
			setupLog.Error(err, "to initialize metrics certificate watcher", "error", err)
			os.Exit(1)
		}

		metricsServerOptions.TLSOpts = append(metricsServerOptions.TLSOpts, func(config *tls.Config) {
			config.GetCertificate = metricsCertWatcher.GetCertificate
		})
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "c40859b8.openshift.io",
		Cache:                  cacheOptions(*watchNamespace),
		Client: client.Options{
			Cache: &client.CacheOptions{
				// The credentials Secret is read by name and never watched: caching it
				// would need list/watch on every Secret in the namespace, and the
				// deployed Role grants get only (design §13.6).
				DisableFor: []client.Object{&corev1.Secret{}},
			},
		},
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
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// One connection per vCenter, closed on shutdown: a client per reconcile
	// leaks a keepalive goroutine and a session (design §14.2, §14.10).
	cache := vsphere.NewCache(vsphere.CacheOptions{})
	defer cache.Close(context.Background())

	provisioner := vms.NewVSphereProvisioner(mgr.GetClient(), cache)
	appliance := vcenter.NewVSphereProvisioner(mgr.GetClient(), cache)
	nestedFabric := &fabric.VSphereFabric{
		Client: mgr.GetClient(),
		Cache:  cache,
		// The nested ESXi hosts authenticate as root, as the Ansible did
		// (addhosts_vcenter.yml:109).
		HostUsername: "root",
		HostPassword: os.Getenv("NESTED_HOST_PASSWORD"),
		// VMFS and the NFS mount are the fabric steps vcsim cannot model, so their
		// adapters are the only places a real disk or export is touched.
		DatastoreCreator: func(ctx context.Context, f *find.Finder, hostAddress string) (ensure.VMFSCreator, error) {
			return ensure.NewHostVMFSCreator(ctx, f, hostAddress)
		},
		NasCreator: func(ctx context.Context, f *find.Finder, hostAddress string) (ensure.NasCreator, error) {
			return ensure.NewHostNasCreator(ctx, f, hostAddress)
		},
	}
	phases := []controller.Phase{
		preflight.New(nil, mgr.GetClient(), cache),    // inputs proven before anything is cloned
		vms.New(provisioner, maxConcurrentReconciles), // the hosts
		vcenter.New(appliance),                        // a guest of the hosts, so it runs after them
		fabric.New(nestedFabric),                      // the nested vCenter's own configuration
	}

	if err := (&controller.Reconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		Phases: phases,
	}).SetupWithManager(mgr, maxConcurrentReconciles); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "NestedEnvironment")
		os.Exit(1)
	}
	// The GC sweep is a Runnable, not a controller: what it looks for (a VM whose
	// environment is gone) has no object to watch, so it cannot be an event
	// handler (design §5.7, §14.6).
	if err := mgr.Add(&controller.Sweeper{
		// Uncached: the second gate reads a cluster-scoped Namespace, which the
		// namespace-scoped manager cache answers by blocking forever (sweep.go).
		Client:     mgr.GetAPIReader(),
		Cache:      cache,
		Namespace:  *watchNamespace,
		SecretName: sweepCredentialsSecret,
		Interval:   sweepInterval,
	}); err != nil {
		setupLog.Error(err, "unable to add the GC sweep to the manager")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if metricsCertWatcher != nil {
		setupLog.Info("Adding metrics certificate watcher to manager")
		if err := mgr.Add(metricsCertWatcher); err != nil {
			setupLog.Error(err, "unable to add metrics certificate watcher to manager")
			os.Exit(1)
		}
	}

	if webhookCertWatcher != nil {
		setupLog.Info("Adding webhook certificate watcher to manager")
		if err := mgr.Add(webhookCertWatcher); err != nil {
			setupLog.Error(err, "unable to add webhook certificate watcher to manager")
			os.Exit(1)
		}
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

// cacheOptions scopes the manager's watches, and nothing else, to one namespace.
func cacheOptions(namespace string) cache.Options {
	if namespace == "" {
		return cache.Options{}
	}
	return cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}}
}

// flagSet reports whether name was given on the command line, as opposed to left
// at its default.
func flagSet(fs *flag.FlagSet, name string) bool {
	given := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			given = true
		}
	})
	return given
}

// zapLevel turns -v into the --zap-log-level value it stands for: 0 is info, 1 or
// more is debug. It reports false when -v was not given, or when --zap-log-level
// was, because then the explicit value is already the one to use.
func zapLevel(v int, verbosityGiven, levelGiven bool) (string, bool) {
	if !verbosityGiven || levelGiven {
		return "", false
	}
	if v > 0 {
		return "debug", true
	}
	return "info", true
}
