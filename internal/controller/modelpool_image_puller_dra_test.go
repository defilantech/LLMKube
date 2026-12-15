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
	"reflect"
	"sort"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func sortedDrivers(s driverSet) []string {
	if s == nil {
		return nil
	}
	out := []string{}
	for d := range s {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// #2648 review: the driver bound read from a selector must never be narrower
// than what the selector can match, or a puller is kept off a node the member
// can use. nil is "unbounded": the puller falls back to the copied placement.
func TestCelDrivers(t *testing.T) {
	for _, tc := range []struct {
		expr string
		want []string
	}{
		// The NVIDIA DRA driver's gpu.nvidia.com class.
		{`device.driver == 'gpu.nvidia.com' && device.attributes['gpu.nvidia.com'].type == 'gpu'`, []string{"gpu.nvidia.com"}},
		{`'gpu.nvidia.com' == device.driver`, []string{"gpu.nvidia.com"}},
		{`device.driver in ['a.example.com', 'b.example.com']`, []string{"a.example.com", "b.example.com"}},
		{`device.driver == 'a.example.com' || device.driver == 'b.example.com'`, []string{"a.example.com", "b.example.com"}},
		{`device.driver == 'a.example.com' && device.driver == 'b.example.com'`, []string{}},
		// One side of an || that does not bound the driver unbounds it all.
		{`device.driver == 'a.example.com' || device.attributes['x'].y == 1`, nil},
		{`device.attributes['gpu.nvidia.com'].type == 'gpu'`, nil},
		{`!(device.driver == 'a.example.com')`, nil},
		{`device.driver != 'a.example.com'`, nil},
		{`device.driver == device.attributes['x'].name`, nil},
		{`device.driver in ['a.example.com', device.attributes['x'].name]`, nil},
		{`has(device.driver)`, nil},
		{`true`, nil},
		{`device.driver ==`, nil},
	} {
		if got := sortedDrivers(celDrivers(tc.expr)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("celDrivers(%q) = %#v, want %#v", tc.expr, got, tc.want)
		}
	}
}

func TestSelectorsDriversIntersect(t *testing.T) {
	sel := func(expr string) resourcev1.DeviceSelector {
		return resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: expr}}
	}
	if got := selectorsDrivers(nil); got != nil {
		t.Fatalf("no selectors = %v, want unbounded", got)
	}
	got := selectorsDrivers([]resourcev1.DeviceSelector{
		sel(`device.driver in ['a.example.com', 'b.example.com']`),
		sel(`device.attributes['x'].y == 1`),
		sel(`device.driver == 'b.example.com'`),
	})
	if want := []string{"b.example.com"}; !reflect.DeepEqual(sortedDrivers(got), want) {
		t.Fatalf("selectorsDrivers = %v, want %v: every selector must match", sortedDrivers(got), want)
	}
}

