/*
 * Copyright The Kubernetes Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package sriov

import (
	"errors"
	"fmt"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"sigs.k8s.io/dra-example-driver/internal/profiles"
	"sigs.k8s.io/dra-example-driver/internal/profiles/helpers"
)

// ProfileName is the name used to select this profile via --device-profile.
const ProfileName = "sriov"

// BandwidthCapacitySuffix is appended to the driver name to form the
// PF bandwidth capacity key (e.g. "sriov.example.com/bandwidth").
const BandwidthCapacitySuffix = "bandwidth"

// Profile models an SR-IOV NIC where one PF owns shared bandwidth and
// each VF representation consumes from that shared pool.
type Profile struct {
	nodeName   string
	driverName string
	numVFs     int
}

// NewProfile creates a new SR-IOV profile for the given node.
func NewProfile(nodeName, driverName string, numVFs int) Profile {
	return Profile{
		nodeName:   nodeName,
		driverName: driverName,
		numVFs:     numVFs,
	}
}

// CapacityKey returns the qualified name used for PF bandwidth in
// capacity.requests (e.g. "sriov.example.com/bandwidth").
func (p Profile) CapacityKey() resourceapi.QualifiedName {
	return resourceapi.QualifiedName(p.driverName + "/" + BandwidthCapacitySuffix)
}

// counterSetName is the CounterSet in the node's pool that holds the shared
// PF bandwidth.
const counterSetName = "pf-bandwidth"

// EnumerateDevices publishes one PF shared-counter pool and a set of VF
// representations that consume from it via ValueFrom. The scheduler tracks
// PF bandwidth consumption across all VF allocations and blocks new claims
// once the pool is exhausted.
func (p Profile) EnumerateDevices() (resourceslice.DriverResources, error) {
	seed := p.nodeName
	uuids := helpers.GenerateUUIDs(seed, "sriov", p.numVFs)

	capacityKey := p.CapacityKey()
	pfBandwidth := resource.MustParse("100G")

	defaultBW := resource.MustParse("1G")
	minBW := resource.MustParse("1G")
	maxBW := resource.MustParse("100G")
	stepBW := resource.MustParse("1G")

	sharedCounters := []resourceapi.CounterSet{
		{
			Name: counterSetName,
			Counters: map[string]resourceapi.Counter{
				BandwidthCapacitySuffix: {
					Value: pfBandwidth,
					ConsumptionPolicy: &resourceapi.CapacityRequestPolicy{
						Default: &defaultBW,
						ValidRange: &resourceapi.CapacityRequestPolicyRange{
							Min:  &minBW,
							Max:  &maxBW,
							Step: &stepBW,
						},
					},
				},
			},
		},
	}

	var devices []resourceapi.Device
	for i, uuid := range uuids {
		devices = append(devices, resourceapi.Device{
			Name: fmt.Sprintf("vf-%d", i),
			Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"index": {IntValue: ptr.To(int64(i))},
				"uuid":  {StringValue: ptr.To(uuid)},
				"model": {StringValue: ptr.To("SRIOV-NIC-MODEL")},
				"driverVersion": {
					VersionValue: ptr.To("1.0.0"),
				},
			},
			ConsumesCounters: []resourceapi.DeviceCounterConsumption{
				{
					CounterSet: counterSetName,
					Counters: map[string]resourceapi.CounterRequirement{
						BandwidthCapacitySuffix: {
							ValueFrom: &resourceapi.CounterValueFrom{
								CapacityName: capacityKey,
							},
						},
					},
				},
			},
		})
	}

	return resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			p.nodeName: {
				Slices: []resourceslice.Slice{
					{SharedCounters: sharedCounters},
					{Devices: devices},
				},
			},
		},
	}, nil
}

// SchemeBuilder implements [profiles.ConfigHandler]. The sriov profile does
// not accept opaque configuration.
func (p Profile) SchemeBuilder() runtime.SchemeBuilder {
	return runtime.NewSchemeBuilder()
}

// Validate implements [profiles.ConfigHandler].
func (p Profile) Validate(config runtime.Object) error {
	if config != nil {
		return errors.New("configuration not allowed")
	}
	return nil
}

// ApplyConfig implements [profiles.ConfigHandler]. It injects env vars per
// allocated VF so the demo container can show which VF was allocated and how
// much PF bandwidth was consumed.
func (p Profile) ApplyConfig(config runtime.Object, results []*resourceapi.DeviceRequestAllocationResult) (profiles.PerDeviceCDIContainerEdits, error) {
	if config != nil {
		return nil, errors.New("configuration not allowed")
	}

	edits := make(profiles.PerDeviceCDIContainerEdits, len(results))

	for _, result := range results {
		envID := result.Device[len("vf-"):]
		envs := []string{
			fmt.Sprintf("SRIOV_DEVICE_%s=%s", envID, result.Device),
		}
		// ValueFrom consumption is resolved by the scheduler into
		// ConsumedCounters, not ConsumedCapacity.
		for _, cs := range result.ConsumedCounters {
			if cs.CounterSet != counterSetName {
				continue
			}
			if bw, ok := cs.Counters[BandwidthCapacitySuffix]; ok {
				envs = append(envs, fmt.Sprintf("SRIOV_DEVICE_%s_PF_BANDWIDTH=%s", envID, bw.String()))
			}
		}

		deviceID := helpers.GetCDIDeviceID(result.Device, (*string)(result.ShareID))
		edits[deviceID] = &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{
			Env: envs,
		}}
	}

	return edits, nil
}
