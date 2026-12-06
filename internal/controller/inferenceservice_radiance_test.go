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

package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// radianceFixture is one radiance InferenceService driven by calling Reconcile
// directly against the shared envtest API server; no manager runs, so watches
// are covered through their mapping functions and the wiring test.
type radianceFixture struct {
	c   client.Client
	ctx context.Context
	r   *InferenceServiceReconciler
	key types.NamespacedName
}

// readyRadianceModel creates a Ready Model shaped like a real .rad Model
// (format custom, the file named in spec.files) with a cache key, so the
// serving pod stages it into the model cache the way a downloaded Model is.
func readyRadianceModel(t *testing.T, c client.Client, name string, mutate func(*inferencev1alpha1.Model)) *inferencev1alpha1.Model {
	t.Helper()
	ctx := context.Background()
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS},
		Spec: inferencev1alpha1.ModelSpec{
			Source:   "hf://example/" + name,
			Files:    []string{name + ".rad"},
			Format:   "custom",
			Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "cpu"},
		},
	}
	if mutate != nil {
		mutate(model)
	}
	if err := c.Create(ctx, model); err != nil {
		t.Fatalf("create model %s: %v", name, err)
	}
	model.Status.Phase = PhaseReady
	model.Status.CacheKey = "key-" + name
	if err := c.Status().Update(ctx, model); err != nil {
		t.Fatalf("mark model %s ready: %v", name, err)
	}
	return model
}

func newRadianceFixture(t *testing.T, name string, mutate func(*inferencev1alpha1.InferenceService)) *radianceFixture {
	t.Helper()
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	model := readyRadianceModel(t, c, name+"-model", nil)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:       model.Name,
			Replicas:       ptrInt32(1),
			Runtime:        RuntimeRadiance,
			Image:          "example.com/radiance:test",
			RadianceConfig: &inferencev1alpha1.RadianceConfig{Config: "scheduler:\n  stuck-exit: 120\n"},
		},
	}
	if mutate != nil {
		mutate(isvc)
	}
	if err := c.Create(context.Background(), isvc); err != nil {
		t.Fatalf("create isvc: %v", err)
	}
	return &radianceFixture{
		c:   c,
		ctx: context.Background(),
		key: client.ObjectKeyFromObject(isvc),
		r: &InferenceServiceReconciler{
			Client:             c,
			Scheme:             c.Scheme(),
			InitContainerImage: "docker.io/curlimages/curl:8.18.0",
			ModelCachePath:     "/models",
			ModelCacheMode:     ModelCacheModeShared,
		},
	}
}

