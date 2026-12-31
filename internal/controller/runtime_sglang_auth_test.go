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
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func TestSGLangAPIKeyPrivateVolume(t *testing.T) {
	isvc := keyedISvc(RuntimeSGLANG)
	isvc.Spec.SecurityContext = &corev1.SecurityContext{ReadOnlyRootFilesystem: boolPtr(true)}
	model := &inferencev1alpha1.Model{}
	r := &InferenceServiceReconciler{}
	pod := r.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), nil, 1, "", "").Spec.Template.Spec
	c := pod.Containers[0]
	if len(c.Command) != 4 || c.Command[1] != "-c" || c.Command[3] != sglangAPIKeyConfigPath {
		t.Fatalf("keyed container has no config launcher: %v", c.Command)
	}
	if !slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == sglangAPIKeyVolume && m.MountPath == sglangAPIKeyDir
	}) {
		t.Fatal("serving container does not mount the key config volume")
	}
	if !slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool {
		return v.Name == sglangAPIKeyVolume && v.EmptyDir != nil && v.EmptyDir.Medium == corev1.StorageMediumMemory
	}) {
		t.Fatal("key config is not backed by memory")
	}
	for _, c := range pod.InitContainers {
		if slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == sglangAPIKeyVolume }) {
			t.Fatalf("init container %s can read the key file", c.Name)
		}
	}
}

// Execute the rendered launcher: removing its file write, env removal or exec
// breaks these assertions even if the rendered --config flag remains correct.
func TestSGLangAPIKeyLauncher(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required to execute the SGLang launcher")
	}
	for _, tc := range []struct {
		name, key string
		config    bool
	}{
		{name: "quoted key", key: "test-'\"\\\n:$() secret"},
		{name: "empty key fails closed"},
		{name: "user config", key: "test-key", config: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.config {
				if err := exec.Command(python, "-c", "import yaml").Run(); err != nil {
					t.Skip("PyYAML is required for the user config case (included in SGLang images)")
				}
			}
			dir := t.TempDir()
			module := filepath.Join(dir, "sglang")
			if err := os.Mkdir(module, 0o700); err != nil {
				t.Fatal(err)
			}
			// Inspect what the replacement process actually receives, including
			// the file contents and permission bits, without importing SGLang/GPU code.
			stub := `import json, os, sys
path = sys.argv[sys.argv.index("--config") + 1]
with open(path) as source:
    config = json.load(source)
print(json.dumps({"args": sys.argv, "env": os.environ.get("LLMKUBE_API_KEY"), "config": config, "mode": os.stat(path).st_mode & 0o777}))
`
			if err := os.WriteFile(filepath.Join(module, "launch_server.py"), []byte(stub), 0o600); err != nil {
				t.Fatal(err)
			}
			c := renderContainer(t, keyedISvc(RuntimeSGLANG))
			path := filepath.Join(dir, "config.yaml")
			command := append([]string{}, c.Command[1:]...)
			for i := range command {
				if command[i] == sglangAPIKeyConfigPath {
					command[i] = path
				}
			}
			args := append([]string{}, c.Args...)
			for i := range args {
				if args[i] == sglangAPIKeyConfigPath {
					args[i] = path
				}
			}
			if tc.config {
				userPath := filepath.Join(dir, "user.yaml")
				if err := os.WriteFile(userPath, []byte("api_key: old-key\ncontext-length: 8192\nrevision: 2024-05-01\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--config", userPath)
			}
			cmd := exec.Command(python, append(command, args...)...)
			cmd.Env = append(os.Environ(), "LLMKUBE_API_KEY="+tc.key,
				"PYTHONPATH="+dir+string(os.PathListSeparator)+os.Getenv("PYTHONPATH"))
			out, err := cmd.CombinedOutput()
			if tc.key == "" {
				if err == nil || !strings.Contains(string(out), "must not be empty") {
					t.Fatalf("empty key did not stop startup: %s, %v", out, err)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("empty key created a config file")
				}
				return
			}
			if err != nil {
				t.Fatalf("launcher failed: %s, %v", out, err)
			}
			var got struct {
				Args   []string
				Env    *string
				Config map[string]any
				Mode   int
			}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("decode launcher result: %v: %s", err, out)
			}
			if got.Config["api-key"] != tc.key || got.Mode != 0o600 || got.Env != nil {
				t.Fatal("key was not transferred exactly to a private file and removed from the environment")
			}
			if slices.ContainsFunc(got.Args, func(a string) bool { return strings.Contains(a, tc.key) || strings.Contains(a, "--api-key") }) {
				t.Fatal("replacement process arguments expose the key")
			}
			if tc.config && (got.Config["context-length"] != float64(8192) || got.Config["api_key"] != nil) {
				t.Fatal("user config was not preserved with the Secret taking precedence")
			}
			if tc.config && got.Config["revision"] != "2024-05-01" {
				t.Fatal("YAML date revision was not preserved as SGLang's string value")
			}
		})
	}
}

