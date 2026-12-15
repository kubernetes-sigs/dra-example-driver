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

package gpu

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"strings"

	"github.com/google/uuid"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	configapi "sigs.k8s.io/dra-example-driver/api/example.com/resource/gpu/v1alpha1"
	"sigs.k8s.io/dra-example-driver/internal/profiles"
	"sigs.k8s.io/dra-example-driver/internal/profiles/helpers"
)

const (
	ProfileName              = "gpu"
	BindingConditions        = "BindingConditions"
	BindingFailureConditions = "BindingFailureConditions"
)

type Profile struct {
	nodeName                 string
	numGPUs                  int
	partitionsPerGPU         int
	enableDeviceStatus       bool
	bindingConditions        bool
	allowMultipleAllocations bool
	publishPCIeRoot          bool
	pcieRoots                []string
}

func NewProfile(nodeName string, numGPUs int, partitionsPerGPU int, enableDeviceStatus bool, bindingConditions bool, allowMultipleAllocations bool, publishPCIeRoot bool, pcieRoots []string) Profile {
	return Profile{
		nodeName:                 nodeName,
		numGPUs:                  numGPUs,
		partitionsPerGPU:         partitionsPerGPU,
		enableDeviceStatus:       enableDeviceStatus,
		bindingConditions:        bindingConditions,
		allowMultipleAllocations: allowMultipleAllocations,
		publishPCIeRoot:          publishPCIeRoot,
		pcieRoots:                pcieRoots,
	}
}