func (f *radianceFixture) reconcile(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
	defer cancel()
	if _, err := f.r.Reconcile(ctx, reconcile.Request{NamespacedName: f.key}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func (f *radianceFixture) isvc(t *testing.T) *inferencev1alpha1.InferenceService {
	t.Helper()
	isvc := &inferencev1alpha1.InferenceService{}
	if err := f.c.Get(f.ctx, f.key, isvc); err != nil {
		t.Fatalf("get isvc: %v", err)
	}
	return isvc
}

func (f *radianceFixture) update(t *testing.T, mutate func(*inferencev1alpha1.InferenceService)) {
	t.Helper()
	isvc := f.isvc(t)
	mutate(isvc)
	if err := f.c.Update(f.ctx, isvc); err != nil {
		t.Fatalf("update isvc: %v", err)
	}
}

func (f *radianceFixture) deployment(t *testing.T) *appsv1.Deployment {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := f.c.Get(f.ctx, f.key, dep); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	return dep
}

// configMaps lists the radiance ConfigMaps by the labels the collection reads.
func (f *radianceFixture) configMaps(t *testing.T) []corev1.ConfigMap {
	t.Helper()
	list := &corev1.ConfigMapList{}
	if err := f.c.List(f.ctx, list, client.InNamespace(f.key.Namespace), client.MatchingLabels{
		"inference.llmkube.dev/service": f.key.Name,
		radianceConfigLabel:             "true",
	}); err != nil {
		t.Fatalf("list configmaps: %v", err)
	}
	return list.Items
}

// mountedConfig is the ConfigMap the live pod template mounts.
func (f *radianceFixture) mountedConfig(t *testing.T) corev1.ConfigMap {
	t.Helper()
	cm := corev1.ConfigMap{}
	key := types.NamespacedName{Name: mountedConfigMap(t, f.deployment(t)), Namespace: f.key.Namespace}
	if err := f.c.Get(f.ctx, key, &cm); err != nil {
		t.Fatalf("get mounted ConfigMap: %v", err)
	}
	return cm
}

func (f *radianceFixture) configMapExists(t *testing.T, name string) bool {
	t.Helper()
	err := f.c.Get(f.ctx, types.NamespacedName{Name: name, Namespace: f.key.Namespace}, &corev1.ConfigMap{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get configmap %s: %v", name, err)
	}
	return err == nil
}

// mountedConfigMap is the ConfigMap the live pod template mounts the config
// volume from.
func mountedConfigMap(t *testing.T, dep *appsv1.Deployment) string {
	t.Helper()
	name := radianceConfigMapIn(&dep.Spec.Template.Spec)
	if name == "" {
		t.Fatalf("pod template has no %s ConfigMap volume; volumes: %+v", radianceConfigVolume, dep.Spec.Template.Spec.Volumes)
	}
	return name
}

// completeRollout writes the status the Deployment controller would once every
// pod runs the current template; envtest runs no Deployment controller.
func (f *radianceFixture) completeRollout(t *testing.T) {
	t.Helper()
	dep := f.deployment(t)
	dep.Status.ObservedGeneration = dep.Generation
	dep.Status.Replicas = *dep.Spec.Replicas
	dep.Status.UpdatedReplicas = *dep.Spec.Replicas
	if err := f.c.Status().Update(f.ctx, dep); err != nil {
		t.Fatalf("complete rollout: %v", err)
	}
}

func setRadianceConfig(config string) func(*inferencev1alpha1.InferenceService) {
	return func(isvc *inferencev1alpha1.InferenceService) {
		isvc.Spec.RadianceConfig.Config = config
	}
}

func parseRenderedConfig(t *testing.T, cm corev1.ConfigMap) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := yaml.Unmarshal([]byte(cm.Data[radianceConfigFile]), &out); err != nil {
		t.Fatalf("ConfigMap %s %s does not parse: %v\n%s", cm.Name, radianceConfigFile, err, cm.Data[radianceConfigFile])
	}
	return out
}

func modelEntryPath(t *testing.T, cfg map[string]any, id string) string {
	t.Helper()
	models, _ := cfg["models"].(map[string]any)
	entry, _ := models[id].(map[string]any)
	p, _ := entry["model"].(string)
	if p == "" {
		t.Fatalf("rendered config has no models.%s.model: %v", id, cfg["models"])
	}
	return p
}

// stagedPrimary is where a downloader init container writes the Model's
// primary file: its cache directory joined with the first staged name.
func stagedPrimary(c corev1.Container) string {
	files := strings.SplitN(envValue(c.Env, "MODEL_FILES"), "\n", 2)
	return envValue(c.Env, "CACHE_DIR") + "/" + files[0]
}

// The rendered config lands in an immutable ConfigMap the service
// controls, named by its content, and the pod reads it from a read-only
// directory mount with the path its own downloader stages the model to.
func TestRadianceConfigMapIsRenderedAndMounted(t *testing.T) {
	f := newRadianceFixture(t, "radiance-render", nil)
	f.reconcile(t)

	cms := f.configMaps(t)
	if len(cms) != 1 {
		t.Fatalf("found %d radiance ConfigMaps, want 1", len(cms))
	}
	cm := cms[0]
	if !regexp.MustCompile(`^radiance-render-radiance-[0-9a-f]{10}$`).MatchString(cm.Name) {
		t.Errorf("ConfigMap name %q is not <service>-radiance-<10 hex>", cm.Name)
	}
	if cm.Immutable == nil || !*cm.Immutable {
		t.Errorf("ConfigMap %s is not immutable", cm.Name)
	}
	if !metav1.IsControlledBy(&cm, f.isvc(t)) {
		t.Errorf("ConfigMap %s is not controlled by the InferenceService: %+v", cm.Name, cm.OwnerReferences)
	}
	if cm.Labels["app"] != f.key.Name {
		t.Errorf("ConfigMap app label = %q, want %q", cm.Labels["app"], f.key.Name)
	}

	dep := f.deployment(t)
	spec := &dep.Spec.Template.Spec

	cfg := parseRenderedConfig(t, cm)
	server, _ := cfg["server"].(map[string]any)
	if port, _ := server["port"].(int); port != 8000 {
		t.Errorf("server.port = %v, want 8000", server["port"])
	}
	// The path the downloader writes is the path Radiance must load.
	staged := stagedPrimary(*downloaderOf(t, spec.InitContainers))
	if got := modelEntryPath(t, cfg, "radiance-render-model"); got != staged || !strings.HasSuffix(staged, ".rad") {
		t.Errorf("models.radiance-render-model.model = %q, want the .rad file the downloader stages, %q", got, staged)
	}
	if scheduler, _ := cfg["scheduler"].(map[string]any); scheduler["stuck-exit"] != 120 {
		t.Errorf("user config not merged: scheduler = %v", cfg["scheduler"])
	}

	container := spec.Containers[0]
	if !slices.Equal(container.Args, []string{"--config", "/etc/llmkube/radiance/config.yaml"}) {
		t.Errorf("args = %q, want [--config /etc/llmkube/radiance/config.yaml]", container.Args)
	}
	if len(container.Command) != 0 {
		t.Errorf("command = %q, want none (the image ENTRYPOINT is radiance)", container.Command)
	}
	if got := mountedConfigMap(t, dep); got != cm.Name {
		t.Errorf("config volume names ConfigMap %q, want %q", got, cm.Name)
	}
	mount := singleMountAt(t, container.VolumeMounts, "/etc/llmkube/radiance")
	if mount.Name != radianceConfigVolume || !mount.ReadOnly || mount.SubPath != "" {
		t.Errorf("config mount = %+v, want a read-only directory mount of the config volume", mount)
	}
}

// An edit renders a new ConfigMap and the template moves to it; the
// old one stays while the rollout runs and is collected once it completes.
func TestRadianceConfigEditRollsToANewConfigMapAndCollectsTheOld(t *testing.T) {
	f := newRadianceFixture(t, "radiance-edit", nil)
	f.reconcile(t)
	first := mountedConfigMap(t, f.deployment(t))

	f.update(t, setRadianceConfig("scheduler:\n  stuck-exit: 90\n"))
	f.reconcile(t)

	second := mountedConfigMap(t, f.deployment(t))
	if second == first {
		t.Fatalf("the template still names %s after a config edit", first)
	}
	if !f.configMapExists(t, second) {
		t.Fatalf("the template names %s, which does not exist", second)
	}
	if !f.configMapExists(t, first) {
		t.Fatalf("ConfigMap %s was deleted before the rollout completed", first)
	}

	f.completeRollout(t)
	f.reconcile(t)

	if f.configMapExists(t, first) {
		t.Errorf("ConfigMap %s is still there after the rollout completed", first)
	}
	if !f.configMapExists(t, second) {
		t.Errorf("ConfigMap %s, which the template names, was deleted", second)
	}
}

// While drain-before-roll holds the template update, the live
// template keeps naming the old ConfigMap, whose data never changes, and the
// collection keeps it even though the live Deployment reports a finished
// rollout.
func TestRadianceRolloutGateKeepsTheOldConfigMap(t *testing.T) {
	f := newRadianceFixture(t, "radiance-held", func(isvc *inferencev1alpha1.InferenceService) {
		isvc.Spec.RolloutPolicy = &inferencev1alpha1.RolloutPolicySpec{WaitForIdle: true, IdleTimeoutSeconds: 900}
	})
	f.reconcile(t)
	first := mountedConfigMap(t, f.deployment(t))
	cms := f.configMaps(t)
	if len(cms) != 1 {
		t.Fatalf("found %d radiance ConfigMaps, want 1", len(cms))
	}
	firstData := cms[0].Data[radianceConfigFile]
	f.completeRollout(t)

	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running{model_name=\"radiance-held-model\"} 1.0\n"))
	}))
	defer busy.Close()
	f.r.RolloutIdleBaseURL = busy.URL

	f.update(t, setRadianceConfig("scheduler:\n  stuck-exit: 90\n"))
	f.reconcile(t)

	if cond := meta.FindStatusCondition(f.isvc(t).Status.Conditions, ConditionRolloutDeferred); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("RolloutDeferred = %+v, want True: the busy probe did not hold the rollout", cond)
	}
	if got := mountedConfigMap(t, f.deployment(t)); got != first {
		t.Errorf("the held template names %s, want the old ConfigMap %s", got, first)
	}
	old := &corev1.ConfigMap{}
	if err := f.c.Get(f.ctx, types.NamespacedName{Name: first, Namespace: f.key.Namespace}, old); err != nil {
		t.Fatalf("the old ConfigMap %s is gone while the template still names it: %v", first, err)
	}
	if old.Data[radianceConfigFile] != firstData {
		t.Errorf("the old ConfigMap's data changed while the rollout was held:\n%s", old.Data[radianceConfigFile])
	}
	if len(f.configMaps(t)) != 2 {
		t.Errorf("found %d radiance ConfigMaps, want 2: the new config is created on the held pass", len(f.configMaps(t)))
	}
}