func TestSGLangManagedAdminKeyEnvGating(t *testing.T) {
	b := &SGLangBackend{}
	cases := []struct {
		name    string
		isvc    *inferencev1alpha1.InferenceService
		wantEnv bool
	}{
		{
			name: "plain sglang has no admin key env (admin routes stay 403)",
			isvc: &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "sg", Namespace: "default"},
				Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG},
			},
			wantEnv: false,
		},
		{
			name: "sglang with typed loraAdapters gets managed SGLANG_ADMIN_API_KEY",
			isvc: &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "sg", Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime: RuntimeSGLANG,
					SGLangConfig: &inferencev1alpha1.SGLangConfig{
						LoraAdapters: []inferencev1alpha1.SGLangLoRAAdapter{{Name: "a", Path: "/loras/a"}},
					},
				},
			},
			wantEnv: true,
		},
		{
			name: "sglang with --enable-lora in extraArgs gets managed SGLANG_ADMIN_API_KEY",
			isvc: &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "sg", Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime:   RuntimeSGLANG,
					ExtraArgs: []string{"--enable-lora"},
				},
			},
			wantEnv: true,
		},
		{
			name: "sglang with user SGLANG_ADMIN_API_KEY in spec.env does not inject managed env",
			isvc: &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "sg", Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime:   RuntimeSGLANG,
					ExtraArgs: []string{"--enable-lora"},
					Env:       []corev1.EnvVar{{Name: sglangAdminAPIKeyEnv, Value: "user-admin"}},
				},
			},
			wantEnv: false,
		},
		{
			name: "sglang with user --admin-api-key in extraArgs does not inject managed env",
			isvc: &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "sg", Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime:   RuntimeSGLANG,
					ExtraArgs: []string{"--enable-lora", "--admin-api-key", "user-admin"},
				},
			},
			wantEnv: false,
		},
		{
			name: "sglang with spec.command does not inject managed env",
			isvc: &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "sg", Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime: RuntimeSGLANG,
					Command: []string{"python3", "-m", "sglang.launch_server"},
					Args:    []string{"--enable-lora"},
				},
			},
			wantEnv: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := b.BuildEnv(tc.isvc)
			var found *corev1.EnvVar
			for i := range env {
				if env[i].Name == sglangAdminAPIKeyEnv {
					found = &env[i]
				}
			}
			if tc.wantEnv {
				if found == nil || found.ValueFrom == nil || found.ValueFrom.SecretKeyRef == nil {
					t.Fatalf("expected non-optional SecretKeyRef for %s, got %+v", sglangAdminAPIKeyEnv, env)
				}
				ref := found.ValueFrom.SecretKeyRef
				if ref.Name != "sg-sglang-admin-key" || ref.Key != sglangAdminAPIKeySecretKey || ref.Optional != nil {
					t.Errorf("SecretKeyRef = %+v, want sg-sglang-admin-key/%s with Optional=nil", ref, sglangAdminAPIKeySecretKey)
				}
			} else if found != nil {
				t.Errorf("did not expect %s in BuildEnv, got %+v", sglangAdminAPIKeyEnv, found)
			}
		})
	}
}