func TestNodesPublishing(t *testing.T) {
	const gpu = "gpu.nvidia.com"
	local := func(driver, node string, devices int) resourcev1.ResourceSlice {
		s := resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: driver, NodeName: ptr.To(node)}}
		for range devices {
			s.Spec.Devices = append(s.Spec.Devices, resourcev1.Device{Name: "d"})
		}
		return s
	}
	for _, tc := range []struct {
		name        string
		slices      []resourcev1.ResourceSlice
		wantNodes   []string
		wantBounded bool
	}{
		{"node-local slices of the driver", []resourcev1.ResourceSlice{
			local(gpu, "gpu-1", 1), local(gpu, "gpu-2", 2), local("nic.example.com", "cp-1", 1),
		}, []string{"gpu-1", "gpu-2"}, true},
		{"an empty slice publishes no device", []resourcev1.ResourceSlice{local(gpu, "gpu-1", 0)}, []string{}, true},
		{"no slice of the driver", []resourcev1.ResourceSlice{local("nic.example.com", "cp-1", 1)}, []string{}, true},
		{"per-device node names", []resourcev1.ResourceSlice{{Spec: resourcev1.ResourceSliceSpec{
			Driver: gpu, PerDeviceNodeSelection: ptr.To(true),
			Devices: []resourcev1.Device{{Name: "a", NodeName: ptr.To("gpu-3")}},
		}}}, []string{"gpu-3"}, true},
		{"a device reachable from all nodes", []resourcev1.ResourceSlice{
			local(gpu, "gpu-1", 1), {Spec: resourcev1.ResourceSliceSpec{Driver: gpu, AllNodes: ptr.To(true)}},
		}, nil, false},
		{"a device reachable through a node selector", []resourcev1.ResourceSlice{{Spec: resourcev1.ResourceSliceSpec{
			Driver: gpu, NodeSelector: &corev1.NodeSelector{},
		}}}, nil, false},
		{"a per-device selection without a node name", []resourcev1.ResourceSlice{{Spec: resourcev1.ResourceSliceSpec{
			Driver: gpu, PerDeviceNodeSelection: ptr.To(true),
			Devices: []resourcev1.Device{{Name: "a", AllNodes: ptr.To(true)}},
		}}}, nil, false},
		// Another driver's network-attached devices do not unbound this one.
		{"another driver's all-nodes slice", []resourcev1.ResourceSlice{
			local(gpu, "gpu-1", 1), {Spec: resourcev1.ResourceSliceSpec{Driver: "nic.example.com", AllNodes: ptr.To(true)}},
		}, []string{"gpu-1"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes, bounded := nodesPublishing(tc.slices, driverSet{gpu: true})
			if bounded != tc.wantBounded {
				t.Fatalf("bounded = %v, want %v", bounded, tc.wantBounded)
			}
			if !bounded {
				return
			}
			got := sortedDrivers(driverSet(nodes))
			if !reflect.DeepEqual(got, tc.wantNodes) {
				t.Fatalf("nodes = %v, want %v", got, tc.wantNodes)
			}
		})
	}
}

func TestResourceSliceSpecChanged(t *testing.T) {
	old := &resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: "gpu.nvidia.com", NodeName: ptr.To("gpu-1")}}
	relabeled := old.DeepCopy()
	relabeled.Labels = map[string]string{"x": "y"}
	moved := old.DeepCopy()
	moved.Spec.NodeName = ptr.To("gpu-2")
	if resourceSliceSpecChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: relabeled}) {
		t.Error("a metadata-only update must not re-pin pullers")
	}
	if !resourceSliceSpecChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: moved}) {
		t.Error("a spec update must re-pin pullers")
	}
}

// A firstAvailable request is satisfied by any one alternative, so one whose
// DeviceClass is missing must not cost the member its puller while another
// alternative can still be allocated.
func TestRequestDriversFirstAvailable(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := resourcev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add resource scheme: %v", err)
	}
	class := &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{
			Expression: `device.driver == 'gpu.nvidia.com'`,
		}}}},
	}
	r := &ModelPoolReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(class).Build()}
	req := func(classes ...string) resourcev1.DeviceRequest {
		out := resourcev1.DeviceRequest{Name: "gpu"}
		for _, c := range classes {
			out.FirstAvailable = append(out.FirstAvailable, resourcev1.DeviceSubRequest{Name: c, DeviceClassName: c})
		}
		return out
	}

	drivers, problem, err := r.requestDrivers(context.Background(), req("missing", "gpu"), map[string]driverSet{})
	if err != nil || problem != "" {
		t.Fatalf("requestDrivers = problem %q, err %v; want the usable alternative", problem, err)
	}
	if got := sortedDrivers(drivers); !reflect.DeepEqual(got, []string{"gpu.nvidia.com"}) {
		t.Fatalf("drivers = %v, want [gpu.nvidia.com]", got)
	}

	_, problem, err = r.requestDrivers(context.Background(), req("missing", "gone"), map[string]driverSet{})
	if err != nil || problem != "DeviceClass missing not found" {
		t.Fatalf("requestDrivers with no usable alternative = problem %q, err %v; want the first missing class", problem, err)
	}
}

