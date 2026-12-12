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
	"sort"
	"time"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// A slot unit is what owns a ModelPool's slot: a member group (#2661), whose
// members are made resident together and swapped out together, or a member
// with no group, alone. A group name never equals a member name (a pool where
// one does is invalid, see groupNameConflicts), so one string names a unit.
// Status records a lone member in residentMember/pendingMember and a group in
// residentGroup/pendingGroup, so a reader that takes residentMember for an
// InferenceService name is never handed a group.

// unitOf returns the unit member belongs to: its group, or the member itself.
// A name that is not a member (a group name, or spec.default naming a group)
// is returned unchanged.
func unitOf(pool *inferencev1alpha1.ModelPool, member string) string {
	for _, m := range pool.Spec.Members {
		if m.InferenceServiceRef.Name == member && m.Group != "" {
			return m.Group
		}
	}
	return member
}

// isGroup reports whether name is one of the pool's member groups.
func isGroup(pool *inferencev1alpha1.ModelPool, name string) bool {
	if name == "" {
		return false
	}
	for _, m := range pool.Spec.Members {
		if m.Group == name {
			return true
		}
	}
	return false
}

// unitMembers returns unit's members in declaration order: every member of a
// group, or the lone member itself.
func unitMembers(pool *inferencev1alpha1.ModelPool, unit string) []string {
	if !isGroup(pool, unit) {
		return []string{unit}
	}
	var names []string
	for _, m := range pool.Spec.Members {
		if m.Group == unit {
			names = append(names, m.InferenceServiceRef.Name)
		}
	}
	return names
}

// slotUnits returns the pool's units in declaration order, a group at the
// place of its first member.
func slotUnits(pool *inferencev1alpha1.ModelPool) []string {
	seen := map[string]bool{}
	var units []string
	for _, m := range pool.Spec.Members {
		unit := unitOf(pool, m.InferenceServiceRef.Name)
		if !seen[unit] {
			seen[unit] = true
			units = append(units, unit)
		}
	}
	return units
}

// defaultUnit is the unit spec.default names: a group, or the unit of the
// member it names.
func defaultUnit(pool *inferencev1alpha1.ModelPool) string {
	if pool.Spec.Default == "" {
		return ""
	}
	return unitOf(pool, pool.Spec.Default)
}

// residentUnit and pendingUnit read the unit status records, whichever of
// the member and group fields holds it.
func residentUnit(pool *inferencev1alpha1.ModelPool) string {
	if pool.Status.ResidentGroup != "" {
		return pool.Status.ResidentGroup
	}
	return pool.Status.ResidentMember
}

func pendingUnit(pool *inferencev1alpha1.ModelPool) string {
	if pool.Status.PendingGroup != "" {
		return pool.Status.PendingGroup
	}
	return pool.Status.PendingMember
}

// setResidentUnit and setPendingUnit record unit in the group field when it
// is a group and in the member field otherwise, clearing the other, so the
// two never name different owners.
func setResidentUnit(pool *inferencev1alpha1.ModelPool, unit string) {
	pool.Status.ResidentMember, pool.Status.ResidentGroup = splitUnit(pool, unit)
}

func setPendingUnit(pool *inferencev1alpha1.ModelPool, unit string) {
	pool.Status.PendingMember, pool.Status.PendingGroup = splitUnit(pool, unit)
}

func splitUnit(pool *inferencev1alpha1.ModelPool, unit string) (member, group string) {
	if isGroup(pool, unit) {
		return "", unit
	}
	return unit, ""
}

// unitResolves reports whether unit still belongs to the pool and at least
// one of its members resolves, so there is something to drain or scale.
func unitResolves(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, unit string) bool {
	if unit == "" {
		return false
	}
	for _, name := range unitMembers(pool, unit) {
		if _, ok := members[name]; ok {
			return true
		}
	}
	return false
}

// unitReady reports whether every member of unit resolves and is serving. A
// group is not resident until all of it is.
func unitReady(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, unit string) bool {
	if unit == "" {
		return false
	}
	for _, name := range unitMembers(pool, unit) {
		if !memberReady(members[name]) {
			return false
		}
	}
	return true
}

// unitScaledUp reports whether any member of unit is scaled up: an activation
// of one member of a group asks for the whole group.
func unitScaledUp(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, unit string) bool {
	for _, name := range unitMembers(pool, unit) {
		if isvc, ok := members[name]; ok && replicasOf(isvc) >= 1 {
			return true
		}
	}
	return false
}

// unitReactivated reports whether a member of unit that the pool drained has
// been scaled up again since (#1942).
func unitReactivated(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, unit string) bool {
	for _, name := range unitMembers(pool, unit) {
		if isvc, ok := members[name]; ok && replicasOf(isvc) >= 1 && drainedByPool(isvc) {
			return true
		}
	}
	return false
}

// unitDrained reports whether the pool drained any member of unit.
func unitDrained(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, unit string) bool {
	for _, name := range unitMembers(pool, unit) {
		if drainedByPool(members[name]) {
			return true
		}
	}
	return false
}

// unitReleased reports whether the pool already drained every resolved member
// of unit to zero replicas, so the unit holds no part of the slot.
func unitReleased(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, unit string) bool {
	found := false
	for _, name := range unitMembers(pool, unit) {
		isvc, ok := members[name]
		if !ok {
			continue
		}
		found = true
		if !drainedByPool(isvc) || replicasOf(isvc) != 0 {
			return false
		}
	}
	return found
}

// unitRouterWrite returns the latest router scale-up among unit's members,
// and whether there is one.
func unitRouterWrite(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, unit string) (time.Time, bool) {
	var latest time.Time
	found := false
	for _, name := range unitMembers(pool, unit) {
		at, ok := routerWrite(members[name])
		if ok && (!found || at.After(latest)) {
			latest, found = at, true
		}
	}
	return latest, found
}

// groupNameConflicts returns the group names that equal a member name. Status
// and spec.default name a unit by one string, so such a pool cannot tell the
// group from the member and is invalid.
func groupNameConflicts(pool *inferencev1alpha1.ModelPool) []string {
	names := map[string]bool{}
	for _, m := range pool.Spec.Members {
		names[m.InferenceServiceRef.Name] = true
	}
	seen := map[string]bool{}
	var conflicts []string
	for _, m := range pool.Spec.Members {
		if m.Group != "" && names[m.Group] && !seen[m.Group] {
			seen[m.Group] = true
			conflicts = append(conflicts, m.Group)
		}
	}
	sort.Strings(conflicts)
	return conflicts
}
