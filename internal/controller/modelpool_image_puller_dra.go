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
	"fmt"
	"sort"
	"sync"

	"github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// A member that gets its GPU through DRA requests no extended resource, so
// nodesAdvertising cannot narrow its puller, and its Deployment often carries
// no node selector either: only the GPU toleration. Without more, the puller
// lands on every node the toleration does not exclude, control planes with
// PreferNoSchedule included, and each keeps a 10-16 GB image (#2648 review).
//
// A shared claim's status.allocation.nodeSelector names the node, but it is
// cleared once the last consumer stops, which is exactly when a stopped member
// needs its image kept. The ResourceSlices are what stays: a claim can only be
// allocated from devices some slice publishes, so the nodes publishing a
// device of a driver the claim's device classes accept are a stable superset
// of where the member can run.

// driverSet is the set of DRA drivers a device selector can match. nil means
// the selector does not bound the driver; an empty, non-nil set matches none.
type driverSet map[string]bool

func intersectDrivers(a, b driverSet) driverSet {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	out := driverSet{}
	for d := range a {
		if b[d] {
			out[d] = true
		}
	}
	return out
}

func unionDrivers(a, b driverSet) driverSet {
	if a == nil || b == nil {
		return nil
	}
	out := driverSet{}
	for d := range a {
		out[d] = true
	}
	for d := range b {
		out[d] = true
	}
	return out
}

// celParser only parses: no variable is declared and nothing is evaluated, so
// one environment serves every expression.
var celParser = sync.OnceValues(func() (*cel.Env, error) { return cel.NewEnv() })

// celDrivers bounds the drivers a DRA CEL selector can match by reading its
// syntax tree, without evaluating it: device.driver == "x", "x" ==
// device.driver and device.driver in ["x", "y"], combined with && and ||.
// Anything else (attribute checks, negation, a conditional, a parse error)
// leaves the driver unbounded. Every result is a superset of what the
// selector can match, so a puller is never kept off a node the member can use.
func celDrivers(expression string) driverSet {
	env, err := celParser()
	if err != nil {
		return nil
	}
	parsed, iss := env.Parse(expression)
	if iss.Err() != nil {
		return nil
	}
	return exprDrivers(parsed.NativeRep().Expr())
}

func exprDrivers(e celast.Expr) driverSet {
	if e.Kind() != celast.CallKind {
		return nil
	}
	call := e.AsCall()
	args := call.Args()
	switch call.FunctionName() {
	case operators.LogicalAnd:
		var out driverSet
		for _, arg := range args {
			out = intersectDrivers(out, exprDrivers(arg))
		}
		return out
	case operators.LogicalOr:
		out := driverSet{}
		for _, arg := range args {
			out = unionDrivers(out, exprDrivers(arg))
		}
		return out
	case operators.Equals:
		if len(args) != 2 {
			return nil
		}
		lit := args[1]
		if !isDeviceDriver(args[0]) {
			if !isDeviceDriver(args[1]) {
				return nil
			}
			lit = args[0]
		}
		if s, ok := stringLiteral(lit); ok {
			return driverSet{s: true}
		}
	case operators.In:
		if len(args) != 2 || !isDeviceDriver(args[0]) || args[1].Kind() != celast.ListKind {
			return nil
		}
		out := driverSet{}
		for _, el := range args[1].AsList().Elements() {
			s, ok := stringLiteral(el)
			if !ok {
				return nil
			}
			out[s] = true
		}
		return out
	}
	return nil
}

func isDeviceDriver(e celast.Expr) bool {
	if e.Kind() != celast.SelectKind {
		return false
	}
	sel := e.AsSelect()
	return !sel.IsTestOnly() && sel.FieldName() == "driver" &&
		sel.Operand().Kind() == celast.IdentKind && sel.Operand().AsIdent() == "device"
}

func stringLiteral(e celast.Expr) (string, bool) {
	if e.Kind() != celast.LiteralKind {
		return "", false
	}
	s, ok := e.AsLiteral().Value().(string)
	return s, ok
}

// selectorsDrivers bounds a list of selectors, all of which a device must
// match.
func selectorsDrivers(selectors []resourcev1.DeviceSelector) driverSet {
	var out driverSet
	for _, s := range selectors {
		if s.CEL != nil {
			out = intersectDrivers(out, celDrivers(s.CEL.Expression))
		}
	}
	return out
}

// draNodeReach is where a member's DRA claims can be allocated. When bounded
// is false no request is tied to a node (each can be satisfied by a device
// not tied to one, or by a driver the selectors do not name), and the copied
// placement stays the only limit. problem names a claim, claim template or
// device class that does not exist yet, so the claims cannot be allocated.
type draNodeReach struct {
	nodes   []string
	bounded bool
	problem string
}

// draNodes resolves the nodes on which every pod-level resource claim in the
// member's template can be allocated: each request of each claim needs a
// device there, so the per-request node sets are intersected. A request that
// no node list bounds constrains nothing, but the Pod still needs every other
// request, so it is skipped rather than dropping the bound the others give.
func (r *ModelPoolReconciler) draNodes(ctx context.Context, namespace string, claims []corev1.PodResourceClaim) (draNodeReach, error) {
	slices := &resourcev1.ResourceSliceList{}
	if err := r.List(ctx, slices); err != nil {
		return draNodeReach{}, fmt.Errorf("list ResourceSlices: %w", err)
	}
	classes := map[string]driverSet{}
	var nodes map[string]bool
	for _, pc := range claims {
		spec, problem, err := r.podClaimSpec(ctx, namespace, pc)
		if err != nil || problem != "" {
			return draNodeReach{problem: problem}, err
		}
		for _, req := range spec.Devices.Requests {
			drivers, problem, err := r.requestDrivers(ctx, req, classes)
			if err != nil || problem != "" {
				return draNodeReach{problem: problem}, err
			}
			if drivers == nil {
				continue
			}
			reach, bounded := nodesPublishing(slices.Items, drivers)
			if !bounded {
				continue
			}
			if nodes == nil {
				nodes = reach
				continue
			}
			for n := range nodes {
				if !reach[n] {
					delete(nodes, n)
				}
			}
		}
	}
	if nodes == nil {
		// No request is tied to a node, or the claims request no device.
		return draNodeReach{}, nil
	}
	out := make([]string, 0, len(nodes))
	for n := range nodes {
		out = append(out, n)
	}
	sort.Strings(out)
	return draNodeReach{nodes: out, bounded: true}, nil
}