// setPrefetchEntry records the Model's prefetch into claim the way the Model
// controller does, with the phase given.
func setPrefetchEntry(t *testing.T, c client.Client, key types.NamespacedName, claim, phase string) {
	t.Helper()
	ctx := context.Background()
	model := &inferencev1alpha1.Model{}
	if err := c.Get(ctx, key, model); err != nil {
		t.Fatalf("get model: %v", err)
	}
	model.Status.Prefetch = []inferencev1alpha1.PrefetchStatus{{
		ClaimName:          claim,
		Own:                true,
		Phase:              phase,
		ObservedGeneration: model.Generation,
		CacheKey:           effectiveModelCacheKey(model),
		Files:              model.Spec.Files,
		JobName:            key.Name + "-prefetch",
	}}
	if err := c.Status().Update(ctx, model); err != nil {
		t.Fatalf("record prefetch entry: %v", err)
	}
}

func downloaderCount(spec *corev1.PodSpec) int {
	n := 0
	for _, c := range spec.InitContainers {
		if strings.HasSuffix(c.Name, "model-downloader") {
			n++
		}
	}
	return n
}

// An additional Model prefetched into its own claim is mounted
// read-only from that claim with no downloader, and its models: entry points
// into that mount. Until its prefetch has landed the roll is held: the live
// template gains neither the claim nor a downloader.
func TestRadianceAdditionalModelFromItsOwnPrefetchedClaim(t *testing.T) {
	f := newRadianceFixture(t, "radiance-extra", nil)
	f.reconcile(t)
	before := f.deployment(t).Spec.Template

	claim := "radiance-extra-second-claim"
	if err := f.c.Create(f.ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claim, Namespace: f.key.Namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("1Gi"),
			}},
		},
	}); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	second := readyRadianceModel(t, f.c, "radiance-extra-second", func(m *inferencev1alpha1.Model) {
		m.Spec.Prefetch = true
		m.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{ClaimName: claim}
	})
	setPrefetchEntry(t, f.c, client.ObjectKeyFromObject(second), claim, inferencev1alpha1.PrefetchPhaseRunning)
	f.update(t, func(isvc *inferencev1alpha1.InferenceService) {
		isvc.Spec.RadianceConfig.AdditionalModels = []inferencev1alpha1.RadianceModel{{Name: "second", ModelRef: second.Name}}
	})

	f.reconcile(t)

	isvc := f.isvc(t)
	cond := meta.FindStatusCondition(isvc.Status.Conditions, "Progressing")
	if isvc.Status.Phase != "Pending" || cond == nil || !strings.Contains(cond.Message, "prefetched into cache claim") {
		t.Errorf("phase = %q, Progressing = %+v; want Pending waiting for the prefetch", isvc.Status.Phase, cond)
	}
	if after := f.deployment(t).Spec.Template; desiredTemplateHash(before) != desiredTemplateHash(after) {
		t.Errorf("the template changed while the additional Model's prefetch was running: volumes %+v, init containers %v",
			after.Spec.Volumes, initContainerNames(&after.Spec))
	}

	setPrefetchEntry(t, f.c, client.ObjectKeyFromObject(second), claim, inferencev1alpha1.PrefetchPhaseSucceeded)
	f.reconcile(t)

	spec := f.deployment(t).Spec.Template.Spec
	var volume string
	for _, v := range spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim {
			volume = v.Name
			if !v.PersistentVolumeClaim.ReadOnly {
				t.Errorf("claim %s is mounted read-write", claim)
			}
		}
	}
	if volume == "" {
		t.Fatalf("no volume for claim %s; volumes %+v", claim, spec.Volumes)
	}
	var mountPath string
	for _, m := range spec.Containers[0].VolumeMounts {
		if m.Name == volume {
			mountPath = m.MountPath
			if !m.ReadOnly {
				t.Errorf("mount of %s is read-write", volume)
			}
		}
	}
	if mountPath == "" {
		t.Fatalf("the serving container does not mount volume %s", volume)
	}
	if n := downloaderCount(&spec); n != 1 {
		t.Errorf("found %d downloader init containers %v, want only the primary's", n, initContainerNames(&spec))
	}

	got := modelEntryPath(t, parseRenderedConfig(t, f.mountedConfig(t)), "second")
	if !strings.HasPrefix(got, mountPath+"/") || !strings.HasSuffix(got, "/radiance-extra-second.rad") {
		t.Errorf("models.second.model = %q, want the .rad file under the claim's mount %s", got, mountPath)
	}
}

