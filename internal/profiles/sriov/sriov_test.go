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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/utils/ptr"
)

func TestCapacityKey(t *testing.T) {
	p := NewProfile("node-1", "sriov.example.com", 2)
	assert.Equal(t, resourceapi.QualifiedName("sriov.example.com/bandwidth"), p.CapacityKey())

	p2 := NewProfile("node-1", "custom-driver.io", 2)
	assert.Equal(t, resourceapi.QualifiedName("custom-driver.io/bandwidth"), p2.CapacityKey())
}

func TestEnumerateDevices_SliceLayout(t *testing.T) {
	p := NewProfile("test-node", "sriov.example.com", 4)
	resources, err := p.EnumerateDevices()
	require.NoError(t, err)

	require.Contains(t, resources.Pools, "test-node")
	pool := resources.Pools["test-node"]

	// Two slices: shared counters + devices
	require.Len(t, pool.Slices, 2)

	counterSlice := pool.Slices[0]
	deviceSlice := pool.Slices[1]

	// Counter slice has one PF counter set, no devices
	require.Len(t, counterSlice.SharedCounters, 1)
	assert.Empty(t, counterSlice.Devices)

	// Device slice has VFs, no counters
	require.Len(t, deviceSlice.Devices, 4)
	assert.Empty(t, deviceSlice.SharedCounters)
}

func TestEnumerateDevices_PFCounterSet(t *testing.T) {
	p := NewProfile("test-node", "sriov.example.com", 2)
	resources, err := p.EnumerateDevices()
	require.NoError(t, err)

	counterSet := resources.Pools["test-node"].Slices[0].SharedCounters[0]
	assert.Equal(t, "pf-bandwidth", counterSet.Name)

	// The counter map key is a plain DNS label, not the qualified CapacityKey.
	require.Contains(t, counterSet.Counters, BandwidthCapacitySuffix)

	counter := counterSet.Counters[BandwidthCapacitySuffix]
	assert.Equal(t, resource.MustParse("100G"), counter.Value)
	require.NotNil(t, counter.ConsumptionPolicy)
	require.NotNil(t, counter.ConsumptionPolicy.Default)
	assert.Equal(t, resource.MustParse("1G"), *counter.ConsumptionPolicy.Default)
	require.NotNil(t, counter.ConsumptionPolicy.ValidRange)
	assert.Equal(t, resource.MustParse("1G"), *counter.ConsumptionPolicy.ValidRange.Min)
	assert.Equal(t, resource.MustParse("100G"), *counter.ConsumptionPolicy.ValidRange.Max)
}

func TestEnumerateDevices_VFDevices(t *testing.T) {
	p := NewProfile("test-node", "sriov.example.com", 3)
	resources, err := p.EnumerateDevices()
	require.NoError(t, err)

	devices := resources.Pools["test-node"].Slices[1].Devices
	require.Len(t, devices, 3)

	capacityKey := p.CapacityKey()

	for i, device := range devices {
		assert.Equal(t, "vf-"+string(rune('0'+i)), device.Name)

		// VFs are exclusively allocated; shared capacity comes from the PF pool
		assert.Nil(t, device.AllowMultipleAllocations)

		// Attributes
		require.NotNil(t, device.Attributes["index"].IntValue)
		assert.Equal(t, int64(i), *device.Attributes["index"].IntValue)
		require.NotNil(t, device.Attributes["uuid"].StringValue)
		require.NotNil(t, device.Attributes["model"].StringValue)
		assert.Equal(t, "SRIOV-NIC-MODEL", *device.Attributes["model"].StringValue)

		// ConsumesCounters with ValueFrom — map key is a DNS label,
		// ValueFrom.CapacityName is the full qualified name.
		require.Len(t, device.ConsumesCounters, 1)
		cc := device.ConsumesCounters[0]
		assert.Equal(t, "pf-bandwidth", cc.CounterSet)
		require.Contains(t, cc.Counters, BandwidthCapacitySuffix)
		counter := cc.Counters[BandwidthCapacitySuffix]
		require.NotNil(t, counter.ValueFrom)
		assert.Equal(t, capacityKey, counter.ValueFrom.CapacityName)
		assert.Nil(t, counter.Value, "static Value must be unset when ValueFrom is set")
	}
}

