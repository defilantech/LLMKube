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
package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// cleanupFixture is an agent over a temporary store, with a server its
// executor really downloads from and a clock the test moves.
type cleanupFixture struct {
	t       *testing.T
	agent   *MetalAgent
	cleaner *modelStoreCleaner
	store   string
	url     string
	clock   time.Time
	getErr  error
	listErr error
}

func newCleanupFixture(t *testing.T, store, namespace, apiServer string) *cleanupFixture {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("gguf-bytes"))
	}))
	t.Cleanup(srv.Close)
	f := &cleanupFixture{t: t, store: store, url: srv.URL, clock: time.Now()}
	c := fake.NewClientBuilder().WithScheme(newTestScheme()).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if f.getErr != nil {
				return f.getErr
			}
			return w.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, w client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if f.listErr != nil {
				return f.listErr
			}
			return w.List(ctx, list, opts...)
		},
	}).Build()
	f.agent = NewMetalAgent(MetalAgentConfig{
		K8sClient: c, Namespace: namespace, APIServerHost: apiServer,
		LlamaServerBin: "/bin/llama-server", ModelStorePath: store, StateDir: t.TempDir(),
		AllowedDownloadHosts:   []string{"127.0.0.1"},
		ModelStoreCleanup:      ModelStoreCleanupDelete,
		ModelStoreCleanupGrace: time.Hour,
	})
	f.agent.buildExecutors()
	f.agent.downloadRecords.now = func() time.Time { return f.clock }
	f.cleaner = f.agent.newModelStoreCleaner()
	return f
}

func (f *cleanupFixture) create(objs ...client.Object) {
	f.t.Helper()
	for _, o := range objs {
		if err := f.agent.config.K8sClient.Create(f.t.Context(), o); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *cleanupFixture) model(name, source string) *inferencev1alpha1.Model {
	return &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec:       inferencev1alpha1.ModelSpec{Source: source},
	}
}

func (f *cleanupFixture) service(modelRef string, extraArgs ...string) *inferencev1alpha1.InferenceService {
	return &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "s"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: modelRef, ExtraArgs: extraArgs},
	}
}

