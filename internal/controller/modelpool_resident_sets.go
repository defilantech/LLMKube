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
	"slices"
	"sort"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

// Resident sets (#2669) let several units (see modelpool_groups.go) hold the
// slot at once. The unit a request or the pool's own policy picks is still
// the one owner that resolveSlotOwner returns and status records in
// residentMember/residentGroup; the residents a set lets stay beside it are
// kept, recorded in status.coResident, and left alone by the drain.

// residentSetNames returns spec.residentSets as lists of unit names.
func residentSetNames(pool *inferencev1alpha1.ModelPool) [][]string {
	sets := make([][]string, 0, len(pool.Spec.ResidentSets))
	for _, s := range pool.Spec.ResidentSets {
		sets = append(sets, s.Names)
	}
	return sets
}

// invalidResidentSetNames returns the names in spec.residentSets that are not
// a unit: not a member, or a member that belongs to a group. A group is only
// resident as a whole, so a set naming one of its members could not say
// whether the rest of the group may stay.
func invalidResidentSetNames(pool *inferencev1alpha1.ModelPool) []string {
	units := map[string]bool{}
	for _, unit := range slotUnits(pool) {
		units[unit] = true
	}
	seen := map[string]bool{}
	var invalid []string
	for _, s := range pool.Spec.ResidentSets {
		for _, name := range s.Names {
			if !units[name] && !seen[name] {
				seen[name] = true
				invalid = append(invalid, name)
			}
		}
	}
	sort.Strings(invalid)
	return invalid
}

// recordedResidents returns the units status records as resident: the owner
// in residentMember/residentGroup and those in coResident.
func recordedResidents(pool *inferencev1alpha1.ModelPool) map[string]bool {
	recorded := map[string]bool{}
	if unit := residentUnit(pool); unit != "" {
		recorded[unit] = true
	}
	for _, unit := range pool.Status.CoResident {
		recorded[unit] = true
	}
	return recorded
}

// liveResidents returns the recorded residents other than exclude that still
// hold the slot, in declaration order. A unit the pool drained holds no part
// of it, even when something scaled it back up since: that is a fresh
// activation, which resolveSlotOwner weighs, not a resident to keep. Leaving
// drained units out also keeps the choice of a set stable across the passes
// of one swap: once the units a set unloads are drained, the units left all
// share that set with the owner, so no set unloads fewer.
func liveResidents(
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	exclude string,
) []string {
	recorded := recordedResidents(pool)
	var live []string
	for _, unit := range slotUnits(pool) {
		if unit == exclude || !recorded[unit] {
			continue
		}
		if !unitScaledUp(pool, members, unit) || unitDrained(pool, members, unit) {
			continue
		}
		live = append(live, unit)
	}
	return live
}

// residentSetKeep returns the live residents that spec.residentSets lets stay
// beside unit, nil when the pool has no sets or unit is empty. The router
// makes the same choice with the same function to decide which residents a
// swap waits for.
func (r *ModelPoolReconciler) residentSetKeep(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	unit string,
) []string {
	if unit == "" || len(pool.Spec.ResidentSets) == 0 {
		return nil
	}
	residents := liveResidents(pool, members, unit)
	if len(residents) == 0 {
		return nil
	}
	return router.ResidentSetKeep(residentSetNames(pool), unit, residents,
		func(u string) int { return len(unitMembers(pool, u)) },
		func(u string) bool { return r.unitBusy(ctx, pool, members, u) })
}

// keptResidents returns the residents that stay beside owner on this pass.
// spec.activeMember pins one unit, so while it resolves nothing else stays.
func (r *ModelPoolReconciler) keptResidents(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	owner string,
) []string {
	if active := pool.Spec.ActiveMember; active != "" {
		if _, ok := members[active]; ok {
			return nil
		}
	}
	return r.residentSetKeep(ctx, pool, members, owner)
}

// unitBusy reports whether a member of unit is serving a request, or may be:
// it asks the same idle verdict as the drain, so a set is preferred for not
// unloading a unit exactly when the drain would defer on it. A member that does
// not report Ready serves nothing and is not probed.
func (r *ModelPoolReconciler) unitBusy(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	unit string,
) bool {
	for _, name := range unitMembers(pool, unit) {
		isvc, ok := members[name]
		if !ok || !memberReady(isvc) {
			continue
		}
		pods, err := r.memberPods(ctx, isvc)
		if err != nil || r.memberIdleVerdict(ctx, isvc, pods) != idleVerdictIdle {
			return true
		}
	}
	return false
}

// coResidentStatus returns the kept units status reports in coResident: all
// of keep except the unit it records as the owner.
func coResidentStatus(keep []string, recordedOwner string) []string {
	var co []string
	for _, unit := range keep {
		if unit != recordedOwner && !slices.Contains(co, unit) {
			co = append(co, unit)
		}
	}
	return co
}