// An additional Model that does not exist holds the service; the
// Model watch maps the Model back to it once it appears, and a Ready Model
// lets the Deployment through.
func TestRadianceMissingAdditionalModelHoldsUntilItIsReady(t *testing.T) {
	f := newRadianceFixture(t, "radiance-missing", func(isvc *inferencev1alpha1.InferenceService) {
		isvc.Spec.RadianceConfig.AdditionalModels = []inferencev1alpha1.RadianceModel{{Name: "later", ModelRef: "radiance-missing-later"}}
	})
	f.reconcile(t)

	if err := f.c.Get(f.ctx, f.key, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a Deployment exists while an additional Model is missing (get err = %v)", err)
	}
	isvc := f.isvc(t)
	cond := meta.FindStatusCondition(isvc.Status.Conditions, ConditionDegraded)
	want := `Additional model "radiance-missing-later" not found (spec.radianceConfig.additionalModels[later].modelRef)`
	if isvc.Status.Phase != PhaseFailed || cond == nil || cond.Message != want {
		t.Errorf("phase = %q, Degraded = %+v; want Failed with %q", isvc.Status.Phase, cond, want)
	}

	later := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "radiance-missing-later", Namespace: f.key.Namespace},
		Spec: inferencev1alpha1.ModelSpec{
			Source: "hf://example/radiance-missing-later", Files: []string{"radiance-missing-later.rad"}, Format: "custom",
			Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "cpu"},
		},
	}
	if err := f.c.Create(f.ctx, later); err != nil {
		t.Fatalf("create model: %v", err)
	}
	if reqs := f.r.findInferenceServicesForModel(f.ctx, later); !slices.Contains(reqs, reconcile.Request{NamespacedName: f.key}) {
		t.Fatalf("the Model watch maps %s to %v, want it to enqueue %s", later.Name, reqs, f.key)
	}

	later.Status.Phase = PhaseReady
	later.Status.CacheKey = "key-radiance-missing-later"
	if err := f.c.Status().Update(f.ctx, later); err != nil {
		t.Fatalf("mark model ready: %v", err)
	}
	f.reconcile(t)

	spec := f.deployment(t).Spec.Template.Spec
	if n := downloaderCount(&spec); n != 2 {
		t.Errorf("found %d downloader init containers %v, want the primary's and the additional Model's", n, initContainerNames(&spec))
	}
}