func TestEnumerateDevices_ConsistentUUIDs(t *testing.T) {
	p1 := NewProfile("test-node", "sriov.example.com", 2)
	p2 := NewProfile("test-node", "sriov.example.com", 2)

	r1, err := p1.EnumerateDevices()
	require.NoError(t, err)
	r2, err := p2.EnumerateDevices()
	require.NoError(t, err)

	for i := range r1.Pools["test-node"].Slices[1].Devices {
		uuid1 := *r1.Pools["test-node"].Slices[1].Devices[i].Attributes["uuid"].StringValue
		uuid2 := *r2.Pools["test-node"].Slices[1].Devices[i].Attributes["uuid"].StringValue
		assert.Equal(t, uuid1, uuid2)
	}
}

func TestValidate_RejectsConfig(t *testing.T) {
	p := NewProfile("test-node", "sriov.example.com", 2)

	assert.NoError(t, p.Validate(nil))
	assert.Error(t, p.Validate(&runtime.Unknown{}))
}

func TestApplyConfig_RejectsConfig(t *testing.T) {
	p := NewProfile("test-node", "sriov.example.com", 2)

	_, err := p.ApplyConfig(&runtime.Unknown{}, nil)
	assert.Error(t, err)
}

func TestApplyConfig_InjectsEnvVars(t *testing.T) {
	p := NewProfile("test-node", "sriov.example.com", 4)

	shareID := types.UID("share-abc")
	results := []*resourceapi.DeviceRequestAllocationResult{
		{
			Device:  "vf-0",
			Driver:  "sriov.example.com",
			Pool:    "test-node",
			ShareID: &shareID,
			ConsumedCounters: []resourceapi.CounterSetConsumption{
				{
					CounterSet: counterSetName,
					Counters: map[string]resource.Quantity{
						BandwidthCapacitySuffix: resource.MustParse("10G"),
					},
				},
			},
		},
	}

	edits, err := p.ApplyConfig(nil, results)
	require.NoError(t, err)
	require.Len(t, edits, 1)

	for _, edit := range edits {
		envs := edit.ContainerEdits.Env
		assert.Contains(t, envs, `SRIOV_DEVICE_0=vf-0`)

		hasBW := false
		for _, env := range envs {
			if len(env) > len("SRIOV_DEVICE_0_PF_BANDWIDTH=") {
				hasBW = true
			}
		}
		assert.True(t, hasBW, "should contain PF bandwidth env var")
	}
}

func TestApplyConfig_ShareAwareCDIKeys(t *testing.T) {
	p := NewProfile("test-node", "sriov.example.com", 4)

	shareA := types.UID("share-a")
	shareB := types.UID("share-b")
	results := []*resourceapi.DeviceRequestAllocationResult{
		{
			Device:  "vf-0",
			ShareID: &shareA,
			ConsumedCounters: []resourceapi.CounterSetConsumption{
				{
					CounterSet: counterSetName,
					Counters: map[string]resource.Quantity{
						BandwidthCapacitySuffix: resource.MustParse("10G"),
					},
				},
			},
		},
		{
			Device:  "vf-0",
			ShareID: &shareB,
			ConsumedCounters: []resourceapi.CounterSetConsumption{
				{
					CounterSet: counterSetName,
					Counters: map[string]resource.Quantity{
						BandwidthCapacitySuffix: resource.MustParse("20G"),
					},
				},
			},
		},
	}

	edits, err := p.ApplyConfig(nil, results)
	require.NoError(t, err)
	assert.Len(t, edits, 2, "two shares of the same VF must produce distinct CDI entries")
}

func TestNewProfile_Fields(t *testing.T) {
	p := NewProfile("node-x", "my-driver", 8)
	assert.Equal(t, "node-x", p.nodeName)
	assert.Equal(t, "my-driver", p.driverName)
	assert.Equal(t, 8, p.numVFs)
}

func TestSchemeBuilder_Empty(t *testing.T) {
	p := NewProfile("node", "drv", 1)
	sb := p.SchemeBuilder()
	// An empty SchemeBuilder adds nothing to the scheme but must not error.
	assert.NoError(t, sb.AddToScheme(runtime.NewScheme()))
}

// Verify the Profile satisfies the profiles.Profile interface at compile time.
var _ interface {
	EnumerateDevices() (resourceslice.DriverResources, error)
} = Profile{}

// Verify CapacityKey is collision-free across different driver names.
func TestCapacityKey_NoCrossCollision(t *testing.T) {
	keys := map[resourceapi.QualifiedName]string{}
	for _, driver := range []string{"sriov.example.com", "other.example.com", "foo.bar.io"} {
		p := NewProfile("node", driver, 1)
		k := p.CapacityKey()
		prev, exists := keys[k]
		assert.False(t, exists, "capacity key %q collides: %s vs %s", k, prev, driver)
		keys[k] = driver
	}

	// All three must be distinct
	assert.Len(t, keys, 3)
	_ = ptr.To(true) // use ptr import
}
