//go:build e2e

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

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	"github.com/defilantech/llmkube/test/utils"
)

// The one-at-a-time rollout e2e (#2163) runs the part of
// spec.rolloutPolicy.strategy: OneAtATime that LLMKube does not implement: the
// Deployment controller replacing the pods, and the scheduler refusing a pod
// no GPU is free for. envtest runs neither.
//
// Kind nodes have no GPU, so the spec advertises nvidia.com/gpu as an extended
// resource in the node's status. The scheduler accounts for it as it does for
// a device plugin's GPUs; no device is attached, and the stand-in server never
// opens one. A CPU-only service would not do: the operator ignores the
// strategy on it.
const (
	rolloutTestNs      = "e2e-gpu-rollout"
	rolloutModel       = "rollout-model"
	rolloutGPUResource = "nvidia.com/gpu"
	rolloutReplicas    = 2
	// rolloutDrainSeconds is how long an outgoing pod keeps its GPU: the
	// stand-in server ignores SIGTERM, so it always uses its full grace period.
	rolloutDrainSeconds = 5
)

// rolloutPodEvent is one line of kubectl get --watch --output-watch-events.
type rolloutPodEvent struct {
	Type   string     `json:"type"`
	Object corev1.Pod `json:"object"`
}

// rolloutRecorder replays the pod watch of one service and checks the rollout
// invariants after every event. The API server delivers the changes of one
// resource in the order they were committed, so this sees each intermediate
// state; polling could miss a short overlap, and pod timestamps only have
// one-second resolution.
type rolloutRecorder struct {
	mu   sync.Mutex
	pods map[string]corev1.Pod
	// outgoing holds the pods that existed when the rollout was triggered. It
	// is nil until then, and the invariants are only checked afterwards.
	outgoing     map[string]bool
	replacements map[string]bool
	// waitedForGPU holds the replacements the scheduler turned away for lack
	// of a free GPU.
	waitedForGPU map[string]bool
	violations   []string
	timeline     []string
	// watchErr is set when the watch ends, after which the record is incomplete.
	watchErr error
}

func rolloutPodReady(pod corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func rolloutPodWaitsForGPU(pod corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled {
			return c.Status == corev1.ConditionFalse &&
				strings.Contains(c.Message, "Insufficient "+rolloutGPUResource)
		}
	}
	return false
}

// counts returns the pods that are not being deleted, and how many of those
// are Ready. A terminating pod is excluded from both: it no longer counts
// toward the Deployment's replicas and its endpoint is being withdrawn.
func (r *rolloutRecorder) counts() (active, ready int) {
	for _, pod := range r.pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		active++
		if rolloutPodReady(pod) {
			ready++
		}
	}
	return active, ready
}

func (r *rolloutRecorder) observe(ev rolloutPodEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()

	name := ev.Object.Name
	if ev.Type == "DELETED" {
		delete(r.pods, name)
	} else {
		r.pods[name] = ev.Object
	}
	active, ready := r.counts()
	line := fmt.Sprintf("%s %s terminating=%t ready=%t waitsForGPU=%t | active=%d ready=%d",
		ev.Type, name, ev.Object.DeletionTimestamp != nil, rolloutPodReady(ev.Object),
		rolloutPodWaitsForGPU(ev.Object), active, ready)
	r.timeline = append(r.timeline, line)

	if r.outgoing == nil {
		return
	}
	if !r.outgoing[name] {
		r.replacements[name] = true
		if rolloutPodWaitsForGPU(ev.Object) {
			r.waitedForGPU[name] = true
		}
	}
	if active > rolloutReplicas {
		r.violations = append(r.violations, "a replacement counted together with the pod it replaces: "+line)
	}
	if ready < rolloutReplicas-1 {
		r.violations = append(r.violations, "more than one replica was down: "+line)
	}
}

// begin marks the current pods as the outgoing ones and starts checking. It
// reports false until all of them are Ready, the state a rollout starts from.
func (r *rolloutRecorder) begin() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ready := r.counts(); ready != rolloutReplicas || len(r.pods) != rolloutReplicas {
		return false
	}
	r.outgoing = map[string]bool{}
	for name := range r.pods {
		r.outgoing[name] = true
	}
	return true
}

// expectConverged asserts that only Ready replacements are left.
func (r *rolloutRecorder) expectConverged(g Gomega) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g.Expect(r.watchErr).NotTo(HaveOccurred(), "the pod watch ended before the rollout did")
	for name := range r.pods {
		g.Expect(r.outgoing).NotTo(HaveKey(name), "outgoing pod %s is still there", name)
	}
	_, ready := r.counts()
	g.Expect(ready).To(Equal(rolloutReplicas), "not every replacement is Ready")
	g.Expect(r.pods).To(HaveLen(rolloutReplicas))
}

// result returns what the record holds so far.
func (r *rolloutRecorder) result() (violations []string, replacements, waitedForGPU int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.violations...), len(r.replacements), len(r.waitedForGPU)
}