func (p Profile) EnumerateDevices() (resourceslice.DriverResources, error) {
	var pcieRoots []string
	if p.publishPCIeRoot {
		pcieRoots = helpers.ResolvePCIeRoots(p.pcieRoots)
	}

	seed := p.nodeName
	uuids := generateUUIDs(seed, p.numGPUs)

	memoryPerGPU := resource.MustParse("80Gi")
	computePerGPU := resource.MustParse("100")

	var devices []resourceapi.Device
	var sharedCounters []resourceapi.CounterSet

	var partitionMemory, partitionCompute resource.Quantity
	if p.partitionsPerGPU > 0 {
		memoryPerPartition := memoryPerGPU.Value() / int64(p.partitionsPerGPU)
		if p.allowMultipleAllocations {
			// The memory RequestPolicy uses ValidRange{Min: 1Gi, Step: 1Gi},
			// and the API server rejects a capacity whose value is not
			// min plus a whole number of steps. Round the partition down
			// to a whole number of GiB so that partition counts that do
			// not divide 80Gi evenly (e.g. 3) still publish.
			memoryPerPartition = memoryPerPartition / gibibyte * gibibyte
		}
		partitionMemory = *resource.NewQuantity(memoryPerPartition, resource.BinarySI)
		partitionCompute = *resource.NewQuantity(computePerGPU.Value()/int64(p.partitionsPerGPU), resource.DecimalSI)
		if p.allowMultipleAllocations {
			if err := validatePartitionCapacity(partitionMemory, partitionCompute); err != nil {
				return resourceslice.DriverResources{}, fmt.Errorf("%d partitions per GPU cannot be used with multiple allocations: %w", p.partitionsPerGPU, err)
			}
		}
	}

	for i, uuid := range uuids {
		attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			"index": {
				IntValue: ptr.To(int64(i)),
			},
			"uuid": {
				StringValue: ptr.To(uuid),
			},
			"model": {
				StringValue: ptr.To("LATEST-GPU-MODEL"),
			},
			"driverVersion": {
				VersionValue: ptr.To("1.0.0"),
			},
		}
		for k, v := range helpers.TopologyAttributesForDeviceIndex(i, pcieRoots) {
			attrs[k] = v
		}

		if p.partitionsPerGPU > 0 {
			counterSetName := fmt.Sprintf("gpu-%d-counters", i)
			sharedCounters = append(sharedCounters, resourceapi.CounterSet{
				Name: counterSetName,
				Counters: map[string]resourceapi.Counter{
					"memory": {
						Value: memoryPerGPU,
					},
					"compute": {
						Value: computePerGPU,
					},
				},
			})

			for j := 0; j < p.partitionsPerGPU; j++ {
				partitionAttrs := maps.Clone(attrs)
				partitionAttrs["partition"] = resourceapi.DeviceAttribute{IntValue: ptr.To(int64(j))}
				partitionAttrs["partitionable"] = resourceapi.DeviceAttribute{BoolValue: ptr.To(true)}

				devices = append(devices, resourceapi.Device{
					Name:                     fmt.Sprintf("gpu-%d-partition-%d", i, j),
					Attributes:               partitionAttrs,
					AllowMultipleAllocations: ptr.To(p.allowMultipleAllocations),
					Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
						"memory":  p.memoryCapacity(partitionMemory),
						"compute": p.computeCapacity(partitionCompute),
					},
					ConsumesCounters: []resourceapi.DeviceCounterConsumption{
						{
							CounterSet: counterSetName,
							Counters: map[string]resourceapi.CounterRequirement{
								"memory": {
									Value: ptr.To(partitionMemory),
								},
								"compute": {
									Value: ptr.To(partitionCompute),
								},
							},
						},
					},
				})
			}

			// Full GPU device that consumes all resources from the counter set
			fullAttrs := maps.Clone(attrs)
			fullAttrs["partitionable"] = resourceapi.DeviceAttribute{BoolValue: ptr.To(true)}
			fullAttrs["full"] = resourceapi.DeviceAttribute{BoolValue: ptr.To(true)}

			devices = append(devices, resourceapi.Device{
				Name:                     fmt.Sprintf("gpu-%d-full", i),
				Attributes:               fullAttrs,
				AllowMultipleAllocations: ptr.To(p.allowMultipleAllocations),
				Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
					"memory":  p.memoryCapacity(memoryPerGPU),
					"compute": p.computeCapacity(computePerGPU),
				},
				ConsumesCounters: []resourceapi.DeviceCounterConsumption{
					{
						CounterSet: counterSetName,
						Counters: map[string]resourceapi.CounterRequirement{
							"memory": {
								Value: ptr.To(memoryPerGPU),
							},
							"compute": {
								Value: ptr.To(computePerGPU),
							},
						},
					},
				},
			})
		} else {
			devices = append(devices, resourceapi.Device{
				Name:                     fmt.Sprintf("gpu-%d", i),
				Attributes:               attrs,
				AllowMultipleAllocations: ptr.To(p.allowMultipleAllocations),
				Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
					"memory":  p.memoryCapacity(memoryPerGPU),
					"compute": p.computeCapacity(computePerGPU),
				},
			})
		}
	}

	if p.bindingConditions {
		for i := range devices {
			devices[i].BindingConditions = []string{BindingConditions}
			devices[i].BindingFailureConditions = []string{BindingFailureConditions}
		}
	}

	slices := []resourceslice.Slice{{Devices: devices}}
	if len(sharedCounters) > 0 {
		slices = []resourceslice.Slice{
			{SharedCounters: sharedCounters},
			{Devices: devices},
		}
	}

	resources := resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			p.nodeName: {
				Slices: slices,
			},
		},
	}

	return resources, nil
}

const gibibyte = int64(1) << 30

// validatePartitionCapacity checks that a partition's memory and compute can
// carry the RequestPolicy built by memoryCapacity and computeCapacity. The API
// server requires min + step <= value, so each partition needs at least 2Gi of
// memory and 2 units of compute.
func validatePartitionCapacity(memory, compute resource.Quantity) error {
	if memory.Value() < 2*gibibyte {
		return fmt.Errorf("partition memory %s is less than the 2Gi needed for a 1Gi min and 1Gi step", memory.String())
	}
	if compute.Value() < 2 {
		return fmt.Errorf("partition compute %s is less than the 2 needed for a min and step of 1", compute.String())
	}
	return nil
}

// memoryCapacity builds a DeviceCapacity for a memory quantity.
// When allowMultipleAllocations is enabled it attaches a RequestPolicy with
// ValidRange{Min: 1Gi, Step: 1Gi, Max: value} so consumers can request any
// 1Gi-aligned amount up to the full device memory.
//
// 1Gi is chosen as both the minimum and step for flexibility: when used with a
// PartitionableDevice the number of partitions can be any number.
// partitionMemory must be a whole number of GiB and at least 2Gi (see
// validatePartitionCapacity).
func (p Profile) memoryCapacity(value resource.Quantity) resourceapi.DeviceCapacity {
	dc := resourceapi.DeviceCapacity{Value: value}
	if p.allowMultipleAllocations {
		min := resource.MustParse("1Gi")
		step := resource.MustParse("1Gi")
		defaultVal := value.DeepCopy()
		maxVal := value.DeepCopy()
		dc.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default: &defaultVal,
			ValidRange: &resourceapi.CapacityRequestPolicyRange{
				Min:  &min,
				Step: &step,
				Max:  &maxVal,
			},
		}
	}
	return dc
}