// start gets the file for the Model "m" of ns as an engine start does.
func (f *cleanupFixture) start(ns, file string) string {
	f.t.Helper()
	exec := f.agent.executors[runtimeLlamaServer].(*MetalExecutor)
	path, err := exec.ensureRecordedModel(f.t.Context(), ExecutorConfig{
		Namespace: ns, ModelName: "m", ModelSource: f.url + "/" + file,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *cleanupFixture) pass() {
	f.t.Helper()
	if err := f.cleaner.run(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

// passes runs one pass, lets the grace period elapse and runs another.
func (f *cleanupFixture) passes() {
	f.t.Helper()
	f.clock = f.clock.Add(time.Minute)
	f.pass()
	f.clock = f.clock.Add(2 * time.Hour)
	f.pass()
}

func wantFile(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if got := err == nil; got != want {
		t.Errorf("%s exists = %v, want %v", path, got, want)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestModelStoreCleanup_RemovesUnreferencedDownload is #2409: a download whose
// Model is gone is deleted with its sidecars, but only after the grace period.
func TestModelStoreCleanup_RemovesUnreferencedDownload(t *testing.T) {
	f := newCleanupFixture(t, t.TempDir(), "default", "c1")
	path := f.start("default", "a.gguf")
	writeTestFile(t, sha256StampPath(path), "stamp")
	writeTestFile(t, validatorPartialPath(path, "old"), "partial")
	writeTestFile(t, path+".partial", "partial")

	f.clock = f.clock.Add(time.Minute)
	f.pass()
	f.clock = f.clock.Add(59 * time.Minute)
	f.pass()
	wantFile(t, path, true)

	f.clock = f.clock.Add(time.Minute)
	f.pass()
	wantFile(t, filepath.Dir(path), false)
}

// TestModelStoreCleanup_Keeps covers every reason a download stays.
func TestModelStoreCleanup_Keeps(t *testing.T) {
	cases := map[string]func(f *cleanupFixture, path string){
		"its Model still references it": func(f *cleanupFixture, _ string) {
			f.create(f.model("m", f.url+"/a.gguf"))
		},
		"dry run": func(f *cleanupFixture, _ string) { f.cleaner.dryRun = true },
		"the Model lookup fails": func(f *cleanupFixture, _ string) {
			f.getErr = errors.New("forbidden")
		},
		"an InferenceService names the missing Model": func(f *cleanupFixture, _ string) {
			f.create(f.service("m"))
		},
		"extraArgs name it by absolute path": func(f *cleanupFixture, path string) {
			f.create(f.service("other", "--model-draft="+path))
		},
		"extraArgs name it in a composite value": func(f *cleanupFixture, _ string) {
			f.create(f.service("other", "--lora-scaled", "m/a.gguf:0.5"))
		},
		"extraArgs name its directory": func(f *cleanupFixture, path string) {
			f.create(f.service("other", "--models-dir", filepath.Dir(path)))
		},
		"its Model names it in another case": func(f *cleanupFixture, _ string) {
			f.create(f.model("m", f.url+"/A.GGUF"))
		},
		"extraArgs name it in another case": func(f *cleanupFixture, path string) {
			f.create(f.service("other", "--model-draft", filepath.Join(filepath.Dir(path), "A.GGUF")))
		},
		"extraArgs name its directory under the home directory": func(f *cleanupFixture, path string) {
			f.agent.home = filepath.Dir(filepath.Dir(path))
			f.create(f.service("other", "--models-dir=~/m"))
		},
		"a served Model loads it as a local source": func(f *cleanupFixture, path string) {
			f.create(f.service("local"), f.model("local", "file://"+path))
		},
		"a served Model loads its directory by relative source": func(f *cleanupFixture, _ string) {
			f.create(f.service("mlx"), f.model("mlx", "m"))
		},
		"a served Model reaches it through a symlink": func(f *cleanupFixture, path string) {
			link := filepath.Join(f.t.TempDir(), "link.gguf")
			if err := os.Symlink(path, link); err != nil {
				f.t.Fatal(err)
			}
			f.create(f.service("local"), f.model("local", link))
		},
		"a running engine loaded it": func(f *cleanupFixture, path string) {
			f.agent.processes["default/s"] = &ManagedProcess{ModelPath: path}
		},
		"its owner replaced the file": func(f *cleanupFixture, path string) {
			writeTestFile(f.t, path, "hand-placed weights")
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			// Resolved, as cmd/metal-agent resolves the store: macOS's temp
			// directory sits behind a symlink.
			store, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			f := newCleanupFixture(t, store, "default", "c1")
			path := f.start("default", "a.gguf")
			arrange(f, path)
			f.passes()
			wantFile(t, path, true)
		})
	}
}

// TestModelStoreCleanup_AbortsWhenServicesCannotBeListed: without the list the
// pass does not know what engines load, so it deletes nothing.
func TestModelStoreCleanup_AbortsWhenServicesCannotBeListed(t *testing.T) {
	f := newCleanupFixture(t, t.TempDir(), "default", "c1")
	path := f.start("default", "a.gguf")
	f.clock = f.clock.Add(time.Minute)
	f.pass()
	f.clock = f.clock.Add(2 * time.Hour)
	f.listErr = errors.New("api down")
	if err := f.cleaner.run(t.Context()); err == nil {
		t.Error("run = nil, want the list error")
	}
	wantFile(t, path, true)
}

// TestModelStoreCleanup_SourceChange: the file of a Model's previous source
// goes, the one it names now stays.
func TestModelStoreCleanup_SourceChange(t *testing.T) {
	f := newCleanupFixture(t, t.TempDir(), "default", "c1")
	oldPath := f.start("default", "old.gguf")
	newPath := f.start("default", "new.gguf")
	f.create(f.model("m", f.url+"/new.gguf"), f.service("m"))
	f.passes()
	wantFile(t, oldPath, false)
	wantFile(t, newPath, true)
}

// TestModelStoreCleanup_LeavesUnrecordedFiles: a file that was in the slot
// before the agent used it has no record, even after a start loads it.
func TestModelStoreCleanup_LeavesUnrecordedFiles(t *testing.T) {
	f := newCleanupFixture(t, t.TempDir(), "default", "c1")
	path := filepath.Join(f.store, "m", "a.gguf")
	writeTestFile(t, path, "hand-placed")
	f.start("default", "a.gguf")
	f.passes()
	wantFile(t, path, true)
}

// TestDownloadRecords_UnreadableSlotIsNotRecorded: a file claim could not look
// at may be hand-placed, so published must not take it for a fresh download.
func TestDownloadRecords_UnreadableSlotIsNotRecorded(t *testing.T) {
	f := newCleanupFixture(t, t.TempDir(), "default", "c1")
	path := filepath.Join(f.store, "m", "a.gguf")
	records := f.agent.downloadRecords
	records.lstat = func(string) (os.FileInfo, error) { return nil, os.ErrPermission }
	before, ok := records.claim(path, "default", "m")
	records.lstat = os.Lstat
	writeTestFile(t, path, "hand-placed")
	if ok {
		records.published(path, "default", "m", before)
	}
	f.passes()
	wantFile(t, path, true)
}

// TestModelStoreCleanup_SharedSlot: the layout has no namespace, so same-named
// Models share a file. It goes only when the last of them does, whether the
// other one belongs to another namespace or another cluster.
func TestModelStoreCleanup_SharedSlot(t *testing.T) {
	for name, other := range map[string]struct{ ns, apiServer string }{
		"another namespace": {"team-b", "c1"},
		"another cluster":   {"team-a", "c2"},
	} {
		t.Run(name, func(t *testing.T) {
			store := t.TempDir()
			a := newCleanupFixture(t, store, "team-a", "c1")
			b := newCleanupFixture(t, store, other.ns, other.apiServer)
			path := a.start("team-a", "a.gguf")
			b.start(other.ns, "a.gguf")

			a.passes()
			wantFile(t, path, true)
			b.passes()
			wantFile(t, path, false)
		})
	}
}

// TestDownloadRecords_DropYieldsToAClaim: a start that claims the slot after
// the pass began checking references keeps its file.
func TestDownloadRecords_DropYieldsToAClaim(t *testing.T) {
	f := newCleanupFixture(t, t.TempDir(), "default", "c1")
	path := f.start("default", "a.gguf")
	recs, err := f.agent.downloadRecords.list()
	if err != nil || len(recs) != 1 {
		t.Fatalf("records = %v, %v; want one", recs, err)
	}
	asOf := f.clock.Add(time.Minute)
	f.clock = asOf.Add(time.Second)
	f.start("default", "a.gguf")
	if _, err := f.agent.downloadRecords.drop(recs[0], asOf); err != nil {
		t.Fatal(err)
	}
	wantFile(t, path, true)
}

// TestModelStoreCleanup_IgnoresForgedRecords: a record cannot name a file
// outside its own directory.
func TestModelStoreCleanup_IgnoresForgedRecords(t *testing.T) {
	f := newCleanupFixture(t, t.TempDir(), "default", "c1")
	victim := filepath.Join(f.store, "victim.gguf")
	writeTestFile(t, victim, "x")
	writeTestFile(t, filepath.Join(f.store, "m", ".x"+downloadRecordSuffix),
		`{"apiServer":"c1","namespace":"default","model":"m","file":"../victim.gguf"}`)
	recs, err := f.agent.downloadRecords.list()
	if err != nil || len(recs) != 0 {
		t.Errorf("records = %v, %v; want none", recs, err)
	}
	f.passes()
	wantFile(t, victim, true)
}

// TestRunModelStoreCleanup_OffByDefault: an agent whose operator did not opt
// in returns at once instead of starting the loop.
func TestRunModelStoreCleanup_OffByDefault(t *testing.T) {
	for _, mode := range []string{"", ModelStoreCleanupOff} {
		f := newCleanupFixture(t, t.TempDir(), "default", "c1")
		path := f.start("default", "a.gguf")
		f.agent.config.ModelStoreCleanup = mode
		f.agent.config.ModelStoreCleanupGrace = 0
		done := make(chan struct{})
		go func() { f.agent.runModelStoreCleanup(t.Context()); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("mode %q: the cleanup loop is running", mode)
		}
		wantFile(t, path, true)
	}
}

// TestStartProcess_RecordsItsDownload: the engine start path itself writes the
// record the cleanup needs, even when the engine then fails to start.
func TestStartProcess_RecordsItsDownload(t *testing.T) {
	f := newCleanupFixture(t, t.TempDir(), "default", "c1")
	exec := f.agent.executors[runtimeLlamaServer].(*MetalExecutor)
	exec.llamaServerBin = filepath.Join(t.TempDir(), "no-such-llama-server")
	if _, err := exec.StartProcess(t.Context(), ExecutorConfig{
		Namespace: "default", Name: "s", ModelName: "m", ModelSource: f.url + "/a.gguf",
	}); err == nil {
		t.Fatal("StartProcess = nil error, want the missing binary's")
	}
	path := filepath.Join(f.store, "m", "a.gguf")
	wantFile(t, path, true)
	f.passes()
	wantFile(t, path, false)
}
