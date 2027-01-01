/*
Copyright 2026.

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
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	federationv1alpha1 "github.com/defilantech/llmkube/api/federation/v1alpha1"
	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/controller"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
	"github.com/defilantech/llmkube/internal/ocipublish"
	"github.com/defilantech/llmkube/internal/tracing"
	"github.com/defilantech/llmkube/internal/watchcanary"
	"github.com/defilantech/llmkube/internal/watchscope"
	"github.com/defilantech/llmkube/pkg/modelfetch"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
	// Version is the operator build version (set during build via ldflags,
	// same convention as cmd/metal-agent). Recorded as
	// status.observedVersion by FederationEdgeReconciler in --federation-role=edge.
	Version = "dev"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(inferencev1alpha1.AddToScheme(scheme))
	utilruntime.Must(federationv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme

	ctrlmetrics.Registry.MustRegister(llmkubemetrics.ControllerCollectors...)
}

// maxPodLogLineBytes bounds one line read from a container log. llama.cpp's
// own lines are short, but a scanner's default 64 KiB cap would abort the read
// on an unusually long line (a dumped request body, a stack trace) and turn a
// readable log into an "unknown" offload result.
const maxPodLogLineBytes = 1024 * 1024

// clientsetPodLogReader reads a serving pod's container log through the
// kubernetes clientset. It backs controller.PodLogReader in the production
// operator so the engine's offload result can be surfaced on
// status.acceleration (#1385).
type clientsetPodLogReader struct {
	cs kubernetes.Interface
}

// ReadPodLogs returns a container log's load-time window. Errors are returned
// verbatim so the reconcile path can treat a failed read as "unknown" without
// clobbering a previously-observed acceleration.
//
// The head is what matters and the kubelet offers no head option, so the stream
// is read until headLines is in hand and then closed rather than asking for
// TailLines: the offload result llama.cpp prints at load time is the first thing
// in the log, and a tail window loses it on any pod that has served real traffic
// (#1585 — the measured pod was 11k lines). Reading the whole log instead would
// be simpler but unbounded.
func (r *clientsetPodLogReader) ReadPodLogs(
	ctx context.Context,
	namespace, podName, containerName string,
	headLines int64,
) (string, error) {
	stream, err := r.cs.CoreV1().Pods(namespace).GetLogs(podName, &v1.PodLogOptions{
		Container: containerName,
	}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = stream.Close() }()

	var kept bytes.Buffer
	scanned := bufio.NewScanner(stream)
	scanned.Buffer(make([]byte, 0, 64*1024), maxPodLogLineBytes)
	for lines := int64(0); lines < headLines && scanned.Scan(); lines++ {
		kept.WriteString(scanned.Text())
		kept.WriteByte('\n')
	}
	if err := scanned.Err(); err != nil {
		return "", err
	}
	return kept.String(), nil
}

// nolint:gocyclo
func main() {
	if len(os.Args) > 1 && os.Args[1] == "publish-model" {
		if err := ocipublish.Run(context.Background(), os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "list-repo-files" {
		if err := controller.RunListRepoFiles(context.Background(), os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "fetch" {
		// modelfetch.Run writes its own operator-facing error line.
		if err := modelfetch.Run(context.Background(), os.Args[2:]); err != nil {
			os.Exit(1)
		}
		return
	}
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var leaderElectionNamespace string
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var modelCachePath string
	var controllerVersion string
	var modelCacheSize string
	var modelCacheClass string
	var modelCacheAccessMode string
	var modelCacheMode string
	var modelCachePrep string
	var allowedHostPathRoots string
	var allowedRemoteHosts string
	var gpuSharingSharedPoolSelector string
	var gpuSharingVRAMPerDeviceGiB int
	var runtimeImages string
	var modelRevalidateInterval time.Duration
	var modelAttestation, modelAttestationTrustedKeys string
	var modelAttestationAllowConditions bool
	var modelAttestationMaxAge time.Duration
	var caCertConfigMap string
	var initContainerImage string
	var ociPublisherImage string
	var fileListing, fileListingImage string
	var modelDownloader, modelDownloaderImageFlag string
	var defaultFSGroup int64
	var initContainerUser int64
	var driRenderGID int64
	var emitScrapeAnnotations bool
	var routerProxyImage string
	var modelPoolImagePullerImage string
	var defaultLiteLLMURL string
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&modelCachePath, "model-cache-path", "/models", "Path to the persistent model cache directory.")
	flag.StringVar(&controllerVersion, "controller-version", Version,
		"This controller's release version, which metal agents are checked against for version skew. "+
			"The Helm chart sets it from the image tag; defaults to the build version.")
	flag.StringVar(&modelCacheSize, "model-cache-size", "100Gi", "Size of the model cache PVC created in each namespace.")
	flag.StringVar(&modelCacheClass, "model-cache-storage-class", "",
		"Storage class for model cache PVCs (empty for default).")
	flag.StringVar(&modelCacheAccessMode, "model-cache-access-mode", "ReadWriteOnce",
		"Access mode for the shared model cache PVC (only used when --model-cache-mode=shared).")
	flag.StringVar(&modelCachePrep, "model-cache-prep", controller.ModelCachePrepAlways,
		"Whether to inject the root model-cache-prep init container into cache-backed pods and prefetch "+
			"Jobs: always (default) chowns the cache root so the non-root downloader can write, which is "+
			"required on storage that does not apply the pod fsGroup (a CSI driver with fsGroupPolicy None, "+
			"or an unset policy on a ReadWriteMany volume); never omits it for storage that applies fsGroup "+
			"itself or a cache pre-provisioned with the downloader's ownership, which is what lets a "+
			"restricted Pod Security namespace admit the cache (#2057).")
	flag.StringVar(&modelCacheMode, "model-cache-mode", controller.ModelCacheModeShared,
		"Model cache provisioning mode: shared (default) uses a single cluster-wide "+
			"llmkube-model-cache PVC the operator mounts and all InferenceServices share "+
			"(cross-isvc dedup, cache list works; use an RWX class on multi-node clusters); "+
			"perService gives each InferenceService its own RWO, WaitForFirstConsumer cache PVC "+
			"that binds on the serving node (opt-in escape hatch for multi-node clusters without RWX).")
	flag.StringVar(&runtimeImages, "runtime-images", "",
		"Fleet-wide runtime image overrides as runtime=image[,runtime=image] with runtimes "+
			"llamacpp|vllm|sglang|tgi|dluth (chart value runtimeImages.*). Overrides the built-in "+
			"defaults and vendor divergences for air-gapped/mirrored registries; an explicit "+
			"InferenceService spec.image still wins.")
	flag.StringVar(&allowedHostPathRoots, "allowed-host-path-roots", "",
		"Comma-separated absolute path prefixes under which local/file:// and hostPath model "+
			"sources are permitted. Empty (default) disables all local/hostPath sources (GHSA-jw3m-8q7m-f35r).")
	flag.BoolVar(&emitScrapeAnnotations, "emit-scrape-annotations", false,
		"Add prometheus.io/scrape,path,port annotations (port = resolved endpoint port) to every "+
			"inference Pod so annotation-based scrapers discover /metrics without a per-InferenceService "+
			"podAnnotations block or a PodMonitor. User-set podAnnotations win. Router-proxy Pods get "+
			"them too, pointing at the proxy's metrics port (9090). Default false.")
	flag.StringVar(&gpuSharingSharedPoolSelector, "gpu-sharing-shared-pool-selector", "",
		"Node selector (key=value[,key=value]) for the shared-GPU pool that gpuSharing mode "+
			"shared schedules onto. Empty (default) means no shared pool exists and mode shared "+
			"is rejected.")
	flag.IntVar(&gpuSharingVRAMPerDeviceGiB, "gpu-sharing-vram-per-device-gib", 0,
		"Device memory (GiB) of one whole GPU in this fleet, used to derive the VRAM footprint "+
			"of exclusive-mode InferenceServices for GPUQuota vramBytes accounting. 0 (default) "+
			"means exclusive footprints are unknown; quotas with a vramBytes cap then deny such "+
			"admissions with an actionable message.")
	flag.StringVar(&allowedRemoteHosts, "allowed-remote-hosts", "",
		"Comma-separated hostnames/CIDRs permitted as remote (http/https) Model sources even if "+
			"they resolve to private/link-local/loopback ranges. Public hosts are always allowed; "+
			"this only re-permits internal hosts blocked by the SSRF guard (GHSA-jw3m-8q7m-f35r).")
	flag.StringVar(&modelAttestation, "model-attestation", "off",
		"Socair attestation policy for Models: off (default), warn (verify and report on the "+
			"AttestationVerified condition, never block), or enforce (a Model without an admitted "+
			"attestation for its spec.sha256 is Failed and never served).")
	flag.StringVar(&modelAttestationTrustedKeys, "model-attestation-trusted-keys", "",
		"namespace/name of the ConfigMap whose *.pub values are the trusted Ed25519 signing keys "+
			"(PEM). Required when --model-attestation is warn or enforce.")
	flag.BoolVar(&modelAttestationAllowConditions, "model-attestation-allow-conditions", false,
		"Also admit authorized_with_conditions attestations (some checks NOT_TESTED, accepted by a "+
			"named person). Default false: only fully authorized attestations are admitted.")
	flag.DurationVar(&modelAttestationMaxAge, "model-attestation-max-age", 0,
		"Refuse an attestation issued longer ago than this (for example 2160h). 0 (default) "+
			"disables the age check.")
	flag.DurationVar(&modelRevalidateInterval, "model-revalidate-interval", controller.DefaultRevalidateInterval,
		"Minimum interval between upstream source revalidation checks for a Model. "+
			"Bounds the HEAD traffic the controller generates; drift is surfaced via the "+
			"SourceDrifted condition and acted on only when spec.refreshPolicy is OnChange.")
	flag.StringVar(&caCertConfigMap, "ca-cert-configmap", "",
		"Name of the ConfigMap containing a custom CA certificate to trust for model downloads.")
	flag.StringVar(&ociPublisherImage, "oci-publisher-image", "",
		"Operator image containing /manager publish-model; required for OCI prefetch.")
	flag.StringVar(&fileListing, "file-listing", controller.FileListingController,
		"Where a glob in a Model's spec.files is expanded: \"controller\" (the controller lists the source repository) "+
			"or \"pod\" (a short-lived Job in the Model's namespace, labeled and placed like its prefetch Job, lists it, "+
			"so only prefetch pods need egress to the model host).")
	flag.StringVar(&fileListingImage, "file-listing-image", "",
		"Operator image containing /manager list-repo-files; required for --file-listing=pod.")
	flag.StringVar(&modelDownloader, "model-downloader", controller.ModelDownloaderShell,
		"Where the containers that stage, verify and cache-prep a model come from: \"shell\" (the default) runs the "+
			"generated curl script on --init-container-image, \"go\" runs /manager fetch on --model-downloader-image. "+
			"Go mode needs that image mirrored into every namespace that serves or prefetches a Model, and a cache "+
			"written by the shell downloader (uid 101) may need chmod -R g+w /models before it can write.")
	flag.StringVar(&modelDownloaderImageFlag, "model-downloader-image", "",
		"Operator image containing /manager fetch; required for --model-downloader=go.")
	flag.StringVar(&initContainerImage, "init-container-image", "docker.io/curlimages/curl:8.18.0",
		"Container image for the model downloader init container.")
	flag.Int64Var(&initContainerUser, "init-container-user", controller.DefaultInitContainerUser,
		"Numeric uid that --init-container-image runs as (101 is curl_user in the default "+
			"curlimages/curl image). With fsGroup disabled (--default-fsgroup=0) and no "+
			"InferenceService runAsUser, model-cache-prep chowns the cache root to <uid>:0 mode 770 "+
			"so the downloader can write; under --model-cache-prep=never it is the prefetch Job's "+
			"runAsUser. Set it to your image's uid when you mirror a different init image. Must be "+
			"between 1 and 2147483647 (#2204).")
	var metalNodeAllowedCIDRs string
	flag.StringVar(&metalNodeAllowedCIDRs, "metal-node-allowed-cidrs", controller.DefaultMetalNodeAllowedCIDRs,
		"Comma-separated CIDRs a MetalNode's dial-back verifier pod may connect to. A candidate address a Mac "+
			"reports outside them is marked NotAllowed and never dialed; loopback, link-local and multicast "+
			"addresses are never dialed whatever this says. Empty allows nothing.")
	flag.Int64Var(&defaultFSGroup, "default-fsgroup", 102,
		"Default fsGroup for inference pods when Spec.PodSecurityContext is not set. "+
			"102 matches curlimages/curl curl_group GID and lets the init container "+
			"write to a freshly-provisioned PVC. Set to 0 to disable on OpenShift, "+
			"where the restricted-v2 SCC injects fsGroup from the namespace's allocated "+
			"range and rejects pods with explicit values outside that range.")
	flag.Int64Var(&driRenderGID, "dri-render-gid", 0,
		"GID of the node's DRI render group (the group that owns /dev/dri/renderD128), "+
			"added to a Vulkan InferenceService pod's supplementalGroups so the serving "+
			"container can open the render node. fsGroup does nothing for device access, "+
			"so without this the Vulkan container cannot open /dev/dri/renderD128 and "+
			"llama.cpp fails open, serving from CPU at roughly half speed with no status "+
			"condition (#1560). The GID is node-local and not knowable at admission, so it "+
			"is a single operator-wide value: set it to the render GID of your GPU nodes, "+
			"which you can read by running: stat -c '%g' /dev/dri/renderD128. "+
			"There is no portable default, so this defaults to 0 (disabled): the render "+
			"group is allocated dynamically and differs per host (991 on Ubuntu 26.04, "+
			"for example), and the statically-allocated GID 44 is the video group, which "+
			"owns card0 rather than the render node (#1572). Applied only on the Vulkan "+
			"path, never to a user-supplied Spec.PodSecurityContext.")
	flag.StringVar(&routerProxyImage, "router-proxy-image", "",
		"Default container image for ModelRouter-managed router-proxy pods. "+
			"Empty falls back to the controller's compiled-in default. "+
			"Per-ModelRouter spec.proxy.image overrides this.")
	flag.StringVar(&modelPoolImagePullerImage, "modelpool-image-puller-image", controller.DefaultImagePullerImage,
		"Container image the ModelPool spec.keepImagesPulled DaemonSets run beside the "+
			"member image they mount. It only has to stay running; override it for a "+
			"registry mirror in an air-gapped cluster.")
	flag.StringVar(&defaultLiteLLMURL, "default-litellm-url", "",
		"Cluster-wide default URL for External backends with provider=litellm "+
			"that omit url. Lets operators centralize the LiteLLM proxy "+
			"endpoint so application teams can declare external backends "+
			"without repeating the URL on every ModelRouter. Empty means "+
			"users must specify url explicitly.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	var watchNamespaces string
	flag.StringVar(&watchNamespaces, "watch-namespaces", "",
		"Comma-separated namespaces the operator watches and reconciles (#1600). Empty (the default) watches "+
			"every namespace. When set, the cache lists and watches namespaced resources in these namespaces "+
			"only, so the operator can run with per-namespace Roles instead of a cluster-wide ClusterRole; "+
			"objects in any other namespace are not seen and not reconciled. Cluster-scoped resources "+
			"(Nodes, PersistentVolumes, PriorityClasses, Namespaces) are still read cluster-wide. Include "+
			"every namespace the operator reads from, such as its own and a Gateway's.")
	var watchCanaryInterval time.Duration
	var watchCanaryFailAfter time.Duration
	var watchCanaryNamespace string
	flag.DurationVar(&watchCanaryInterval, "watch-canary-interval", 60*time.Second,
		"How often the watch canary renews its Lease in the operator's own namespace and expects the "+
			"manager's own informer to deliver the write back (#2069). An operator whose informers stop "+
			"delivering events keeps serving probes and webhooks while every controller goes silent, so "+
			"spec changes are silently ignored; the canary fails the liveness check when a write goes "+
			"unobserved, and the kubelet restarts the pod. 0 disables the canary.")
	flag.DurationVar(&watchCanaryFailAfter, "watch-canary-fail-after", 5*time.Minute,
		"How long an unobserved watch-canary write fails the liveness check. Must exceed "+
			"--watch-canary-interval: one missed event must not restart the pod.")
	flag.StringVar(&watchCanaryNamespace, "watch-canary-namespace", "",
		"Namespace for the watch-canary Lease. Empty (the default) resolves to --leader-election-namespace, "+
			"then POD_NAMESPACE, then the pod's projected serviceaccount namespace; if none resolve, the "+
			"canary is disabled with a warning.")
	var unreconciledGenerationInterval time.Duration
	var unreconciledGenerationThreshold time.Duration
	flag.DurationVar(&unreconciledGenerationInterval, "unreconciled-generation-interval", 60*time.Second,
		"How often the leader lists InferenceServices and Models through the API server (not the cache) and "+
			"measures how long each one's metadata.generation has run ahead of the highest observedGeneration "+
			"on its status conditions (#2308). Informers are per resource type, so one kind's watch can die "+
			"while the watch canary stays green; this exports the per-kind lag as "+
			"llmkube_unreconciled_generation_* gauges for alerting. It never restarts the pod. 0 disables it.")
	flag.DurationVar(&unreconciledGenerationThreshold, "unreconciled-generation-threshold", 20*time.Minute,
		"How long an object's generation may run ahead of its conditions before it counts in "+
			"llmkube_unreconciled_generation_objects. Keep it above --reconcile-timeout so a reconcile that "+
			"legitimately runs to its deadline does not count.")
	var reconcileTimeout time.Duration
	flag.DurationVar(&reconcileTimeout, "reconcile-timeout", 15*time.Minute,
		"Deadline for a single reconcile of the Model and InferenceService controllers, so a call that "+
			"never returns (to the API server or to a pod endpoint) cannot hold a worker forever (#2069). "+
			"On expiry the reconcile is cancelled and returned as an error, so the workqueue requeues the "+
			"object with backoff and the controller's error metric moves. 0 disables the deadline.")
	var modelReclaimTimeout time.Duration
	flag.DurationVar(&modelReclaimTimeout, "model-reclaim-timeout", controller.DefaultModelReclaimTimeout,
		"How long after its deletion a Model with spec.reclaimPolicy Delete is held while its cache "+
			"directory is removed (#2454). The Model waits while an InferenceService references it or another "+
			"Model shares its cache directory, and while the cleanup Job of a claim has not finished. When the "+
			"time is up the Model is released and a Warning event names the directories left behind. "+
			"0 means the default, 10m.")
	var orphanCacheGracePeriod time.Duration
	flag.DurationVar(&orphanCacheGracePeriod, "orphan-cache-grace-period", 0,
		"Turns on the orphan cache sweep (#2169) and sets its grace period: a cache entry that no Model "+
			"has referenced for this long is removed from the operator's cache claims (the shared claim of a "+
			"namespace and the per-service claims). An entry a Model references again starts over, and one a "+
			"pod or an unfinished Job still uses is kept. The time an entry was first seen unreferenced is "+
			"kept on the claim, so a restart does not start the period over, and the first look at a claim "+
			"after a start removes nothing. The sweep runs every quarter of the period, at least every hour "+
			"and at most every minute. A claim an InferenceService or a Model brings with "+
			"spec.modelCache.claimName is never swept. "+
			"0, the default, turns the sweep off.")
	var enablePyrraSLO bool
	flag.BoolVar(&enablePyrraSLO, "enable-pyrra-slo", false,
		"Enable rendering Pyrra ServiceLevelObjective resources for InferenceServices with spec.slo. "+
			"Requires the Pyrra CRD in the cluster (https://github.com/pyrra-dev/pyrra).")
	var dashboardSource string
	flag.StringVar(&dashboardSource, "grafana-dashboard-source", "",
		"ConfigMap of candidate GrafanaDashboard manifests as <namespace>/<name>, written by the Helm "+
			"chart. Runtime-specific dashboards in it are published only while an InferenceService on "+
			"that runtime exists, so a dashboard never renders blank. Empty disables the reconciler.")
	var networkIsolationConfigPath string
	var networkIsolationDefaultMode string
	var networkIsolationMinMode string
	var networkIsolationAllowOverrides bool
	flag.StringVar(&networkIsolationConfigPath, "network-isolation-config", "",
		"Path to a JSON NetworkIsolationConfig file specifying fleet defaults, floor, gateway peers, "+
			"metrics scrape peers, and DNS peer for controller-managed InferenceService NetworkPolicies (#2694).")
	flag.StringVar(&networkIsolationDefaultMode, "network-isolation-default-mode", "",
		"Fleet-wide default InferenceService network isolation mode: Disabled, IngressOnly, or Strict. "+
			"Overrides defaultMode from --network-isolation-config when set.")
	flag.StringVar(&networkIsolationMinMode, "network-isolation-min-mode", "",
		"Minimum InferenceService network isolation mode floor: Disabled, IngressOnly, or Strict. "+
			"Overrides minMode from --network-isolation-config when set.")
	flag.BoolVar(&networkIsolationAllowOverrides, "network-isolation-allow-service-overrides", true,
		"Allow InferenceService.spec.networkIsolation to append additionalIngress or additionalEgress peers. "+
			"Overrides allowServiceOverrides from --network-isolation-config when explicitly set.")
	var federationRole string
	var federationDatacenterKubeconfig string
	var federationClusterName string
	flag.StringVar(&federationRole, "federation-role", controller.FederationRoleHub,
		"Federation role for this operator instance: \"hub\" (default) reconciles status.phase for every "+
			"registered edge from its own (datacenter) cluster; \"edge\" instead pushes this cluster's "+
			"observed inference state to a remote datacenter's FederatedCluster status subresource and "+
			"does not run the hub controller. A single operator instance is exactly one role.")
	flag.StringVar(&federationDatacenterKubeconfig, "federation-datacenter-kubeconfig", "",
		"Path to a kubeconfig for the datacenter cluster, scoped (RBAC) to get/patch this edge's own "+
			"FederatedCluster/status object. Required when --federation-role=edge; ignored in hub mode.")
	flag.StringVar(&federationClusterName, "federation-cluster-name", "",
		"Name of this edge's FederatedCluster object on the datacenter cluster. Required when "+
			"--federation-role=edge; ignored in hub mode.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&leaderElectionNamespace, "leader-election-namespace", "",
		"Namespace for the leader election Lease. Empty (the default) uses the namespace the pod runs in; "+
			"set it when running the manager outside a cluster with --leader-elect, as hack/kind-e2e-rbac.sh does.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "The port the validating webhook server binds.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// Parse the host-path allowlist for local model sources: split on comma,
	// trim spaces, drop empties. Empty (the default) disables all local and
	// hostPath model sources (GHSA-jw3m-8q7m-f35r).
	var allowedHostPathRootList []string
	for _, root := range strings.Split(allowedHostPathRoots, ",") {
		if root = strings.TrimSpace(root); root != "" {
			allowedHostPathRootList = append(allowedHostPathRootList, root)
		}
	}

	// Parse the remote-host allowlist for the controller-side SSRF guard the
	// same way: split on comma, trim spaces, drop empties. Empty (the default)
	// blocks every private/link-local/loopback destination (GHSA-jw3m-8q7m-f35r).
	var allowedRemoteHostList []string
	for _, host := range strings.Split(allowedRemoteHosts, ",") {
		if host = strings.TrimSpace(host); host != "" {
			allowedRemoteHostList = append(allowedRemoteHostList, host)
		}
	}

	// Parse the shared-GPU pool node selector (gpuSharing mode shared). A
	// malformed value is a startup error rather than a silent no-pool: the
	// operator refusing to start beats every shared workload being rejected
	// with a misleading "no pool configured" message.
	gpuSharingSharedPool, err := controller.ParseGPUSharingSharedPoolSelector(gpuSharingSharedPoolSelector)
	if err != nil {
		setupLog.Error(err, "invalid --gpu-sharing-shared-pool-selector")
		os.Exit(1)
	}

	// Bound the per-device VRAM figure. 1 PiB of device memory per GPU is
	// far beyond any real hardware, so anything outside [0, 2^20] is a typo,
	// not a fleet.
	if gpuSharingVRAMPerDeviceGiB < 0 || gpuSharingVRAMPerDeviceGiB > 1<<20 {
		setupLog.Error(fmt.Errorf("value %d out of range [0, %d]", gpuSharingVRAMPerDeviceGiB, 1<<20),
			"invalid --gpu-sharing-vram-per-device-gib")
		os.Exit(1)
	}

	runtimeImageOverrides, err := controller.ParseRuntimeImageOverrides(runtimeImages)
	if err != nil {
		setupLog.Error(err, "invalid --runtime-images")
		os.Exit(1)
	}

	var networkIsolationCfg controller.NetworkIsolationConfig
	if networkIsolationConfigPath != "" {
		networkIsolationCfg, err = controller.LoadNetworkIsolationConfig(networkIsolationConfigPath)
		if err != nil {
			setupLog.Error(err, "invalid --network-isolation-config")
			os.Exit(1)
		}
	}
	if networkIsolationDefaultMode != "" {
		networkIsolationCfg.DefaultMode = inferencev1alpha1.NetworkIsolationMode(networkIsolationDefaultMode)
	}
	if networkIsolationMinMode != "" {
		networkIsolationCfg.MinMode = inferencev1alpha1.NetworkIsolationMode(networkIsolationMinMode)
	}
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "network-isolation-allow-service-overrides" {
			v := networkIsolationAllowOverrides
			networkIsolationCfg.AllowServiceOverrides = &v
		}
	})
	if networkIsolationCfg.ControllerNamespace == "" {
		networkIsolationCfg.ControllerNamespace = watchcanary.ResolveNamespace(watchCanaryNamespace, leaderElectionNamespace)
	}
	if err := controller.ValidateNetworkIsolationConfig(networkIsolationCfg); err != nil {
		setupLog.Error(err, "invalid network isolation configuration")
		os.Exit(1)
	}

	// Validate --federation-role up front: an unrecognized value is a
	// startup error, not a silent fallback to hub, since that would run the
	// wrong controller for wherever this operator instance actually lives.
	if federationRole != controller.FederationRoleHub && federationRole != controller.FederationRoleEdge {
		setupLog.Error(fmt.Errorf("invalid value %q", federationRole),
			"invalid --federation-role: must be \"hub\" or \"edge\"")
		os.Exit(1)
	}

	// Validate --model-cache-prep up front: falling back to always for a
	// value the operator typed would tell someone who asked for never that
	// their cache is restricted-compliant when it is not.
	if err := controller.ValidateModelCachePrep(modelCachePrep); err != nil {
		setupLog.Error(err, "invalid --model-cache-prep")
		os.Exit(1)
	}
	// Validate --init-container-user up front: the prep would chown the
	// cache root to a uid no container runs as, and the restricted prefetch
	// Job would be refused at container start.
	if err := controller.ValidateInitContainerUser(initContainerUser); err != nil {
		setupLog.Error(err, "invalid --init-container-user")
		os.Exit(1)
	}
	fileListingPodImage, err := controller.FileListingImageFor(fileListing, fileListingImage)
	if err != nil {
		setupLog.Error(err, "invalid --file-listing")
		os.Exit(1)
	}
	// Validate --model-downloader up front: a go operator with no image would
	// render pods the API server rejects, and a typo would silently keep the
	// shell path while its operator believed otherwise.
	modelDownloaderImage, err := controller.ModelDownloaderImageFor(modelDownloader, modelDownloaderImageFlag)
	if err != nil {
		setupLog.Error(err, "invalid --model-downloader")
		os.Exit(1)
	}

	// In edge mode, build a SEPARATE client for the datacenter cluster from
	// the scoped kubeconfig. This client is used ONLY to patch this edge's
	// own FederatedCluster/status object on the datacenter; the manager's
	// own client (mgr.GetClient(), wired below) stays scoped to the local
	// (edge) cluster for reading Models/InferenceServices/Nodes. The two
	// are never the same client, so an edge operator cannot accidentally
	// read or write anything else on the datacenter.
	var federationDatacenterClient client.Client
	if federationRole == controller.FederationRoleEdge {
		if federationDatacenterKubeconfig == "" {
			setupLog.Error(fmt.Errorf("missing --federation-datacenter-kubeconfig"),
				"--federation-datacenter-kubeconfig is required when --federation-role=edge")
			os.Exit(1)
		}
		if federationClusterName == "" {
			setupLog.Error(fmt.Errorf("missing --federation-cluster-name"),
				"--federation-cluster-name is required when --federation-role=edge")
			os.Exit(1)
		}
		datacenterCfg, cfgErr := clientcmd.BuildConfigFromFlags("", federationDatacenterKubeconfig)
		if cfgErr != nil {
			setupLog.Error(cfgErr, "unable to load --federation-datacenter-kubeconfig",
				"path", federationDatacenterKubeconfig)
			os.Exit(1)
		}
		federationDatacenterClient, err = client.New(datacenterCfg, client.Options{Scheme: scheme})
		if err != nil {
			setupLog.Error(err, "unable to build datacenter client from --federation-datacenter-kubeconfig")
			os.Exit(1)
		}
	}

	// OpenTelemetry tracing from the standard OTEL_* env (no-op without an
	// endpoint). The manager creates no spans of its own; the same settings are
	// handed to the router-proxy Deployments it renders, which do.
	shutdownTracer, tracerErr := tracing.Setup(context.Background(), "llmkube-controller")
	switch {
	case tracerErr != nil:
		setupLog.Error(tracerErr, "OpenTelemetry tracing disabled")
	case tracing.Enabled():
		setupLog.Info("OpenTelemetry tracing initialized", "endpoint", tracing.Endpoint())
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownTracer(ctx)
	}()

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

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
		Port:    webhookPort,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production. To wire cert-manager-issued certificates,
	// enable [METRICS-WITH-CERTS] in config/default/kustomization.yaml and [PROMETHEUS-WITH-CERTS]
	// in config/prometheus/kustomization.yaml.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgrCfg := ctrl.GetConfigOrDie()

	// The watch canary (#2069) scopes the manager's Lease informer to exactly
	// its own lease: ByObject keys by GVK, so this must never cover a GVK
	// another controller watches through the manager cache (the ModelRouter
	// and the CA-cert path watch ConfigMaps). The MetalNode controller does
	// watch Leases, but through a label-scoped cache of its own, so this
	// scope does not narrow it. Scope only when enabled.
	var cacheOpts cache.Options
	canaryNamespace := watchcanary.ResolveNamespace(watchCanaryNamespace, leaderElectionNamespace)
	if watchCanaryInterval > 0 {
		if canaryNamespace == "" {
			setupLog.Info("watch canary disabled: no namespace could be resolved; set --watch-canary-namespace")
		} else {
			cacheOpts = watchcanary.CacheScope(canaryNamespace)
		}
	}

	// Namespace-scoped watch (#1600). The canary's Lease entry above names
	// its own namespace, so it is not narrowed by this and the canary keeps
	// working when the operator's namespace is not in the list. An object in
	// a namespace outside the list gets no status and no event, because the
	// operator never sees it: this line is the record of what it does see.
	watchNamespaceList, err := watchscope.Parse(watchNamespaces)
	if err != nil {
		setupLog.Error(err, "invalid --watch-namespaces")
		os.Exit(1)
	}
	cacheOpts.DefaultNamespaces = watchscope.DefaultNamespaces(watchNamespaceList)
	if len(watchNamespaceList) > 0 {
		setupLog.Info("watching the listed namespaces only; objects in other namespaces are not reconciled",
			"namespaces", watchNamespaceList)
	} else {
		setupLog.Info("watching all namespaces")
	}

	mgr, err := ctrl.NewManager(mgrCfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsServerOptions,
		Cache:                   cacheOpts,
		WebhookServer:           webhookServer,
		HealthProbeBindAddress:  probeAddr,
		LeaderElection:          enableLeaderElection,
		LeaderElectionID:        "882d6afe.llmkube.dev",
		LeaderElectionNamespace: leaderElectionNamespace,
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

	// The watch canary (#2069): renew a Lease in the operator's own namespace
	// and require the manager's own informer to deliver the write back. The
	// event handler must be attached before the manager starts, so New runs
	// here rather than inside a runnable; the write loop is the runnable and
	// starts with leadership. The signal context is captured here so that
	// registration honors shutdown too.
	ctx := ctrl.SetupSignalHandler()
	var canary *watchcanary.Canary
	if watchCanaryInterval > 0 && canaryNamespace != "" {
		canary, err = watchcanary.New(ctx, watchcanary.Options{
			Namespace: canaryNamespace,
			Interval:  watchCanaryInterval,
			FailAfter: watchCanaryFailAfter,
			Reader:    mgr.GetAPIReader(),
			Writer:    mgr.GetClient(),
			Cache:     mgr.GetCache(),
			Log:       ctrl.Log.WithName("watch-canary"),
		})
		if err != nil {
			setupLog.Error(err, "unable to create the watch canary")
			os.Exit(1)
		}
		if err := mgr.Add(canary); err != nil {
			setupLog.Error(err, "unable to add the watch canary")
			os.Exit(1)
		}
	}

	// Per-kind generation lag (#2308): the canary above proves the Lease
	// informer delivers, not the InferenceService or Model informers. The
	// checker reads through the API reader, so a dead informer cannot hide
	// its own lag behind a frozen cache. Alert only, never liveness.
	if unreconciledGenerationInterval > 0 {
		genLag, err := watchcanary.NewGenerationLagChecker(mgr, watchcanary.GenerationLagOptions{
			Interval:   unreconciledGenerationInterval,
			Threshold:  unreconciledGenerationThreshold,
			Namespaces: watchNamespaceList,
			Log:        ctrl.Log.WithName("unreconciled-generation"),
		})
		if err != nil {
			setupLog.Error(err, "unable to create the unreconciled-generation checker")
			os.Exit(1)
		}
		if err := mgr.Add(genLag); err != nil {
			setupLog.Error(err, "unable to add the unreconciled-generation checker")
			os.Exit(1)
		}
	}

	// A clientset for pod-log reads, backing the offload surface on
	// status.acceleration (#1385). The controller-runtime client cannot read
	// pod logs, so build a thin clientset for that single verb.
	k8sClientset, err := kubernetes.NewForConfig(mgrCfg)
	if err != nil {
		setupLog.Error(err, "unable to build clientset for offload log reads")
		os.Exit(1)
	}
	podLogReader := &clientsetPodLogReader{cs: k8sClientset}

	// The control plane's Kubernetes version gates oci:// model sources on the
	// ImageVolume GA floor (#1379). Read once at startup. A failure to read it
	// leaves the gate open rather than blocking a working cluster, since the
	// serving node's runtime is the capability that actually serves the volume.
	serverVersion := ""
	if ver, verr := k8sClientset.Discovery().ServerVersion(); verr != nil {
		setupLog.Info("could not read cluster server version; oci:// source floor gate left open",
			"error", verr.Error())
	} else {
		serverVersion = ver.GitVersion
	}

	attestationMode, err := controller.ParseAttestationMode(modelAttestation)
	if err != nil {
		setupLog.Error(err, "invalid model attestation policy")
		os.Exit(1)
	}
	attestationPolicy := controller.AttestationPolicy{
		Mode:            attestationMode,
		AllowConditions: modelAttestationAllowConditions,
		MaxAge:          modelAttestationMaxAge,
	}
	if attestationMode != controller.AttestationOff {
		ns, name, ok := strings.Cut(modelAttestationTrustedKeys, "/")
		if !ok || ns == "" || name == "" {
			setupLog.Error(fmt.Errorf("got %q", modelAttestationTrustedKeys),
				"--model-attestation-trusted-keys must be namespace/name when --model-attestation is warn or enforce")
			os.Exit(1)
		}
		attestationPolicy.TrustedKeys = types.NamespacedName{Namespace: ns, Name: name}
		setupLog.Info("model attestation policy", "mode", attestationMode, "trustedKeys", modelAttestationTrustedKeys,
			"allowConditions", modelAttestationAllowConditions, "maxAge", modelAttestationMaxAge)
	}

	modelReconciler := &controller.ModelReconciler{
		Client:               mgr.GetClient(),
		APIReader:            mgr.GetAPIReader(),
		WatchNamespaces:      watchNamespaceList,
		Attestation:          attestationPolicy,
		Scheme:               mgr.GetScheme(),
		StoragePath:          modelCachePath,
		RevalidateInterval:   modelRevalidateInterval,
		ServerVersion:        serverVersion,
		AllowedHostPathRoots: allowedHostPathRootList,
		AllowedRemoteHosts:   allowedRemoteHostList,
		OCIPublisherImage:    ociPublisherImage,
		FileListingImage:     fileListingPodImage,
		InitContainerImage:   initContainerImage,
		ModelDownloader:      modelDownloader,
		ModelDownloaderImage: modelDownloaderImage,
		CACertConfigMap:      caCertConfigMap,
		Recorder:             mgr.GetEventRecorder("model-controller"),
		DefaultFSGroup:       defaultFSGroup,
		ModelCacheSize:       modelCacheSize,
		ModelCacheClass:      modelCacheClass,
		ModelCacheAccessMode: modelCacheAccessMode,
		ModelCacheMode:       modelCacheMode,
		ModelCachePath:       modelCachePath,
		ModelCachePrep:       modelCachePrep,
		InitContainerUser:    initContainerUser,
		ModelReclaimTimeout:  modelReclaimTimeout,
		NetworkIsolation:     networkIsolationCfg,
	}
	if reconcileTimeout > 0 {
		modelReconciler.ReconcileDecorator = controller.WithReconcileDeadline(reconcileTimeout, ctrl.Log.WithName("model"))
	}
	if err := modelReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Model")
		os.Exit(1)
	}

	// The orphan cache sweep (#2169), off unless a grace period is set.
	if orphanCacheGracePeriod < 0 {
		setupLog.Error(nil, "--orphan-cache-grace-period must not be negative", "value", orphanCacheGracePeriod.String())
		os.Exit(1)
	}
	if orphanCacheGracePeriod > 0 {
		sweeper := &controller.OrphanSweeper{
			Client:             mgr.GetClient(),
			APIReader:          mgr.GetAPIReader(),
			Recorder:           mgr.GetEventRecorder("orphan-cache-sweep"),
			Log:                ctrl.Log.WithName("orphan-cache-sweep"),
			GracePeriod:        orphanCacheGracePeriod,
			InitContainerImage: initContainerImage,
			InitContainerUser:  initContainerUser,
			DefaultFSGroup:     defaultFSGroup,
			// The Model controller's locks: a prefetch and the removal of
			// an orphaned entry never start from the same view, and the
			// controller's copy of a local source is not removed under a
			// reconcile that uses it.
			StagerStart:   modelReconciler.StagerStartLocker(),
			LocalCopyLock: modelReconciler.LocalCopyLock,
		}
		// With a model cache path this pod may mount a cache claim there,
		// which holds the controller's copies of local sources. The sweep
		// reads which claim from this pod, so it has to know the pod: its
		// own namespace, which is not the leader election's when that is
		// set to another one, and its name.
		sweepable := true
		if modelCachePath != "" {
			ns := watchcanary.ResolveNamespace("", "")
			// POD_NAME where the Deployment sets it; a pod's hostname is its
			// name unless the pod sets another.
			host, err := os.Getenv("POD_NAME"), error(nil)
			if host == "" {
				host, err = os.Hostname()
			}
			if ns == "" || err != nil || host == "" {
				if err == nil {
					err = fmt.Errorf("no POD_NAMESPACE, no service account namespace or no hostname")
				}
				setupLog.Error(err, "the orphan cache sweep is not started: the controller's own pod is not known, "+
					"so the claim it mounts at --model-cache-path cannot be told from the others",
					"namespace", ns, "hostname", host)
				sweepable = false
			}
			sweeper.ControllerPod = types.NamespacedName{Namespace: ns, Name: host}
			sweeper.ControllerCachePath = modelCachePath
		}
		if sweepable {
			if err := mgr.Add(sweeper); err != nil {
				setupLog.Error(err, "unable to add the orphan cache sweep")
				os.Exit(1)
			}
		}
	}

	isvcReconciler := &controller.InferenceServiceReconciler{
		Client:                mgr.GetClient(),
		APIReader:             mgr.GetAPIReader(),
		Scheme:                mgr.GetScheme(),
		Recorder:              mgr.GetEventRecorder("inferenceservice-controller"),
		ModelCachePath:        modelCachePath,
		ModelCacheSize:        modelCacheSize,
		ModelCacheClass:       modelCacheClass,
		ModelCacheAccessMode:  modelCacheAccessMode,
		ModelCacheMode:        modelCacheMode,
		ModelCachePrep:        modelCachePrep,
		CACertConfigMap:       caCertConfigMap,
		InitContainerImage:    initContainerImage,
		ModelDownloader:       modelDownloader,
		ModelDownloaderImage:  modelDownloaderImage,
		InitContainerUser:     initContainerUser,
		DefaultFSGroup:        defaultFSGroup,
		DRIRenderGID:          driRenderGID,
		EmitScrapeAnnotations: emitScrapeAnnotations,
		AllowedHostPathRoots:  allowedHostPathRootList,
		GPUSharingSharedPool:  gpuSharingSharedPool,
		RuntimeImageOverrides: runtimeImageOverrides,
		PodLogReader:          podLogReader,
		RelayImage:            routerProxyImage,
		ControllerVersion:     controllerVersion,
		NetworkIsolation:      networkIsolationCfg,
	}
	if reconcileTimeout > 0 {
		isvcReconciler.ReconcileDecorator = controller.WithReconcileDeadline(
			reconcileTimeout, ctrl.Log.WithName("inferenceservice"))
	}
	if err := isvcReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InferenceService")
		os.Exit(1)
	}
	if err := (&controller.LoRAAdapterReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "LoRAAdapter")
		os.Exit(1)
	}
	if err := (&controller.ModelRouterReconciler{
		Client:                mgr.GetClient(),
		Scheme:                mgr.GetScheme(),
		RouterProxyImage:      routerProxyImage,
		DefaultLiteLLMURL:     defaultLiteLLMURL,
		EmitScrapeAnnotations: emitScrapeAnnotations,
		RouterProxyTracingEnv: tracing.ExporterEnv(),
		Recorder:              mgr.GetEventRecorder("modelrouter-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ModelRouter")
		os.Exit(1)
	}
	if err := (&controller.ModelPoolReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorder("modelpool-controller"),
		// keepImagesPulled mounts member images as image volumes, so it shares
		// the oci:// source's ImageVolume floor (#2648).
		ServerVersion:    serverVersion,
		ImagePullerImage: modelPoolImagePullerImage,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ModelPool")
		os.Exit(1)
	}
	// InferenceServiceGateway reconciles Envoy AI Gateway exposure for opted-in
	// InferenceServices. It self-gates on the aigw CRDs being present (detected
	// via the RESTMapper at first reconcile), so a cluster without the gateway
	// stack installed still starts the operator cleanly and this controller
	// simply no-ops.
	if err := (&controller.InferenceServiceGatewayReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InferenceServiceGateway")
		os.Exit(1)
	}
	// InferenceServiceSLO renders a Pyrra ServiceLevelObjective for each
	// InferenceService with spec.slo. Registered unconditionally so a
	// disabled integration still reports the IntegrationDisabled condition;
	// like the gateway controllers it self-gates on the pyrra.dev CRD, so a
	// cluster without Pyrra starts the operator cleanly and this controller
	// no-ops.
	if err := (&controller.InferenceServiceSLOReconciler{
		Client:  mgr.GetClient(),
		Scheme:  mgr.GetScheme(),
		Enabled: enablePyrraSLO,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InferenceServiceSLO")
		os.Exit(1)
	}
	// GrafanaDashboard publishes the runtime dashboards the chart deferred,
	// keeping the published set equal to the runtimes actually serving. Like
	// the SLO controller it self-gates, on both the flag and the
	// grafana.integreatly.org CRD, so a cluster without grafana-operator
	// starts cleanly and this controller no-ops.
	dashboardSourceRef, err := controller.ParseDashboardSource(dashboardSource)
	if err != nil {
		setupLog.Error(err, "invalid --grafana-dashboard-source")
		os.Exit(1)
	}
	if err := (&controller.GrafanaDashboardReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		Source: dashboardSourceRef,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GrafanaDashboard")
		os.Exit(1)
	}
	// ModelRouterGateway compiles a ModelRouter in dataPlane: Gateway mode onto a
	// pre-installed Envoy AI Gateway (Backend / AIServiceBackend / AIGatewayRoute
	// / BackendTrafficPolicy). Like the InferenceService gateway controller it
	// self-gates on the aigw CRDs being present, so a cluster without the gateway
	// stack still starts the operator cleanly and this controller no-ops.
	if err := (&controller.ModelRouterGatewayReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: mgr.GetEventRecorder("modelrouter-gateway"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ModelRouterGateway")
		os.Exit(1)
	}
	// ModelRouterAgentGateway compiles a ModelRouter in dataPlane: AgentGateway
	// mode onto a pre-installed agentgateway data plane via the Gateway API
	// Inference Extension (InferencePool / HTTPRoute) plus the agentgateway.dev
	// AgentgatewayPolicy that extracts the model name. Like the
	// Envoy gateway controller it self-gates on the required CRDs
	// being present, so a cluster without the agentgateway stack still starts the
	// operator cleanly and this controller no-ops. A failed reconcile is emitted
	// as a Warning Event so the operator sees it at the request path even though
	// the data plane keeps serving its last-good compilation.
	if err := (&controller.ModelRouterAgentGatewayReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: mgr.GetEventRecorder("modelrouter-agentgateway"),
		// Lists AgentgatewayPolicies outside the cache, so it needs the same
		// namespaces under per-namespace Roles (#1600). It also refuses a
		// router whose Gateway is outside them (#2673).
		WatchNamespaces: watchNamespaceList,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ModelRouterAgentGateway")
		os.Exit(1)
	}
	// GPUQuota reconciles the status-only aggregation of GPU usage from
	// InferenceServices in the quota's scope. It never rejects anything or
	// owns external resources.
	if err := (&controller.GPUQuotaReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		VRAMPerDeviceGiB: gpuSharingVRAMPerDeviceGiB,
		WatchNamespaces:  watchNamespaceList,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GPUQuota")
		os.Exit(1)
	}
	// MetalNode fills each Mac's status from the agent's Lease and verifies
	// the Mac with a dial-back pod. No feature gate: it does nothing until a
	// MetalNode exists.
	metalNodeAllowed, err := controller.ParseMetalNodeAllowedCIDRs(metalNodeAllowedCIDRs)
	if err != nil {
		setupLog.Error(err, "invalid --metal-node-allowed-cidrs")
		os.Exit(1)
	}
	if err := (&controller.MetalNodeReconciler{
		Client:             mgr.GetClient(),
		Scheme:             mgr.GetScheme(),
		APIReader:          mgr.GetAPIReader(),
		WatchNamespaces:    watchNamespaceList,
		InitContainerImage: initContainerImage,
		AllowedCIDRs:       metalNodeAllowed,
		ControllerVersion:  controllerVersion,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MetalNode")
		os.Exit(1)
	}
	// Federation: exactly one of the two sides runs per operator instance,
	// gated by --federation-role.
	//   - hub (default): FederatedClusterReconciler reconciles status.phase
	//     from edge-written heartbeat staleness, on the datacenter cluster.
	//   - edge: FederationEdgeReconciler instead runs as a manager.Runnable
	//     that pushes this cluster's observed inference state to the
	//     datacenter's FederatedCluster status subresource over the
	//     separately-scoped federationDatacenterClient built above. The hub
	//     controller does NOT run in edge mode, since an edge has no local
	//     FederatedCluster objects of its own to reconcile phase for.
	switch federationRole {
	case controller.FederationRoleEdge:
		if err := mgr.Add(&controller.FederationEdgeReconciler{
			LocalClient:      mgr.GetClient(),
			DatacenterClient: federationDatacenterClient,
			ClusterName:      federationClusterName,
			Version:          Version,
			Log:              ctrl.Log.WithName("federation-edge"),
		}); err != nil {
			setupLog.Error(err, "unable to create runnable", "runnable", "FederationEdge")
			os.Exit(1)
		}
	default: // controller.FederationRoleHub
		if err := (&controller.FederatedClusterReconciler{
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "FederatedCluster")
			os.Exit(1)
		}
	}

	// Register the ModelRouter validating webhook ONLY when the serving cert is
	// actually present in the configured cert dir. The webhook server crashes the
	// manager if a webhook is registered but the cert is missing, so a dev run
	// without certs (or a chart install with webhook.enabled=false, which omits
	// the cert Secret + volume) degrades to "no webhook" instead of a crash loop.
	// The gate keys off the SAME path the webhook server was configured with.
	if webhookCertPath != "" && webhookCertsPresent(webhookCertPath, webhookCertName, webhookCertKey) {
		if err := controller.SetupModelRouterWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "ModelRouter")
			os.Exit(1)
		}
		if err := controller.SetupModelWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "Model")
			os.Exit(1)
		}
		if err := controller.SetupInferenceServiceQuotaWebhookWithManager(mgr, controller.InferenceServiceQuotaWebhookOptions{
			VRAMPerDeviceGiB:     gpuSharingVRAMPerDeviceGiB,
			GPUSharingSharedPool: gpuSharingSharedPool,
		}); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "InferenceServiceQuota")
			os.Exit(1)
		}
		setupLog.Info("webhooks enabled", "webhooks", "ModelRouter,Model,InferenceServiceQuota", "certDir", webhookCertPath)
	} else if webhookCertPath != "" {
		setupLog.Info("webhook cert path set but no serving cert found; skipping ModelRouter webhook",
			"certDir", webhookCertPath)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if canary != nil {
		// Liveness only: a stalled watch is a restart, not a readiness flap.
		// Failing readiness would pull the pod out of the webhook Service's
		// endpoints and turn a recoverable stall into an admission outage.
		if err := mgr.AddHealthzCheck("watch-canary", canary.LivenessCheck()); err != nil {
			setupLog.Error(err, "unable to set up the watch canary health check")
			os.Exit(1)
		}
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// webhookCertsPresent reports whether both the serving cert and key exist in
// certDir. The webhook server crashes the manager if a webhook is registered
// but the cert is missing, so the operator only wires the webhook when the
// serving Secret has actually been mounted (a chart install with
// webhook.enabled=true). A dev run without certs degrades to "no webhook"
// rather than a crash loop. The cert/key file names are the same the webhook
// server is configured with (--webhook-cert-name / --webhook-cert-key).
func webhookCertsPresent(certDir, certName, keyName string) bool {
	for _, name := range []string{certName, keyName} {
		if _, err := os.Stat(filepath.Join(certDir, name)); err != nil {
			return false
		}
	}
	return true
}