// A config the webhook would have refused (envtest has no webhook)
// is reported and never reaches a ConfigMap or the pod template.
func TestRadianceInvalidConfigIsHeld(t *testing.T) {
	f := newRadianceFixture(t, "radiance-invalid", nil)
	f.reconcile(t)
	before := f.deployment(t).Spec.Template

	f.update(t, setRadianceConfig("server:\n  port: 9000\n"))
	f.reconcile(t)

	status := f.isvc(t).Status
	if status.SchedulingStatus != ReasonInvalidRadianceConfig || !strings.Contains(status.SchedulingMessage, "server.port") {
		t.Errorf("schedulingStatus = %q (%q), want %s naming server.port", status.SchedulingStatus, status.SchedulingMessage, ReasonInvalidRadianceConfig)
	}
	if status.Phase != PhaseFailed {
		t.Errorf("phase = %q, want %s", status.Phase, PhaseFailed)
	}
	if after := f.deployment(t).Spec.Template; desiredTemplateHash(before) != desiredTemplateHash(after) {
		t.Errorf("the pod template changed for an invalid config")
	}
	if n := len(f.configMaps(t)); n != 1 {
		t.Errorf("found %d radiance ConfigMaps, want only the first one", n)
	}

	// A fixed config clears the refusal.
	f.update(t, setRadianceConfig("server:\n  allow-host: true\n"))
	f.reconcile(t)
	if got := f.isvc(t).Status.SchedulingStatus; got == ReasonInvalidRadianceConfig {
		t.Errorf("schedulingStatus still %s after the config was fixed", got)
	}
}

