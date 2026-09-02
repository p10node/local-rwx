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
	utilversion "k8s.io/apimachinery/pkg/util/version"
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
	var showVersion, recoverEndpoints, agentMode, enableDedicated bool
	var namespace, serverImage, agentHostRoot, agentStoragePath, agentListen string
	var sharedServerGCGrace, sharedServerGCInterval time.Duration
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.BoolVar(&recoverEndpoints, "recover", false, "recreate missing NFS Services at ClusterIPs recorded in existing PVs before starting")
	flag.BoolVar(&agentMode, "agent", false, "run the per-node NFS client and free-space preflight agent")
	flag.BoolVar(&enableDedicated, "enable-dedicated", false, "provision dedicated-mode volumes; experimental, per-volume network isolation is not portable across CNIs")
	flag.StringVar(&agentHostRoot, "agent-host-root", "/host", "host filesystem mount used by the agent")
	flag.StringVar(&agentStoragePath, "agent-storage-path", localagent.DefaultStoragePath, "absolute host storage path represented by free-space telemetry")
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
		if err := localagent.RunForPathInNamespace(ctx, client, recorder, os.Getenv("NODE_NAME"), agentHostRoot, agentStoragePath, agentListen, namespace); err != nil {
			fatal(err, "run local-rwx node agent")
		}
		return
	}
	serverVersion, err := client.Discovery().ServerVersion()
	if err != nil {
		fatal(err, "discover Kubernetes server version")
	}
	if err := validateKubernetesVersion(serverVersion.GitVersion); err != nil {
		fatal(err, "validate Kubernetes compatibility")
	}
	servers := nfs.NewEnsurer(client, namespace, serverImage)
	directories := provisioner.NewJobDirectoryManager(client, namespace, serverImage)
	backend := provisioner.New(client, servers, directories, recorder)
	backend.SetReportNamespace(namespace)
	if enableDedicated {
		backend.EnableDedicated()
		ctrl.Log.Info("dedicated mode enabled; per-volume network isolation is not portable across CNIs and is not covered by release acceptance")
	}
	if err := backend.InitializeMetrics(ctx); err != nil {
		fatal(err, "initialize volume metrics from existing PVs")
	}
	informerFactory := informers.NewSharedInformerFactory(client, 15*time.Minute)
	claimInformer := informerFactory.Core().V1().PersistentVolumeClaims().Informer()
	volumeInformer := informerFactory.Core().V1().PersistentVolumes().Informer()
	classInformer := informerFactory.Storage().V1().StorageClasses().Informer()
	controller := ext.NewProvisionController(klog.Background(), client, provisioner.ProvisionerName, backend,
		ext.LeaderElection(false), ext.MetricsPort(8080), ext.AddFinalizer(true),
		ext.ClaimsInformer(claimInformer), ext.VolumesInformer(volumeInformer), ext.ClassesInformer(classInformer))
	informerFactory.Start(ctx.Done())
	cachesSynced := func() bool {
		return claimInformer.HasSynced() && volumeInformer.HasSynced() && classInformer.HasSynced()
	}

	scheme := runtime.NewScheme()
	_ = clientscheme.AddToScheme(scheme)
	manager, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  ":8081",
		LeaderElection:          true,
		LeaderElectionID:        "local-rwx-controller.p10node.io",
		LeaderElectionNamespace: namespace,
	})
	if err != nil {
		fatal(err, "create controller-runtime manager")
	}
	if err := manager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		fatal(err, "register health check")
	}
	if err := manager.AddReadyzCheck("readyz", provisionerReadiness(controller.HasRun, cachesSynced)); err != nil {
		fatal(err, "register readiness check")
	}
	leaderWork := &leaderOwnedControllers{
		recover: func(leaderCtx context.Context) error {
			if !recoverEndpoints {
				return nil
			}
			if err := provisioner.RecoverServers(leaderCtx, client, servers); err != nil {
				return fmt.Errorf("recover immutable NFS endpoints: %w", err)
			}
			ctrl.Log.Info("recovered immutable NFS endpoints from PV annotations")
			return nil
		},
		reconcileImages: func(leaderCtx context.Context) error {
			recorded, err := provisioner.RecordedEndpointIPs(leaderCtx, client)
			if err != nil {
				return fmt.Errorf("read immutable endpoint addresses from managed PVs: %w", err)
			}
			skipped, err := servers.ReconcileServerImages(leaderCtx, recorded)
			for _, endpoint := range skipped {
				ctrl.Log.Info("left an NFS server endpoint at its current image because it has no available replica; it is reconciled at the next leadership acquisition, so restart the controller once the endpoint is back", "endpoint", endpoint)
			}
			return err
		},
		runGC: func(leaderCtx context.Context) {
			runSharedServerGC(leaderCtx, sharedServerGCInterval, sharedServerGCGrace, servers, time.Now, func(err error) {
				ctrl.Log.Error(err, "garbage collect idle shared NFS endpoints")
			})
		},
		runProvisioner: controller.Run,
	}
	if err := manager.Add(leaderWork); err != nil {
		fatal(err, "register leader-owned storage controllers")
	}

	ctrl.Log.Info("starting local-rwx controller", "version", version, "namespace", namespace)
	if err := manager.Start(ctx); err != nil {
		fatal(err, "run controller-runtime manager")
	}
}

type leaderOwnedControllers struct {
	recover         func(context.Context) error
	reconcileImages func(context.Context) error
	runGC           func(context.Context)
	runProvisioner  func(context.Context)
}

func (*leaderOwnedControllers) NeedLeaderElection() bool { return true }

func (c *leaderOwnedControllers) Start(ctx context.Context) error {
	if c.recover != nil {
		if err := c.recover(ctx); err != nil {
			return err
		}
	}
	if c.reconcileImages != nil {
		if err := c.reconcileImages(ctx); err != nil {
			return fmt.Errorf("reconcile NFS server images for release upgrade: %w", err)
		}
	}
	if c.runGC != nil {
		go c.runGC(ctx)
	}
	if c.runProvisioner != nil {
		c.runProvisioner(ctx)
	}
	return nil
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

func validateKubernetesVersion(gitVersion string) error {
	current, err := utilversion.ParseGeneric(gitVersion)
	if err != nil {
		return fmt.Errorf("cannot parse Kubernetes server version %q: %w", gitVersion, err)
	}
	minimum := utilversion.MustParseGeneric("1.35.0")
	if current.LessThan(minimum) {
		return fmt.Errorf("kubernetes %s is unsupported; local-rwx v0.3.0 requires Kubernetes 1.35 or newer", gitVersion)
	}
	maximum := utilversion.MustParseGeneric("1.38.0")
	if !current.LessThan(maximum) {
		return fmt.Errorf("kubernetes %s is unsupported by local-rwx v0.3.0; use a tested Kubernetes 1.35, 1.36, or 1.37 release", gitVersion)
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