// computeCapacity builds a DeviceCapacity for a compute quantity.
// When allowMultipleAllocations is enabled it attaches a RequestPolicy with
// ValidRange{Min: 1, Step: 1, Max: value} so consumers can request any
// multiple of 1 up to the full device compute capacity.
//
// 1 is chosen as both the minimum and step for flexibility: when used with a
// PartitionableDevice the number of partitions can be any number.
// partitionCompute must be at least 2 (see validatePartitionCapacity).
func (p Profile) computeCapacity(value resource.Quantity) resourceapi.DeviceCapacity {
	dc := resourceapi.DeviceCapacity{Value: value}
	if p.allowMultipleAllocations {
		min := resource.MustParse("1")
		step := resource.MustParse("1")
		defaultVal := value.DeepCopy()
		maxVal := value.DeepCopy()
		dc.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default: &defaultVal,
			ValidRange: &resourceapi.CapacityRequestPolicyRange{
				Min:  &min,
				Step: &step,
				Max:  &maxVal,
			},
		}
	}
	return dc
}

func generateUUIDs(seed string, count int) []string {
	rand := rand.New(rand.NewSource(hash(seed)))

	uuids := make([]string, count)
	for i := 0; i < count; i++ {
		charset := make([]byte, 16)
		rand.Read(charset)
		uuid, _ := uuid.FromBytes(charset)
		uuids[i] = "gpu-" + uuid.String()
	}

	return uuids
}

func hash(s string) int64 {
	h := int64(0)
	for _, c := range s {
		h = 31*h + int64(c)
	}
	return h
}

// SchemeBuilder implements [profiles.ConfigHandler].
func (p Profile) SchemeBuilder() runtime.SchemeBuilder {
	return runtime.NewSchemeBuilder(
		configapi.AddToScheme,
	)
}

// Validate implements [profiles.ConfigHandler].
func (p Profile) Validate(config runtime.Object) error {
	gpuConfig, ok := config.(*configapi.GpuConfig)
	if !ok {
		return fmt.Errorf("expected v1alpha1.GpuConfig but got: %T", config)
	}
	return gpuConfig.Validate()
}

// ApplyConfig implements [profiles.ConfigHandler].
func (p Profile) ApplyConfig(config runtime.Object, results []*resourceapi.DeviceRequestAllocationResult) (profiles.PerDeviceCDIContainerEdits, error) {
	if config == nil {
		config = configapi.DefaultGpuConfig()
	}
	if config, ok := config.(*configapi.GpuConfig); ok {
		return applyGpuConfig(config, results)
	}
	return nil, fmt.Errorf("runtime object is not a recognized configuration")
}

func envVarSafeID(id string) string {
	return strings.ToUpper(strings.ReplaceAll(id, "-", "_"))
}

// envVarID returns the <ID> used in the GPU_DEVICE_<ID>* environment variables
// for an allocation result. Several shares of one device (AllowMultipleAllocations)
// can be visible in the same container, either from one claim with several
// requests or from several claims, so a share's variables carry its ShareID.
// Otherwise the shares would set the same variable names and the container
// would only see the values of whichever share was applied last.
func envVarID(result *resourceapi.DeviceRequestAllocationResult) string {
	// Device names are prefixed with "gpu-" (e.g. "gpu-0", "gpu-0-partition-1", "gpu-0-full").
	id := envVarSafeID(result.Device[4:])
	if result.ShareID != nil {
		id += "_SHARE_" + envVarSafeID(string(*result.ShareID))
	}
	return id
}

