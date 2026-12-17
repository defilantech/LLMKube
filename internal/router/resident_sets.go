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

package router

import "slices"

// ResidentSetKeep returns the residents that may stay resident beside target
// under a ModelPool's spec.residentSets (#2669), in the order of residents. A
// name in sets and residents is a slot unit: a member without a group, or a
// member group. Every resident it does not return is unloaded before target
// starts, and none is kept when no set names target, as in a pool without
// sets.
//
// When more than one set names target, it picks the set that unloads no busy
// unit, then the set that unloads the fewest members (size counts a unit's
// members), then the first such set in sets. busy is called only when the
// sets differ in what they unload, at most once per unit.
//
// The ModelPool controller decides what it drains with this function and the
// router-proxy decides which residents a swap must wait to go idle with it, so
// the two cannot disagree about which set a swap keeps while they agree on
// which residents are busy.
func ResidentSetKeep(sets [][]string, target string, residents []string,
	size func(unit string) int, busy func(unit string) bool) []string {
	type candidate struct{ keep, unload []string }
	var candidates []candidate
	for _, set := range sets {
		if !slices.Contains(set, target) {
			continue
		}
		var c candidate
		for _, unit := range residents {
			switch {
			case unit == target:
			case slices.Contains(set, unit):
				c.keep = append(c.keep, unit)
			default:
				c.unload = append(c.unload, unit)
			}
		}
		candidates = append(candidates, c)
	}
	if len(candidates) == 0 {
		return nil
	}

	differ := false
	for _, c := range candidates[1:] {
		if !slices.Equal(c.unload, candidates[0].unload) {
			differ = true
			break
		}
	}
	if !differ {
		return candidates[0].keep
	}

	verdicts := map[string]bool{}
	isBusy := func(unit string) bool {
		v, ok := verdicts[unit]
		if !ok {
			v = busy != nil && busy(unit)
			verdicts[unit] = v
		}
		return v
	}
	score := func(c candidate) (bool, int) {
		anyBusy, members := false, 0
		for _, unit := range c.unload {
			if isBusy(unit) {
				anyBusy = true
			}
			if size != nil {
				members += size(unit)
			} else {
				members++
			}
		}
		return anyBusy, members
	}
	best := 0
	bestBusy, bestMembers := score(candidates[0])
	for i, c := range candidates[1:] {
		b, m := score(c)
		if (bestBusy && !b) || (b == bestBusy && m < bestMembers) {
			best, bestBusy, bestMembers = i+1, b, m
		}
	}
	return candidates[best].keep
}

// residentSetHolds reports whether one of sets names every unit in units.
func residentSetHolds(sets [][]string, units []string) bool {
	for _, set := range sets {
		all := true
		for _, unit := range units {
			if !slices.Contains(set, unit) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}
