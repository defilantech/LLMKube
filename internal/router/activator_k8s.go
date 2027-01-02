/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package router

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// routerFieldOwner names the router's replica writes in the member's
// managedFields, so the ModelPool can tell its activations from a scale-up by
// anything else (#2302).
var routerFieldOwner = client.FieldOwner(inferencev1alpha1.RouterProxyFieldManager)

// kubeMemberController is the production MemberController: it drives ModelPool
// swaps through the Kubernetes API. It scales a member InferenceService to one
// replica (the activation commit the ModelPoolReconciler acts on) and polls the
// member status and its Service's EndpointSlices until it is Serving.
//
// This is the one place the router-proxy talks to the API server. It is only
// constructed when activation is enabled (--enable-activation), so a router
// with no pooled backends keeps the proxy free of API access.
type kubeMemberController struct {
	client       client.Client
	pollInterval time.Duration
	logger       *slog.Logger

	// poolGetDenied holds the "namespace/pool" keys whose missing ModelPool
	// permission was already logged, so it is logged once.
	poolGetDenied sync.Map

	// sliceListDenied holds the "namespace/service" keys whose missing
	// EndpointSlice permission was already logged, so it is logged once.
	sliceListDenied sync.Map
}

// NewKubeMemberController builds a MemberController backed by cl. pollInterval
// controls how often WaitReady re-reads member status; zero uses a sane default.
func NewKubeMemberController(cl client.Client, pollInterval time.Duration) MemberController {
	if pollInterval <= 0 {
		pollInterval = time.Second
	}
	return &kubeMemberController{client: cl, pollInterval: pollInterval, logger: slog.Default()}
}

func (k *kubeMemberController) Activate(ctx context.Context, namespace, isvc string) error {
	return k.scaleMember(ctx, namespace, isvc, 1, "scale up", func(replicas *int32) bool {
		return replicas != nil && *replicas >= 1
	})
}

func (k *kubeMemberController) Deactivate(ctx context.Context, namespace, isvc string) error {
	return k.scaleMember(ctx, namespace, isvc, 0, "scale down", func(replicas *int32) bool {
		return replicas != nil && *replicas == 0
	})
}

// scaleMember sets the member's spec.replicas to replicas unless settled says
// its current value needs no write. This router is not the member's only
// writer: the ModelPool controller, a user, another router fronting the pool,
// or this router's other Pod during a rollout can write it between the read and
// the patch. The patch carries the resourceVersion that was read, so such a
// write conflicts, and the member is read and settled asked again instead of
// the newer state being overwritten (#1477). The retries are few and short: a
// deactivate runs under the activator's lock.
func (k *kubeMemberController) scaleMember(ctx context.Context, namespace, isvc string, replicas int32,
	verb string, settled func(*int32) bool) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := &inferencev1alpha1.InferenceService{}
		if err := k.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: isvc}, cur); err != nil {
			return fmt.Errorf("get member %s/%s: %w", namespace, isvc, err)
		}
		if settled(cur.Spec.Replicas) {
			return nil
		}
		patched := cur.DeepCopy()
		patched.Spec.Replicas = ptr.To(replicas)
		patch := client.MergeFromWithOptions(cur, client.MergeFromWithOptimisticLock{})
		if err := k.client.Patch(ctx, patched, patch, routerFieldOwner); err != nil {
			return fmt.Errorf("%s member %s/%s: %w", verb, namespace, isvc, err)
		}
		return nil
	})
}

// ActiveMember reports the force only while the pool acts on it. The pool
// selects no owner while a member reference is invalid or a member is
// Metal-backed, and ignores a name that is not a member; the router then keeps
// serving as if nothing were forced.
//
// A proxy denied the read, such as one pinned newer than the operator that
// renders its Role, treats the pool as not forced, as before it read the field.
func (k *kubeMemberController) ActiveMember(ctx context.Context, namespace, pool string) (string, error) {
	cur := &inferencev1alpha1.ModelPool{}
	if err := k.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: pool}, cur); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			return "", nil
		case apierrors.IsForbidden(err):
			if _, logged := k.poolGetDenied.LoadOrStore(namespace+"/"+pool, struct{}{}); !logged {
				k.logger.Warn("router cannot read its ModelPool; spec.activeMember is not honored for requests to other members",
					"verb", "get", "group", inferencev1alpha1.GroupVersion.Group, "resource", "modelpools",
					"namespace", namespace, "pool", pool, "error", err)
			}
			return "", nil
		}
		return "", fmt.Errorf("get ModelPool %s/%s: %w", namespace, pool, err)
	}
	if meta.IsStatusConditionFalse(cur.Status.Conditions, inferencev1alpha1.ConditionModelPoolMembersValid) ||
		meta.IsStatusConditionFalse(cur.Status.Conditions, inferencev1alpha1.ConditionModelPoolMetalSupported) {
		return "", nil
	}
	for _, m := range cur.Spec.Members {
		if m.InferenceServiceRef.Name == cur.Spec.ActiveMember {
			return cur.Spec.ActiveMember, nil
		}
	}
	return "", nil
}

func (k *kubeMemberController) WaitReady(ctx context.Context, namespace, isvc, service string) error {
	ticker := time.NewTicker(k.pollInterval)
	defer ticker.Stop()
	for {
		serving, err := k.Serving(ctx, namespace, isvc, service)
		if err != nil {
			return err
		}
		if serving {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Serving requires a ready endpoint on top of the Ready phase. The phase turns
// Ready with the pod, but the Service routes to the pod only once the
// EndpointSlice controller lists it, which it may batch; a request dispatched
// in that gap is refused or dropped by the Service (#2647). The slices read are
// those of the Service the router dials. For a Metal member in relay mode that
// Service selects the relay pods, so a ready endpoint says the relay is up,
// not the engine on the Mac.
//
// A proxy denied the list, such as one pinned newer than the operator that
// renders its Role, goes by the phase alone, as before the slice check, so it
// still serves a Ready member instead of failing every swap to it.
func (k *kubeMemberController) Serving(ctx context.Context, namespace, isvc, service string) (bool, error) {
	cur := &inferencev1alpha1.InferenceService{}
	if err := k.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: isvc}, cur); err != nil {
		return false, fmt.Errorf("get member %s/%s: %w", namespace, isvc, err)
	}
	if cur.Status.Phase != modelReadyPhase {
		return false, nil
	}
	list := &discoveryv1.EndpointSliceList{}
	if err := k.client.List(ctx, list, client.InNamespace(namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: service}); err != nil {
		if apierrors.IsForbidden(err) {
			if _, logged := k.sliceListDenied.LoadOrStore(namespace+"/"+service, struct{}{}); !logged {
				k.logger.Warn("router cannot list EndpointSlices; treating a Ready model pool member as Serving without checking that its Service routes to it",
					"verb", "list", "group", discoveryv1.GroupName, "resource", "endpointslices",
					"namespace", namespace, "service", service, "member", isvc, "error", err)
			}
			return true, nil
		}
		return false, fmt.Errorf("list EndpointSlices of member %s/%s: %w", namespace, isvc, err)
	}
	ptrs := make([]*discoveryv1.EndpointSlice, 0, len(list.Items))
	for i := range list.Items {
		ptrs = append(ptrs, &list.Items[i])
	}
	return len(ReadyEndpoints(ptrs, 0)) > 0, nil
}