// An object this service does not control at the rendered name is
// refused, left untouched, and no Deployment is written against it.
func TestRadianceConfigMapNameTakenIsRefused(t *testing.T) {
	f := newRadianceFixture(t, "radiance-taken", nil)
	// The name the service computes, from a real pass; then start over with
	// a foreign object at that name and no Deployment.
	f.reconcile(t)
	name := mountedConfigMap(t, f.deployment(t))
	if err := f.c.Delete(f.ctx, f.deployment(t)); err != nil {
		t.Fatalf("delete deployment: %v", err)
	}
	if err := f.c.Delete(f.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.key.Namespace}}); err != nil {
		t.Fatalf("delete configmap: %v", err)
	}
	foreign := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.key.Namespace},
		Data:       map[string]string{"owner": "someone else"},
	}
	if err := f.c.Create(f.ctx, foreign); err != nil {
		t.Fatalf("create foreign configmap: %v", err)
	}

	f.reconcile(t)

	if got := f.isvc(t).Status.SchedulingStatus; got != ReasonRadianceConfigMapNameTaken {
		t.Errorf("schedulingStatus = %q, want %s", got, ReasonRadianceConfigMapNameTaken)
	}
	after := &corev1.ConfigMap{}
	if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(foreign), after); err != nil {
		t.Fatalf("get foreign configmap: %v", err)
	}
	if len(after.OwnerReferences) != 0 || after.Data["owner"] != "someone else" || len(after.Data) != 1 {
		t.Errorf("the foreign ConfigMap was changed: owners=%+v data=%v", after.OwnerReferences, after.Data)
	}
	if err := f.c.Get(f.ctx, f.key, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("a Deployment was written against a foreign ConfigMap (get err = %v)", err)
	}
}

// Once a service leaves radiance, its ConfigMaps are collected after
// the roll to the new runtime completes.
func TestRadianceConfigMapsAreCollectedAfterARuntimeSwitch(t *testing.T) {
	f := newRadianceFixture(t, "radiance-switch", nil)
	f.reconcile(t)
	if len(f.configMaps(t)) != 1 {
		t.Fatalf("found %d radiance ConfigMaps, want 1", len(f.configMaps(t)))
	}

	f.update(t, func(isvc *inferencev1alpha1.InferenceService) {
		isvc.Spec.Runtime = "llamacpp"
		isvc.Spec.RadianceConfig = nil
	})
	f.reconcile(t)
	if len(f.configMaps(t)) != 1 {
		t.Fatalf("the radiance ConfigMap was deleted before the roll off radiance completed")
	}

	f.completeRollout(t)
	f.reconcile(t)
	if cms := f.configMaps(t); len(cms) != 0 {
		t.Errorf("found %d radiance ConfigMaps after the roll to llamacpp completed, want 0", len(cms))
	}
}

// Two entries naming one multi-file Model serve two of its files from a single
// staging, and a file the Model does not stage holds the service.
func TestRadianceServesTwoFilesOfOneModel(t *testing.T) {
	f := newRadianceFixture(t, "radiance-files", nil)
	qwen := readyRadianceModel(t, f.c, "radiance-files-qwen", func(m *inferencev1alpha1.Model) {
		m.Spec.Files = []string{"qwen-iq4r.rad", "qwen-iq5r.rad"}
	})
	f.update(t, func(isvc *inferencev1alpha1.InferenceService) {
		isvc.Spec.RadianceConfig.AdditionalModels = []inferencev1alpha1.RadianceModel{
			{Name: "qwen", ModelRef: qwen.Name},
			{Name: "qwen-pro", ModelRef: qwen.Name, File: "qwen-iq5r.rad"},
		}
	})
	f.reconcile(t)

	cfg := parseRenderedConfig(t, f.mountedConfig(t))
	base, pro := modelEntryPath(t, cfg, "qwen"), modelEntryPath(t, cfg, "qwen-pro")
	if path.Base(base) != "qwen-iq4r.rad" || pro != path.Join(path.Dir(base), "qwen-iq5r.rad") {
		t.Errorf("models.qwen.model = %q, models.qwen-pro.model = %q; want the primary and the iq5r file of one staged directory", base, pro)
	}
	names := initContainerNames(&f.deployment(t).Spec.Template.Spec)
	for _, n := range names {
		if strings.HasPrefix(n, radianceAdditionalPrefix+"2-") {
			t.Errorf("init container %q stages the Model a second time", n)
		}
	}

	f.update(t, func(isvc *inferencev1alpha1.InferenceService) {
		isvc.Spec.RadianceConfig.AdditionalModels[1].File = "qwen-q8.rad"
	})
	f.reconcile(t)
	status := f.isvc(t).Status
	if status.SchedulingStatus != ReasonInvalidRadianceConfig ||
		!strings.Contains(status.SchedulingMessage, "additionalModels[qwen-pro].file") ||
		!strings.Contains(status.SchedulingMessage, "qwen-iq4r.rad, qwen-iq5r.rad") {
		t.Errorf("schedulingStatus = %q (%q), want %s naming the entry and the files the Model stages",
			status.SchedulingStatus, status.SchedulingMessage, ReasonInvalidRadianceConfig)
	}
}

