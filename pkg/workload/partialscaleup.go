/*
Copyright The Kubernetes Authors.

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

package workload

import (
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
)

// PartialScaleUpMinCount returns the elastic partial scale-up floor stored for the named PodSet.
func PartialScaleUpMinCount(wl *kueue.Workload, name kueue.PodSetReference) (int32, bool) {
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		if ps.Name == name && ps.PartialScaleUp != nil && ps.PartialScaleUp.MinCount != nil {
			return *ps.PartialScaleUp.MinCount, true
		}
	}
	return 0, false
}

// SetPartialScaleUpMinCounts stores the given elastic partial scale-up floors, by PodSet name.
func SetPartialScaleUpMinCounts(wl *kueue.Workload, floors PodSetsCounts) {
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		if floor, ok := floors[ps.Name]; ok {
			ps.PartialScaleUp = &kueue.PodSetPartialScaleUp{MinCount: new(floor)}
		}
	}
}

// PartialScaleUpFloor returns the count down to which the scheduler may partially admit the PodSet
// of an elastic partial scale-up Workload: its stored floor capped at its count. It returns nil when
// no floor is stored, so the PodSet is admitted with all of its count or not at all.
func PartialScaleUpFloor(wl *kueue.Workload, ps *kueue.PodSet) *int32 {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp) || !IsElasticWorkload(wl) {
		return nil
	}
	floor, ok := PartialScaleUpMinCount(wl, ps.Name)
	if !ok {
		return nil
	}
	return new(min(floor, ps.Count))
}

// HasPartialScaleUpFloor reports whether any PodSet of wl has a PartialScaleUpFloor.
func HasPartialScaleUpFloor(wl *kueue.Workload) bool {
	for i := range wl.Spec.PodSets {
		if PartialScaleUpFloor(wl, &wl.Spec.PodSets[i]) != nil {
			return true
		}
	}
	return false
}