// #2679 review: every request of every claim must be satisfied on the Pod's
// node, so a request no node list bounds (a network device reachable from all
// nodes, or a class that names no driver) must not drop the bound another
// request gives. Only when no request is bounded does the puller fall back to
// the copied placement.
func TestDRANodesKeepsBoundPastUnboundedRequest(t *testing.T) {
	const gpu, nic, noDriver = "gpu.nvidia.com", "nic.example.com", "no-driver"
	scheme := runtime.NewScheme()
	if err := resourcev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add resource scheme: %v", err)
	}
	class := func(name, expr string) *resourcev1.DeviceClass {
		return &resourcev1.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{
				Expression: expr,
			}}}},
		}
	}
	claim := func(name string, classes ...string) *resourcev1.ResourceClaim {
		c := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
		for _, cl := range classes {
			c.Spec.Devices.Requests = append(c.Spec.Devices.Requests, resourcev1.DeviceRequest{
				Name: cl, Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: cl},
			})
		}
		return c
	}
	slice := func(name, driver string, spec resourcev1.ResourceSliceSpec) *resourcev1.ResourceSlice {
		spec.Driver = driver
		spec.Devices = []resourcev1.Device{{Name: "d"}}
		return &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
	}
	r := &ModelPoolReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		class(gpu, `device.driver == 'gpu.nvidia.com'`),
		class(nic, `device.driver == 'nic.example.com'`),
		class(noDriver, `device.attributes['x'].y == 1`),
		slice("gpu-1", gpu, resourcev1.ResourceSliceSpec{NodeName: ptr.To("gpu-1")}),
		slice("gpu-2", gpu, resourcev1.ResourceSliceSpec{NodeName: ptr.To("gpu-2")}),
		// A cluster-wide network device: no node list bounds it.
		slice("fabric", nic, resourcev1.ResourceSliceSpec{AllNodes: ptr.To(true)}),
		claim("gpu", gpu),
		claim("nic", nic),
		claim("no-driver", noDriver),
		claim("nic-then-gpu", nic, gpu),
		claim("no-driver-then-gpu", noDriver, gpu),
	).Build()}
	pod := func(claims ...string) []corev1.PodResourceClaim {
		out := make([]corev1.PodResourceClaim, 0, len(claims))
		for _, c := range claims {
			out = append(out, corev1.PodResourceClaim{Name: c, ResourceClaimName: ptr.To(c)})
		}
		return out
	}

	for _, tc := range []struct {
		name        string
		claims      []corev1.PodResourceClaim
		wantNodes   []string
		wantBounded bool
	}{
		{"an all-nodes claim before a node-local one", pod("nic", "gpu"), []string{"gpu-1", "gpu-2"}, true},
		{"a node-local claim before an all-nodes one", pod("gpu", "nic"), []string{"gpu-1", "gpu-2"}, true},
		{"a class naming no driver before a node-local claim", pod("no-driver", "gpu"), []string{"gpu-1", "gpu-2"}, true},
		{"an all-nodes request before a node-local one in one claim", pod("nic-then-gpu"), []string{"gpu-1", "gpu-2"}, true},
		{"a no-driver request before a node-local one in one claim", pod("no-driver-then-gpu"), []string{"gpu-1", "gpu-2"}, true},
		{"only unbounded claims", pod("nic", "no-driver"), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reach, err := r.draNodes(context.Background(), "default", tc.claims)
			if err != nil || reach.problem != "" {
				t.Fatalf("draNodes = problem %q, err %v", reach.problem, err)
			}
			if reach.bounded != tc.wantBounded {
				t.Fatalf("bounded = %v, want %v", reach.bounded, tc.wantBounded)
			}
			if !reflect.DeepEqual(reach.nodes, tc.wantNodes) {
				t.Fatalf("nodes = %v, want %v", reach.nodes, tc.wantNodes)
			}
		})
	}
}