// A pvc:// primary is mounted from its own claim and needs no model cache, but
// an additional Model downloaded into the service's cache does: the claim the
// pod mounts for it must exist.
func TestRadianceAdditionalModelProvisionsTheCacheClaim(t *testing.T) {
	f := newRadianceFixture(t, "radiance-cacheclaim", nil)
	f.r.ModelCacheMode = ModelCacheModePerService
	primary := readyRadianceModel(t, f.c, "radiance-cacheclaim-pvc", func(m *inferencev1alpha1.Model) {
		m.Spec.Source, m.Spec.Files = "pvc://prestaged/primary.rad", nil
	})
	extra := readyRadianceModel(t, f.c, "radiance-cacheclaim-extra", nil)
	f.update(t, func(isvc *inferencev1alpha1.InferenceService) {
		isvc.Spec.ModelRef = primary.Name
		isvc.Spec.RadianceConfig.AdditionalModels = []inferencev1alpha1.RadianceModel{{Name: "extra", ModelRef: extra.Name}}
	})
	f.reconcile(t)

	claims := 0
	for _, v := range f.deployment(t).Spec.Template.Spec.Volumes {
		if v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName == "prestaged" {
			continue
		}
		claims++
		key := types.NamespacedName{Name: v.PersistentVolumeClaim.ClaimName, Namespace: f.key.Namespace}
		if err := f.c.Get(f.ctx, key, &corev1.PersistentVolumeClaim{}); err != nil {
			t.Errorf("the pod mounts claim %s, which does not exist: %v", key.Name, err)
		}
	}
	if claims != 1 {
		t.Errorf("the pod mounts %d model cache claims, want 1", claims)
	}
}

// An additional Model that names its own cache claim needs that claim to exist,
// like the primary's: the service fails with the claim named instead of the pod
// sitting Pending on a volume nobody created.
func TestRadianceAdditionalModelWithAMissingClaimFailsTheService(t *testing.T) {
	f := newRadianceFixture(t, "radiance-noclaim", nil)
	claim := "radiance-noclaim-extra-claim"
	extra := readyRadianceModel(t, f.c, "radiance-noclaim-extra", func(m *inferencev1alpha1.Model) {
		m.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{ClaimName: claim}
	})
	f.update(t, func(isvc *inferencev1alpha1.InferenceService) {
		isvc.Spec.RadianceConfig.AdditionalModels = []inferencev1alpha1.RadianceModel{{Name: "extra", ModelRef: extra.Name}}
	})
	f.reconcile(t)

	if err := f.c.Get(f.ctx, f.key, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a Deployment exists while the additional Model's claim is missing (get err = %v)", err)
	}
	isvc := f.isvc(t)
	cond := meta.FindStatusCondition(isvc.Status.Conditions, ConditionDegraded)
	if isvc.Status.Phase != PhaseFailed || cond == nil || !strings.Contains(cond.Message, claim) {
		t.Errorf("phase = %q, Degraded = %+v; want Failed naming claim %s", isvc.Status.Phase, cond, claim)
	}

	if err := f.c.Create(f.ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claim, Namespace: f.key.Namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("1Gi"),
			}},
		},
	}); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	f.reconcile(t)
	f.deployment(t)
}
