package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ext "sigs.k8s.io/sig-storage-lib-external-provisioner/v10/controller"

	localagent "github.com/p10node/local-rwx/internal/agent"
	"github.com/p10node/local-rwx/internal/nfs"
	"github.com/p10node/local-rwx/internal/provisioner"
)

var version = "dev"

func main() {
	var showVersion, recoverEndpoints, agentMode bool
	var namespace, serverImage, agentHostRoot, agentListen string
	var sharedServerGCGrace, sharedServerGCInterval time.Duration
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.BoolVar(&recoverEndpoints, "recover", false, "recreate missing NFS Services at ClusterIPs recorded in existing PVs before starting")
	flag.BoolVar(&agentMode, "agent", false, "run the per-node NFS client and free-space preflight agent")
	flag.StringVar(&agentHostRoot, "agent-host-root", "/host", "host filesystem mount used by the agent")
	flag.StringVar(&agentListen, "agent-listen", ":8082", "agent metrics listen address")
	flag.DurationVar(&sharedServerGCGrace, "shared-server-gc-grace", 10*time.Minute, "idle grace before removing a shared NFS endpoint after its last managed PV")
	flag.DurationVar(&sharedServerGCInterval, "shared-server-gc-interval", time.Minute, "interval between shared NFS endpoint garbage-collection scans")
	flag.StringVar(&namespace, "namespace", nfs.ServerNamespace, "namespace for NFS servers and leader election")
	flag.StringVar(&serverImage, "server-image", "ghcr.io/p10node/local-rwx-server:latest", "NFS server and directory helper image")
	zapOptions := zap.Options{Development: false}
	zapOptions.BindFlags(flag.CommandLine)
	flag.Parse()
	if showVersion {
		fmt.Println(version)
		return
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOptions)))
	if err := validateGCDurations(sharedServerGCGrace, sharedServerGCInterval); err != nil {
		fatal(err, "validate shared server GC configuration")
	}
	ctx := ctrl.SetupSignalHandler()
	config := ctrl.GetConfigOrDie()
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		fatal(err, "create Kubernetes client")
	}

	broadcaster := record.NewBroadcaster()
	defer broadcaster.Shutdown()
	broadcaster.StartStructuredLogging(0)
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: client.CoreV1().Events(corev1.NamespaceAll)})
	recorder := broadcaster.NewRecorder(clientscheme.Scheme, corev1.EventSource{Component: "local-rwx-controller"})
	if agentMode {
		if err := localagent.Run(ctx, client, recorder, os.Getenv("NODE_NAME"), agentHostRoot, agentListen); err != nil {
			fatal(err, "run local-rwx node agent")
		}
		return
	}
	servers := nfs.NewEnsurer(client, namespace, serverImage)
	go runSharedServerGC(ctx, sharedServerGCInterval, sharedServerGCGrace, servers, time.Now, func(err error) {
		ctrl.Log.Error(err, "garbage collect idle shared NFS endpoints")
	})
	if recoverEndpoints {
		if err := provisioner.RecoverServers(ctx, client, servers); err != nil {
			fatal(err, "recover immutable NFS endpoints")
		}
		ctrl.Log.Info("recovered immutable NFS endpoints from PV annotations")
	}
	directories := provisioner.NewJobDirectoryManager(client, namespace, serverImage)
	backend := provisioner.New(client, servers, directories, recorder)
	if err := backend.InitializeMetrics(ctx); err != nil {
		fatal(err, "initialize volume metrics from existing PVs")
	}
	informerFactory := informers.NewSharedInformerFactory(client, 15*time.Minute)
	claimInformer := informerFactory.Core().V1().PersistentVolumeClaims().Informer()
	volumeInformer := informerFactory.Core().V1().PersistentVolumes().Informer()
	classInformer := informerFactory.Storage().V1().StorageClasses().Informer()
	controller := ext.NewProvisionController(klog.Background(), client, provisioner.ProvisionerName, backend,
		ext.LeaderElection(true), ext.LeaderElectionNamespace(namespace), ext.MetricsPort(8080), ext.AddFinalizer(true),
		ext.ClaimsInformer(claimInformer), ext.VolumesInformer(volumeInformer), ext.ClassesInformer(classInformer))
	informerFactory.Start(ctx.Done())
	cachesSynced := func() bool {
		return claimInformer.HasSynced() && volumeInformer.HasSynced() && classInformer.HasSynced()
	}

	scheme := runtime.NewScheme()
	_ = clientscheme.AddToScheme(scheme)
	manager, err := ctrl.NewManager(config, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: ":8081"})
	if err != nil {
		fatal(err, "create controller-runtime manager")
	}
	if err := manager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		fatal(err, "register health check")
	}
	if err := manager.AddReadyzCheck("readyz", provisionerReadiness(controller.HasRun, cachesSynced)); err != nil {
		fatal(err, "register readiness check")
	}

	go controller.Run(ctx)
	ctrl.Log.Info("starting local-rwx controller", "version", version, "namespace", namespace)
	if err := manager.Start(ctx); err != nil {
		fatal(err, "run controller-runtime manager")
	}
}

type sharedServerGarbageCollector interface {
	GarbageCollectShared(context.Context, time.Duration, time.Time) error
}

func validateGCDurations(grace, interval time.Duration) error {
	if grace <= 0 {
		return fmt.Errorf("--shared-server-gc-grace must be positive")
	}
	if interval <= 0 {
		return fmt.Errorf("--shared-server-gc-interval must be positive")
	}
	return nil
}

func runSharedServerGC(ctx context.Context, interval, grace time.Duration, collector sharedServerGarbageCollector, now func() time.Time, reportError func(error)) {
	run := func() {
		if err := collector.GarbageCollectShared(ctx, grace, now()); err != nil && ctx.Err() == nil {
			reportError(err)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

func provisionerReadiness(hasRun, cachesSynced func() bool) healthz.Checker {
	return func(_ *http.Request) error {
		if !hasRun() {
			return fmt.Errorf("provisioner has not acquired leadership")
		}
		if !cachesSynced() {
			return fmt.Errorf("provisioner informer caches have not synchronized")
		}
		return nil
	}
}

func fatal(err error, action string) {
	ctrl.Log.Error(err, action)
	os.Exit(1)
}
