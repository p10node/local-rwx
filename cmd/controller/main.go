package main

import (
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

	"github.com/p10node/local-rwx/internal/nfs"
	"github.com/p10node/local-rwx/internal/provisioner"
)

var version = "dev"

func main() {
	var showVersion, recoverEndpoints bool
	var namespace, serverImage string
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.BoolVar(&recoverEndpoints, "recover", false, "recreate missing NFS Services at ClusterIPs recorded in existing PVs before starting")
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
	servers := nfs.NewEnsurer(client, namespace, serverImage)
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