// watchRolloutPods records the service's pods until the spec ends.
func watchRolloutPods(service string) *rolloutRecorder {
	rec := &rolloutRecorder{
		pods:         map[string]corev1.Pod{},
		replacements: map[string]bool{},
		waitedForGPU: map[string]bool{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", "get", "pods", "-n", rolloutTestNs,
		"-l", "inference.llmkube.dev/service="+service,
		"--watch", "--output-watch-events", "-o", "json")
	stdout, err := cmd.StdoutPipe()
	Expect(err).NotTo(HaveOccurred())
	cmd.Stderr = GinkgoWriter
	Expect(cmd.Start()).To(Succeed(), "Failed to start the pod watch")

	done := make(chan struct{})
	go func() {
		defer close(done)
		dec := json.NewDecoder(stdout)
		for {
			var ev rolloutPodEvent
			if err := dec.Decode(&ev); err != nil {
				if errors.Is(err, io.EOF) {
					err = errors.New("kubectl closed the watch")
				}
				rec.mu.Lock()
				rec.watchErr = err
				rec.mu.Unlock()
				return
			}
			rec.observe(ev)
		}
	}()
	DeferCleanup(func() {
		cancel()
		<-done
		_ = cmd.Wait()
		if CurrentSpecReport().Failed() {
			_, _ = fmt.Fprintf(GinkgoWriter, "\n==> pod events of %s, in order\n%s\n",
				service, strings.Join(rec.timeline, "\n"))
		}
	})
	return rec
}

var _ = Describe("One-at-a-time GPU rollout", Ordered, ContinueOnFailure, func() {
	var gpuNode string

	kubectl := func(args ...string) (string, error) {
		return utils.Run(exec.Command("kubectl", args...))
	}
	apply := func(manifest string) {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
	}
	getNodes := func(g Gomega) []corev1.Node {
		out, err := kubectl("get", "nodes", "-o", "json")
		g.Expect(err).NotTo(HaveOccurred())
		var nodes corev1.NodeList
		g.Expect(json.Unmarshal([]byte(out), &nodes)).To(Succeed())
		return nodes.Items
	}
	// advertiseGPUs sets the node's GPU capacity and waits for the kubelet to
	// carry it over to allocatable, which is what the scheduler reads.
	advertiseGPUs := func(count int) {
		By(fmt.Sprintf("advertising %d %s on node %s", count, rolloutGPUResource, gpuNode))
		_, err := kubectl("patch", "node", gpuNode, "--subresource=status", "--type=merge",
			"-p", fmt.Sprintf(`{"status":{"capacity":{%q:"%d"}}}`, rolloutGPUResource, count))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			for _, node := range getNodes(g) {
				if node.Name == gpuNode {
					allocatable := node.Status.Allocatable[rolloutGPUResource]
					g.Expect(allocatable.Value()).To(Equal(int64(count)))
				}
			}
		}, 2*time.Minute, time.Second).Should(Succeed(), "the kubelet never made the GPUs allocatable")
	}

	tearDown := func() {
		// Deleted while the operator still runs, so it can process the
		// InferenceService and Model teardown.
		By("cleaning up the test namespace and the PriorityClass")
		_, _ = kubectl("delete", "ns", rolloutTestNs, "--ignore-not-found")
		_, _ = kubectl("delete", "priorityclass", "llmkube-normal", "--ignore-not-found")

		By("withdrawing the advertised GPUs")
		_, _ = kubectl("patch", "node", gpuNode, "--subresource=status", "--type=merge",
			"-p", fmt.Sprintf(`{"status":{"capacity":{%q:null}}}`, rolloutGPUResource))

		By("undeploying the controller-manager")
		_, _ = utils.Run(exec.Command("make", "undeploy"))

		By("uninstalling CRDs")
		_, _ = utils.Run(exec.Command("make", "uninstall"))

		By("removing manager namespace")
		_, _ = kubectl("delete", "ns", namespace, "--ignore-not-found")
	}

	BeforeAll(func() {
		By("picking a schedulable node that has no GPU of its own")
		for _, node := range getNodes(Default) {
			_, hasGPU := node.Status.Capacity[rolloutGPUResource]
			Expect(hasGPU).To(BeFalse(), "node %s already advertises %s; this spec sets that count itself and "+
				"would overwrite it, so run it on a throwaway Kind cluster", node.Name, rolloutGPUResource)
			if gpuNode == "" && len(node.Spec.Taints) == 0 && !node.Spec.Unschedulable {
				gpuNode = node.Name
			}
		}
		Expect(gpuNode).NotTo(BeEmpty(), "no untainted node to advertise GPUs on")

		// Registered here and not as an AfterAll, which would also run when the
		// check above fails and uninstall LLMKube from a cluster that has GPUs.
		DeferCleanup(tearDown)

		By("creating manager namespace")
		_, err := kubectl("create", "ns", namespace)
		Expect(err).NotTo(HaveOccurred(), "Failed to create namespace")

		By("labeling the namespace to enforce the restricted security policy")
		_, err = kubectl("label", "--overwrite", "ns", namespace, "pod-security.kubernetes.io/enforce=restricted")
		Expect(err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

		By("installing CRDs")
		_, err = utils.Run(exec.Command("make", "install"))
		Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

		By("deploying the controller-manager")
		_, err = utils.Run(exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", projectImage)))
		Expect(err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")

		// The kustomize deploy does not install the PriorityClass the serving
		// pods name, and a ReplicaSet cannot create a pod without it.
		By("creating the PriorityClass the serving pods name")
		apply(`apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: llmkube-normal
value: 10000
preemptionPolicy: PreemptLowerPriority
globalDefault: false
`)

		// The repo-ID source is never fetched: every service sets skipModelInit.
		By("creating the test namespace and the Model")
		_, err = kubectl("create", "ns", rolloutTestNs)
		Expect(err).NotTo(HaveOccurred())
		apply(fmt.Sprintf(`apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: %s
  namespace: %s
spec:
  source: stub/stub
`, rolloutModel, rolloutTestNs))
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		for _, args := range [][]string{
			{"get", "inferenceservices,deploy,rs,pods", "-n", rolloutTestNs, "-o", "wide"},
			{"describe", "deployments", "-n", rolloutTestNs},
			{"get", "events", "-n", rolloutTestNs, "--sort-by=.lastTimestamp"},
			{"describe", "node", gpuNode},
			{"logs", "-n", namespace, "-l", "control-plane=controller-manager", "--tail=80"},
		} {
			out, err := kubectl(args...)
			_, _ = fmt.Fprintf(GinkgoWriter, "\n==> kubectl %s (err=%v)\n%s\n", strings.Join(args, " "), err, out)
		}
	})

	// rollService brings up a service with one GPU per replica, changes its pod
	// template, checks the rollout, and returns how many replacements the
	// scheduler held back for lack of a free GPU.
	rollService := func(service string) int {
		By("serving from every replica")
		apply(fmt.Sprintf(`apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  modelRef: %[3]s
  runtime: generic
  image: busybox:1.37.0
  command: ["sh", "-c", "trap '' TERM; exec httpd -f -p 8080"]
  skipModelInit: true
  replicas: %[4]d
  resources:
    gpu: 1
  terminationGracePeriodSeconds: %[5]d
  rolloutPolicy:
    strategy: OneAtATime
`, service, rolloutTestNs, rolloutModel, rolloutReplicas, rolloutDrainSeconds))
		// The next spec counts on the GPUs this service holds being free again.
		DeferCleanup(func() {
			_, _ = kubectl("delete", "inferenceservice", service, "-n", rolloutTestNs, "--ignore-not-found")
			Eventually(func(g Gomega) {
				out, err := kubectl("get", "pods", "-n", rolloutTestNs, "-o", "name")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).NotTo(ContainSubstring("pod/"))
			}, 2*time.Minute, time.Second).Should(Succeed(), "the service's pods never went away")
		})

		rec := watchRolloutPods(service)
		Eventually(rec.begin, 3*time.Minute, time.Second).Should(BeTrue(), "the service never became fully Ready")

		By("changing the pod template")
		_, err := kubectl("patch", "inferenceservice", service, "-n", rolloutTestNs, "--type=merge",
			"-p", `{"spec":{"env":[{"name":"E2E_REVISION","value":"2"}]}}`)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for every replica to be replaced")
		Eventually(rec.expectConverged, 3*time.Minute, time.Second).Should(Succeed(), "the rollout did not converge")

		By("checking no replacement overlapped its predecessor and a replica was Ready throughout")
		violations, replacements, waited := rec.result()
		Expect(violations).To(BeEmpty())
		Expect(replacements).To(Equal(rolloutReplicas), "the template change caused more than one rollout")

		By("checking the service reports Ready again")
		Eventually(func(g Gomega) {
			out, err := kubectl("get", "inferenceservice", service, "-n", rolloutTestNs,
				"-o", "jsonpath={.status.phase} {.status.readyReplicas}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(fmt.Sprintf("Ready %d", rolloutReplicas)))
		}, time.Minute, time.Second).Should(Succeed())
		return waited
	}

	// With GPUs to spare the scheduler would accept a surge pod, so only the
	// rollout strategy can be what keeps the pods from overlapping.
	It("replaces one pod at a time even when spare GPUs would allow an overlap", func() {
		advertiseGPUs(2 * rolloutReplicas)
		waited := rollService("rollout-spare-gpus")
		Expect(waited).To(BeZero(), "a replacement waited for a GPU on a node with spare ones")
	})

	// The #192 shape. A rollout that needs a spare GPU never finishes here.
	It("converges when the service already holds every GPU on the node", func() {
		advertiseGPUs(rolloutReplicas)
		waited := rollService("rollout-no-spare-gpu")
		// Each outgoing pod drains for rolloutDrainSeconds with its GPU still
		// allocated. A replacement that never had to wait would mean the node
		// was not full, and the spec would prove nothing.
		Expect(waited).To(Equal(rolloutReplicas), "the node had a GPU to spare")
	})
})