func TestEnsureSGLangAdminKeySecretLifecycleAndPlantingGuard(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := inferencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sglang-lora",
			Namespace: "default",
			UID:       types.UID("uid-sglang-lora-1"),
		},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:   RuntimeSGLANG,
			ExtraArgs: []string{"--enable-lora"},
		},
	}

	t.Run("creates owned managed secret and stays idempotent", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc).Build()
		r := &InferenceServiceReconciler{Client: cl, Scheme: scheme}

		if err := r.ensureSGLangAdminKeySecret(context.Background(), isvc); err != nil {
			t.Fatalf("first ensureSGLangAdminKeySecret: %v", err)
		}
		sec := &corev1.Secret{}
		key := types.NamespacedName{Name: sglangAdminKeySecretName(isvc.Name), Namespace: isvc.Namespace}
		if err := cl.Get(context.Background(), key, sec); err != nil {
			t.Fatalf("get created Secret: %v", err)
		}
		if !sglangAdminKeySecretManagedBy(sec, isvc) {
			t.Fatalf("created Secret is not managed/owned by isvc: labels=%v owners=%v", sec.Labels, sec.OwnerReferences)
		}
		firstToken := string(sec.Data[sglangAdminAPIKeySecretKey])
		if len(firstToken) != sglangAdminAPIKeyBytes*2 {
			t.Fatalf("token length = %d, want %d hex chars", len(firstToken), sglangAdminAPIKeyBytes*2)
		}

		// Second call keeps the existing token intact (preserves rotation).
		if err := r.ensureSGLangAdminKeySecret(context.Background(), isvc); err != nil {
			t.Fatalf("second ensureSGLangAdminKeySecret: %v", err)
		}
		sec2 := &corev1.Secret{}
		if err := cl.Get(context.Background(), key, sec2); err != nil {
			t.Fatalf("re-get Secret: %v", err)
		}
		if string(sec2.Data[sglangAdminAPIKeySecretKey]) != firstToken {
			t.Errorf("second ensure rotated the token unexpectedly")
		}
	})

	t.Run("refuses pre-existing unmanaged secret", func(t *testing.T) {
		planted := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      sglangAdminKeySecretName(isvc.Name),
				Namespace: isvc.Namespace,
			},
			Data: map[string][]byte{sglangAdminAPIKeySecretKey: []byte("attacker-known-key")},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, planted).Build()
		r := &InferenceServiceReconciler{Client: cl, Scheme: scheme}

		err := r.ensureSGLangAdminKeySecret(context.Background(), isvc)
		var unmanaged *sglangAdminKeySecretNotManagedError
		if !errors.As(err, &unmanaged) {
			t.Fatalf("ensureSGLangAdminKeySecret err = %v, want *sglangAdminKeySecretNotManagedError", err)
		}
		// Must also refuse to resolve it on the LoRAAdapter side.
		if _, _, resolveErr := resolveSGLangAdminKey(context.Background(), cl, isvc); !errors.As(resolveErr, &unmanaged) {
			t.Fatalf("resolveSGLangAdminKey err = %v, want *sglangAdminKeySecretNotManagedError", resolveErr)
		}
	})

	t.Run("reconcileDeployment blocks deployment creation on foreign secret", func(t *testing.T) {
		model := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"},
			Spec: inferencev1alpha1.ModelSpec{
				Source: "hf://org/model",
				Hardware: &inferencev1alpha1.HardwareSpec{
					Accelerator: "cuda",
					GPU:         &inferencev1alpha1.GPUSpec{Enabled: true, Count: 1},
				},
			},
		}
		isvcWithModel := isvc.DeepCopy()
		isvcWithModel.Spec.ModelRef = model.Name
		planted := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      sglangAdminKeySecretName(isvc.Name),
				Namespace: isvc.Namespace,
			},
			Data: map[string][]byte{sglangAdminAPIKeySecretKey: []byte("attacker-known-key")},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(isvcWithModel, model, planted).
			WithStatusSubresource(&inferencev1alpha1.InferenceService{}).
			Build()
		r := &InferenceServiceReconciler{Client: cl, Scheme: scheme}

		cache := resolveEffectiveModelCache(isvcWithModel, model)
		dep, _, _, res, err := r.reconcileDeployment(context.Background(), isvcWithModel, cache, model, nil, nil, 1, true, false, runtimeCachePlan{})
		if err != nil {
			t.Fatalf("reconcileDeployment err = %v, want nil (refusal surfaced in status)", err)
		}
		if dep != nil {
			t.Fatalf("expected nil Deployment when foreign secret blocks creation, got %+v", dep)
		}
		if res == nil || res.RequeueAfter == 0 {
			t.Fatalf("expected bounded requeue result, got %+v", res)
		}
		gotISVC := &inferencev1alpha1.InferenceService{}
		if err := cl.Get(context.Background(), types.NamespacedName{Name: isvcWithModel.Name, Namespace: isvcWithModel.Namespace}, gotISVC); err != nil {
			t.Fatalf("get ISVC: %v", err)
		}
		if gotISVC.Status.SchedulingStatus != ReasonSGLangAdminKeySecretNotManaged {
			t.Errorf("SchedulingStatus = %q, want %s", gotISVC.Status.SchedulingStatus, ReasonSGLangAdminKeySecretNotManaged)
		}
		gotDep := &appsv1.Deployment{}
		if err := cl.Get(context.Background(), types.NamespacedName{Name: isvcWithModel.Name, Namespace: isvcWithModel.Namespace}, gotDep); !apierrors.IsNotFound(err) {
			t.Errorf("expected no Deployment to be created, got err=%v", err)
		}
	})
}