// podClaimSpec reads the spec a pod-level claim resolves to: the shared
// ResourceClaim's, or the one its ResourceClaimTemplate stamps out per Pod.
func (r *ModelPoolReconciler) podClaimSpec(ctx context.Context, namespace string, pc corev1.PodResourceClaim) (*resourcev1.ResourceClaimSpec, string, error) {
	switch {
	case pc.ResourceClaimName != nil:
		claim := &resourcev1.ResourceClaim{}
		err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: *pc.ResourceClaimName}, claim)
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("ResourceClaim %s not found", *pc.ResourceClaimName), nil
		}
		if err != nil {
			return nil, "", fmt.Errorf("get ResourceClaim %q: %w", *pc.ResourceClaimName, err)
		}
		return &claim.Spec, "", nil
	case pc.ResourceClaimTemplateName != nil:
		tmpl := &resourcev1.ResourceClaimTemplate{}
		err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: *pc.ResourceClaimTemplateName}, tmpl)
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("ResourceClaimTemplate %s not found", *pc.ResourceClaimTemplateName), nil
		}
		if err != nil {
			return nil, "", fmt.Errorf("get ResourceClaimTemplate %q: %w", *pc.ResourceClaimTemplateName, err)
		}
		return &tmpl.Spec.Spec, "", nil
	}
	return &resourcev1.ResourceClaimSpec{}, "", nil
}

// requestDrivers bounds the drivers that can satisfy one device request: its
// device class's selectors and its own, or for firstAvailable any of the
// alternatives. classes caches a pass's DeviceClass lookups.
func (r *ModelPoolReconciler) requestDrivers(
	ctx context.Context,
	req resourcev1.DeviceRequest,
	classes map[string]driverSet,
) (driverSet, string, error) {
	exact := func(className string, selectors []resourcev1.DeviceSelector) (driverSet, string, error) {
		class, ok := classes[className]
		if !ok {
			dc := &resourcev1.DeviceClass{}
			err := r.Get(ctx, types.NamespacedName{Name: className}, dc)
			if apierrors.IsNotFound(err) {
				return nil, fmt.Sprintf("DeviceClass %s not found", className), nil
			}
			if err != nil {
				return nil, "", fmt.Errorf("get DeviceClass %q: %w", className, err)
			}
			class = selectorsDrivers(dc.Spec.Selectors)
			classes[className] = class
		}
		return intersectDrivers(class, selectorsDrivers(selectors)), "", nil
	}
	if req.Exactly != nil {
		return exact(req.Exactly.DeviceClassName, req.Exactly.Selectors)
	}
	if len(req.FirstAvailable) == 0 {
		return nil, "", nil
	}
	// An alternative whose class is missing cannot be allocated, but the
	// others still can; only when none can is the request a problem.
	out := driverSet{}
	firstProblem := ""
	usable := false
	for _, sub := range req.FirstAvailable {
		drivers, problem, err := exact(sub.DeviceClassName, sub.Selectors)
		if err != nil {
			return nil, "", err
		}
		if problem != "" {
			if firstProblem == "" {
				firstProblem = problem
			}
			continue
		}
		usable = true
		out = unionDrivers(out, drivers)
	}
	if !usable {
		return nil, firstProblem, nil
	}
	return out, "", nil
}

// nodesPublishing returns the nodes with a node-local device of one of the
// drivers. bounded is false when a matching slice or device is reachable
// through a node selector or from all nodes: those devices can be allocated
// to Pods on nodes the slice does not name, so no node list bounds them.
func nodesPublishing(slices []resourcev1.ResourceSlice, drivers driverSet) (map[string]bool, bool) {
	nodes := map[string]bool{}
	for i := range slices {
		spec := &slices[i].Spec
		if !drivers[spec.Driver] {
			continue
		}
		switch {
		case spec.NodeName != nil && *spec.NodeName != "":
			if len(spec.Devices) > 0 {
				nodes[*spec.NodeName] = true
			}
		case spec.PerDeviceNodeSelection != nil && *spec.PerDeviceNodeSelection:
			for _, d := range spec.Devices {
				if d.NodeName == nil || *d.NodeName == "" {
					return nil, false
				}
				nodes[*d.NodeName] = true
			}
		default:
			return nil, false
		}
	}
	return nodes, true
}

// resourceSliceSpecChanged passes a ResourceSlice's create and delete, and an
// update only when its spec changed, since only the spec decides where a DRA
// member's puller is pinned.
var resourceSliceSpecChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldSlice, okOld := e.ObjectOld.(*resourcev1.ResourceSlice)
		newSlice, okNew := e.ObjectNew.(*resourcev1.ResourceSlice)
		if !okOld || !okNew {
			return true
		}
		return !apiequality.Semantic.DeepEqual(oldSlice.Spec, newSlice.Spec)
	},
	GenericFunc: func(event.GenericEvent) bool { return false },
}