// In this example driver there is no actual configuration applied. We simply
// define a set of environment variables to be injected into the containers
// that include a given device. A real driver would likely need to do some sort
// of hardware configuration as well, based on the config passed in.
func applyGpuConfig(config *configapi.GpuConfig, results []*resourceapi.DeviceRequestAllocationResult) (profiles.PerDeviceCDIContainerEdits, error) {
	perDeviceEdits := make(profiles.PerDeviceCDIContainerEdits)

	// Normalize the config to set any implied defaults.
	if err := config.Normalize(); err != nil {
		return nil, fmt.Errorf("error normalizing GPU config: %w", err)
	}

	// Validate the config to ensure its integrity.
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("error validating GPU config: %w", err)
	}

	for _, result := range results {
		envID := envVarID(result)
		envs := []string{
			fmt.Sprintf("GPU_DEVICE_%s=%s", envID, result.Device),
		}

		if config.Sharing != nil {
			envs = append(envs, fmt.Sprintf("GPU_DEVICE_%s_SHARING_STRATEGY=%s", envID, config.Sharing.Strategy))
		}

		switch {
		case config.Sharing.IsTimeSlicing():
			tsconfig, err := config.Sharing.GetTimeSlicingConfig()
			if err != nil {
				return nil, fmt.Errorf("unable to get time slicing config for device %v: %w", result.Device, err)
			}
			envs = append(envs, fmt.Sprintf("GPU_DEVICE_%s_TIMESLICE_INTERVAL=%v", envID, tsconfig.Interval))
		case config.Sharing.IsSpacePartitioning():
			spconfig, err := config.Sharing.GetSpacePartitioningConfig()
			if err != nil {
				return nil, fmt.Errorf("unable to get space partitioning config for device %v: %w", result.Device, err)
			}
			envs = append(envs, fmt.Sprintf("GPU_DEVICE_%s_PARTITION_COUNT=%v", envID, spconfig.PartitionCount))
		}

		if memory, ok := result.ConsumedCapacity["memory"]; ok {
			envs = append(envs, fmt.Sprintf("GPU_DEVICE_%s_MEMORY=%s", envID, memory.String()))
		}
		if compute, ok := result.ConsumedCapacity["compute"]; ok {
			envs = append(envs, fmt.Sprintf("GPU_DEVICE_%s_COMPUTE=%s", envID, compute.String()))
		}

		edits := &cdispec.ContainerEdits{
			Env: envs,
		}

		// Key edits by the share-aware device ID so that multiple allocations
		// of the same device (AllowMultipleAllocations) each get their own edits.
		deviceID := helpers.GetCDIDeviceID(result.Device, (*string)(result.ShareID))
		perDeviceEdits[deviceID] = &cdiapi.ContainerEdits{ContainerEdits: edits}
	}

	return perDeviceEdits, nil
}

// BuildDeviceStatus implements [profiles.DeviceStatusBuilder]. It returns an
// [resourceapi.AllocatedDeviceStatus] populated with a subset of the device's
// attributes (uuid, model, driverVersion) to publish into
// ResourceClaim.status.devices[].data.
func (p Profile) BuildDeviceStatus(allocatable map[string]resourceapi.Device, result *resourceapi.DeviceRequestAllocationResult) *resourceapi.AllocatedDeviceStatus {
	if !p.enableDeviceStatus {
		return nil
	}
	ctx := context.Background()
	logger := klog.FromContext(ctx).WithValues("device", result.Device)

	deviceInfo := make(map[string]resourceapi.DeviceAttribute)
	if d, ok := allocatable[result.Device]; ok {
		for _, name := range []resourceapi.QualifiedName{"uuid", "model", "driverVersion"} {
			if v, ok := d.Attributes[name]; ok {
				deviceInfo[string(name)] = v
			}
		}
	}

	jsonBytes, err := json.Marshal(deviceInfo)
	if err != nil {
		logger.Error(err, "Failed to marshal device data")
		jsonBytes = []byte("{}")
	}

	// Data records per-allocation metadata used for monitoring and debugging:
	//   - Pod->GPU mapping: makes it easier to see which GPU a given pod is
	//     using, which is not readily available elsewhere.
	//   - Device attributes (e.g. UUID, model, driverVersion): remain available
	//     even if the device is later removed from a ResourceSlice (for
	//     example, because it becomes unhealthy), so past allocations can
	//     still be correlated with later health or scheduling issues.
	return &resourceapi.AllocatedDeviceStatus{
		Device:  result.Device,
		Driver:  result.Driver,
		Pool:    result.Pool,
		ShareID: (*string)(result.ShareID),
		Data:    &runtime.RawExtension{Raw: jsonBytes},
	}
}
