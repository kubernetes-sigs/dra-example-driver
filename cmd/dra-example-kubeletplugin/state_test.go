/*
 * Copyright 2025 The Kubernetes Authors.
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

package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	oci "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiparser "tags.cncf.io/container-device-interface/pkg/parser"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"sigs.k8s.io/dra-example-driver/internal/profiles/cpu"
	"sigs.k8s.io/dra-example-driver/internal/profiles/gpu"
)

var (
	testShareId = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
)

func TestPreparedDevicesGetDevices(t *testing.T) {
	tests := map[string]struct {
		preparedDevices PreparedDevices
		expected        []*drapbv1.Device
	}{
		"nil PreparedDevices": {
			preparedDevices: nil,
			expected:        nil,
		},
		"several PreparedDevices": {
			preparedDevices: PreparedDevices{
				{Device: drapbv1.Device{DeviceName: "dev1"}},
				{Device: drapbv1.Device{DeviceName: "dev2"}},
				{Device: drapbv1.Device{DeviceName: "dev3"}},
			},
			expected: []*drapbv1.Device{
				{DeviceName: "dev1"},
				{DeviceName: "dev2"},
				{DeviceName: "dev3"},
			},
		},
		"preparedDevice with shareId": {
			preparedDevices: PreparedDevices{
				{Device: drapbv1.Device{DeviceName: "dev1", ShareId: &testShareId}},
				{Device: drapbv1.Device{DeviceName: "dev2", ShareId: &testShareId}},
			},
			expected: []*drapbv1.Device{
				{DeviceName: "dev1", ShareId: &testShareId},
				{DeviceName: "dev2", ShareId: &testShareId},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			devices := test.preparedDevices.GetDevices()
			assert.Equal(t, test.expected, devices)
		})
	}
}

// TestComputeDeviceConfigShareID verifies that the ShareID the scheduler
// assigns to each allocation result is carried through to the prepared device,
// which the kubelet plugin then forwards to the kubelet. This guards the
// consumable-capacity sharing path: two allocations of the same device must
// keep their distinct ShareIDs.
func TestComputeDeviceConfigShareID(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	flags := &Flags{
		cdiRoot:         t.TempDir(),
		driverName:      driverName,
		profile:         "cpu",
		nodeName:        nodeName,
		cpuNUMANodes:    1,
		cpusPerNUMANode: 4,
	}
	state, err := NewDeviceState(&Config{
		flags:   flags,
		profile: cpu.NewProfile(nodeName, driverName, flags.cpuNUMANodes, flags.cpusPerNUMANode),
	})
	require.NoError(t, err)

	result := func(request string, shareID *types.UID) resourceapi.DeviceRequestAllocationResult {
		return resourceapi.DeviceRequestAllocationResult{
			Request: request,
			Driver:  driverName,
			Pool:    nodeName,
			Device:  "numa-0",
			ShareID: shareID,
		}
	}

	tests := map[string]struct {
		results          []resourceapi.DeviceRequestAllocationResult
		expectedShareIDs []*types.UID
		// expectedCDISuffixes are CDI device-ID suffixes that must each appear
		// on some prepared device, proving the ShareID is woven into the CDI
		// device name so shares of one device stay distinct.
		expectedCDISuffixes []string
	}{
		"no ShareID": {
			results:             []resourceapi.DeviceRequestAllocationResult{result("cpus", nil)},
			expectedShareIDs:    []*types.UID{nil},
			expectedCDISuffixes: []string{"claim-uid-numa-0"},
		},
		"distinct ShareIDs sharing one device": {
			results: []resourceapi.DeviceRequestAllocationResult{
				result("cpus-0", ptr.To(types.UID("share-0"))),
				result("cpus-1", ptr.To(types.UID("share-1"))),
			},
			expectedShareIDs:    []*types.UID{ptr.To(types.UID("share-0")), ptr.To(types.UID("share-1"))},
			expectedCDISuffixes: []string{"claim-uid-numa-0-share-0", "claim-uid-numa-0-share-1"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{UID: "claim-uid"},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{Results: test.results},
					},
				},
			}

			prepared, err := state.computeDeviceConfig(claim)
			require.NoError(t, err)
			require.Len(t, prepared, len(test.expectedShareIDs))

			var shareIDs []*types.UID
			var cdiDeviceIDs []string
			for _, device := range prepared {
				shareIDs = append(shareIDs, device.ShareID)
				cdiDeviceIDs = append(cdiDeviceIDs, device.CdiDeviceIds...)
			}
			assert.ElementsMatch(t, test.expectedShareIDs, shareIDs)

			for _, suffix := range test.expectedCDISuffixes {
				matched := slices.ContainsFunc(cdiDeviceIDs, func(id string) bool {
					return strings.HasSuffix(id, suffix)
				})
				assert.True(t, matched, "expected a CDI device ID ending with %q in %v", suffix, cdiDeviceIDs)
			}
		})
	}
}

// TestComputeDeviceConfigSharedDeviceContainerEdits verifies that when one
// device is allocated multiple times in a claim (consumable capacity), each
// share keeps its own container edits keyed by the share-aware device id rather
// than collapsing onto a single entry for the bare device name.
func TestComputeDeviceConfigSharedDeviceContainerEdits(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	flags := &Flags{
		cdiRoot:         t.TempDir(),
		driverName:      driverName,
		profile:         "cpu",
		nodeName:        nodeName,
		cpuNUMANodes:    1,
		cpusPerNUMANode: 4,
	}
	state, err := NewDeviceState(&Config{
		flags:   flags,
		profile: cpu.NewProfile(nodeName, driverName, flags.cpuNUMANodes, flags.cpusPerNUMANode),
	})
	require.NoError(t, err)

	capacityKey := resourceapi.QualifiedName(driverName + "/cpu")
	result := func(request string, shareID types.UID, consumed string) resourceapi.DeviceRequestAllocationResult {
		return resourceapi.DeviceRequestAllocationResult{
			Request: request,
			Driver:  driverName,
			Pool:    nodeName,
			Device:  "numa-0",
			ShareID: ptr.To(shareID),
			ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
				capacityKey: resource.MustParse(consumed),
			},
		}
	}

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "claim-uid"},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
					result("cpu0", "share-0", "1"),
					result("cpu1", "share-1", "3"),
				}},
			},
		},
	}

	prepared, err := state.computeDeviceConfig(claim)
	require.NoError(t, err)
	require.Len(t, prepared, 2)

	consumedByShare := map[types.UID]string{}
	for _, device := range prepared {
		require.NotNil(t, device.ShareID)
		require.NotNil(t, device.ContainerEdits)
		require.NotNil(t, device.ContainerEdits.ContainerEdits)
		prefix := "CPU_DEVICE_0_SHARE_" + strings.ToUpper(strings.ReplaceAll(string(*device.ShareID), "-", "_")) + "_CONSUMED_CPU="
		for _, env := range device.ContainerEdits.Env {
			if consumed, ok := strings.CutPrefix(env, prefix); ok {
				consumedByShare[*device.ShareID] = consumed
			}
		}
	}
	assert.Equal(t, "1", consumedByShare["share-0"], "share-0 should keep its own consumed CPU edit")
	assert.Equal(t, "3", consumedByShare["share-1"], "share-1 should keep its own consumed CPU edit")
}

// TestPrepareSharedCPUSharesKeepDistinctEnvInContainer prepares one claim
// whose two requests were both allocated a share of numa-0, injects the
// resulting CDI devices into an OCI spec the way a container runtime does,
// and checks that the container still sees the consumed CPU of each share.
func TestPrepareSharedCPUSharesKeepDistinctEnvInContainer(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)
	root := t.TempDir()
	flags := &Flags{
		cdiRoot:                     root,
		driverName:                  driverName,
		profile:                     "cpu",
		nodeName:                    nodeName,
		cpuNUMANodes:                1,
		cpusPerNUMANode:             4,
		kubeletPluginsDirectoryPath: root,
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, driverName), 0750))
	state, err := NewDeviceState(&Config{
		flags:   flags,
		profile: cpu.NewProfile(nodeName, driverName, flags.cpuNUMANodes, flags.cpusPerNUMANode),
	})
	require.NoError(t, err)

	capacityKey := resourceapi.QualifiedName(driverName + "/cpu")
	share := func(request string, shareID types.UID, consumed string) resourceapi.DeviceRequestAllocationResult {
		return resourceapi.DeviceRequestAllocationResult{
			Request: request,
			Driver:  driverName,
			Pool:    nodeName,
			Device:  "numa-0",
			ShareID: ptr.To(shareID),
			ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
				capacityKey: resource.MustParse(consumed),
			},
		}
	}
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "claim-uid", Name: "claim", Namespace: "default"},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
					share("cpu0", "11111111-1111-1111-1111-111111111111", "1"),
					share("cpu1", "22222222-2222-2222-2222-222222222222", "3"),
				}},
			},
		},
	}

	prepared, err := state.Prepare(t.Context(), claim)
	require.NoError(t, err)
	require.Len(t, prepared, 2)

	var cdiDeviceIDs []string
	for _, device := range prepared {
		cdiDeviceIDs = append(cdiDeviceIDs, device.CdiDeviceIds...)
	}
	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(root), cdiapi.WithAutoRefresh(false))
	require.NoError(t, err)
	ociSpec := &oci.Spec{Process: &oci.Process{}}
	_, err = cache.InjectDevices(ociSpec, cdiDeviceIDs...)
	require.NoError(t, err)

	env := ociSpec.Process.Env
	assert.Contains(t, env, "CPU_DEVICE_0_SHARE_11111111_1111_1111_1111_111111111111=numa-0")
	assert.Contains(t, env, "CPU_DEVICE_0_SHARE_11111111_1111_1111_1111_111111111111_CONSUMED_CPU=1")
	assert.Contains(t, env, "CPU_DEVICE_0_SHARE_22222222_2222_2222_2222_222222222222=numa-0")
	assert.Contains(t, env, "CPU_DEVICE_0_SHARE_22222222_2222_2222_2222_222222222222_CONSUMED_CPU=3")
}

// TestPrepareSharedGPUSharesKeepDistinctEnvInContainer prepares one claim
// whose two requests were both allocated a share of gpu-0, injects the
// resulting CDI devices into an OCI spec the way a container runtime does,
// and checks that the container still sees the consumed capacity of each share.
func TestPrepareSharedGPUSharesKeepDistinctEnvInContainer(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "gpu.example.com"
	)
	root := t.TempDir()
	flags := &Flags{
		cdiRoot:                     root,
		driverName:                  driverName,
		profile:                     "gpu",
		nodeName:                    nodeName,
		numDevices:                  1,
		gpuAllowMultipleAllocations: true,
		kubeletPluginsDirectoryPath: root,
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, driverName), 0750))
	state, err := NewDeviceState(&Config{
		flags:   flags,
		profile: gpu.NewProfile(nodeName, flags.numDevices, 0, false, false, flags.gpuAllowMultipleAllocations, false, nil),
	})
	require.NoError(t, err)

	share := func(request string, shareID types.UID, memory, compute string) resourceapi.DeviceRequestAllocationResult {
		return resourceapi.DeviceRequestAllocationResult{
			Request: request,
			Driver:  driverName,
			Pool:    nodeName,
			Device:  "gpu-0",
			ShareID: ptr.To(shareID),
			ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
				"memory":  resource.MustParse(memory),
				"compute": resource.MustParse(compute),
			},
		}
	}
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "claim-uid", Name: "claim", Namespace: "default"},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
					share("small", "11111111-1111-1111-1111-111111111111", "8Gi", "10"),
					share("large", "22222222-2222-2222-2222-222222222222", "32Gi", "40"),
				}},
			},
		},
	}

	prepared, err := state.Prepare(t.Context(), claim)
	require.NoError(t, err)
	require.Len(t, prepared, 2)

	var cdiDeviceIDs []string
	for _, device := range prepared {
		cdiDeviceIDs = append(cdiDeviceIDs, device.CdiDeviceIds...)
	}
	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(root), cdiapi.WithAutoRefresh(false))
	require.NoError(t, err)
	ociSpec := &oci.Spec{Process: &oci.Process{}}
	_, err = cache.InjectDevices(ociSpec, cdiDeviceIDs...)
	require.NoError(t, err)

	env := ociSpec.Process.Env
	assert.Contains(t, env, "GPU_DEVICE_0_SHARE_11111111_1111_1111_1111_111111111111_MEMORY=8Gi")
	assert.Contains(t, env, "GPU_DEVICE_0_SHARE_11111111_1111_1111_1111_111111111111_COMPUTE=10")
	assert.Contains(t, env, "GPU_DEVICE_0_SHARE_22222222_2222_2222_2222_222222222222_MEMORY=32Gi")
	assert.Contains(t, env, "GPU_DEVICE_0_SHARE_22222222_2222_2222_2222_222222222222_COMPUTE=40")
}

// TestPrepareSharedGPUSharesFromTwoClaimsKeepDistinctClaimEnv prepares two
// claims that were each allocated a share of gpu-0, injects both claims' CDI
// devices into one OCI spec the way a container runtime does for a container
// that references both claims, and checks that the container still sees which
// claim each share belongs to.
func TestPrepareSharedGPUSharesFromTwoClaimsKeepDistinctClaimEnv(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "gpu.example.com"
	)
	root := t.TempDir()
	flags := &Flags{
		cdiRoot:                     root,
		driverName:                  driverName,
		profile:                     "gpu",
		nodeName:                    nodeName,
		numDevices:                  1,
		gpuAllowMultipleAllocations: true,
		kubeletPluginsDirectoryPath: root,
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, driverName), 0750))
	state, err := NewDeviceState(&Config{
		flags:   flags,
		profile: gpu.NewProfile(nodeName, flags.numDevices, 0, false, false, flags.gpuAllowMultipleAllocations, false, nil),
	})
	require.NoError(t, err)

	claim := func(uid types.UID, shareID types.UID) *resourceapi.ResourceClaim {
		return &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{UID: uid, Name: string(uid), Namespace: "default"},
			Status: resourceapi.ResourceClaimStatus{
				Allocation: &resourceapi.AllocationResult{
					Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{{
						Request: "gpu",
						Driver:  driverName,
						Pool:    nodeName,
						Device:  "gpu-0",
						ShareID: ptr.To(shareID),
						ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
							"memory":  resource.MustParse("16Gi"),
							"compute": resource.MustParse("20"),
						},
					}}},
				},
			},
		}
	}

	var cdiDeviceIDs []string
	for _, c := range []*resourceapi.ResourceClaim{
		claim("claim-a", "11111111-1111-1111-1111-111111111111"),
		claim("claim-b", "22222222-2222-2222-2222-222222222222"),
	} {
		prepared, err := state.Prepare(t.Context(), c)
		require.NoError(t, err)
		require.Len(t, prepared, 1)
		cdiDeviceIDs = append(cdiDeviceIDs, prepared[0].CdiDeviceIds...)
	}
	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(root), cdiapi.WithAutoRefresh(false))
	require.NoError(t, err)
	ociSpec := &oci.Spec{Process: &oci.Process{}}
	_, err = cache.InjectDevices(ociSpec, cdiDeviceIDs...)
	require.NoError(t, err)

	env := ociSpec.Process.Env
	assert.Contains(t, env, "GPU_DEVICE_GPU_0_SHARE_11111111_1111_1111_1111_111111111111_RESOURCE_CLAIM=claim-a")
	assert.Contains(t, env, "GPU_DEVICE_GPU_0_SHARE_22222222_2222_2222_2222_222222222222_RESOURCE_CLAIM=claim-b")
}

// TestComputeDeviceConfigRequests verifies which allocation results a claim
// config applies to, including subrequests of a firstAvailable request.
func TestComputeDeviceConfigRequests(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "gpu.example.com"
	)

	state, err := NewDeviceState(&Config{
		flags: &Flags{
			cdiRoot:    t.TempDir(),
			driverName: driverName,
			profile:    gpu.ProfileName,
			nodeName:   nodeName,
		},
		profile: gpu.NewProfile(nodeName, 1, 0, false, false, false, false, nil),
	})
	require.NoError(t, err)

	tests := map[string]struct {
		configRequests   []string
		resultRequest    string
		expectedInterval string
	}{
		"same request": {
			configRequests:   []string{"gpu"},
			resultRequest:    "gpu",
			expectedInterval: "Long",
		},
		"main request applies to subrequest": {
			configRequests:   []string{"gpu"},
			resultRequest:    "gpu/big",
			expectedInterval: "Long",
		},
		"same subrequest": {
			configRequests:   []string{"gpu/big"},
			resultRequest:    "gpu/big",
			expectedInterval: "Long",
		},
		"different subrequest": {
			configRequests:   []string{"gpu/small"},
			resultRequest:    "gpu/big",
			expectedInterval: "Default",
		},
		"different main request": {
			configRequests:   []string{"other"},
			resultRequest:    "gpu/big",
			expectedInterval: "Default",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{UID: "claim-uid"},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{{
								Request: test.resultRequest,
								Driver:  driverName,
								Pool:    nodeName,
								Device:  "gpu-0",
							}},
							Config: []resourceapi.DeviceAllocationConfiguration{{
								Source:   resourceapi.AllocationConfigSourceClaim,
								Requests: test.configRequests,
								DeviceConfiguration: resourceapi.DeviceConfiguration{
									Opaque: &resourceapi.OpaqueDeviceConfiguration{
										Driver: driverName,
										Parameters: runtime.RawExtension{Raw: []byte(`{
											"apiVersion": "gpu.resource.example.com/v1alpha1",
											"kind": "GpuConfig",
											"sharing": {"strategy": "TimeSlicing", "timeSlicingConfig": {"interval": "Long"}}
										}`)},
									},
								},
							}},
						},
					},
				},
			}

			prepared, err := state.computeDeviceConfig(claim)
			require.NoError(t, err)
			require.Len(t, prepared, 1)
			assert.Contains(t, prepared[0].ContainerEdits.Env, "GPU_DEVICE_0_TIMESLICE_INTERVAL="+test.expectedInterval)
		})
	}
}

func TestPreparePerDeviceAdminAccess(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)
	for _, tc := range []struct {
		name    string
		results []resourceapi.DeviceRequestAllocationResult
		want    map[string]bool
	}{
		{
			name: "mixed admin and ordinary allocations",
			results: []resourceapi.DeviceRequestAllocationResult{
				{Request: "admin", Driver: driverName, Pool: nodeName, Device: "numa-0", AdminAccess: ptr.To(true)},
				{Request: "ordinary", Driver: driverName, Pool: nodeName, Device: "numa-1"},
				{Request: "explicit-false", Driver: driverName, Pool: nodeName, Device: "numa-2", AdminAccess: ptr.To(false)},
			},
			want: map[string]bool{"numa-0": true, "numa-1": false, "numa-2": false},
		},
		{
			name: "admin allocation for another driver",
			results: []resourceapi.DeviceRequestAllocationResult{
				{Request: "ordinary", Driver: driverName, Pool: nodeName, Device: "numa-0"},
				{Request: "admin", Driver: "other.example.com", Pool: nodeName, Device: "other-0", AdminAccess: ptr.To(true)},
			},
			want: map[string]bool{"numa-0": false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			flags := &Flags{
				cdiRoot: root, driverName: driverName, profile: "cpu", nodeName: nodeName,
				cpuNUMANodes: 3, cpusPerNUMANode: 4, kubeletPluginsDirectoryPath: root,
			}
			require.NoError(t, os.MkdirAll(filepath.Join(root, driverName), 0750))
			state, err := NewDeviceState(&Config{
				flags:   flags,
				profile: cpu.NewProfile(nodeName, driverName, flags.cpuNUMANodes, flags.cpusPerNUMANode),
			})
			require.NoError(t, err)
			claim := testCPUClaim(driverName, nodeName)
			claim.Status.Allocation.Devices.Results = tc.results

			for range 2 {
				prepared, err := state.Prepare(t.Context(), claim)
				require.NoError(t, err)
				require.Len(t, prepared, len(tc.want))
				for _, device := range prepared {
					want, ok := tc.want[device.DeviceName]
					require.True(t, ok)
					assert.Equal(t, want, device.AdminAccess, "allocation %s", device.DeviceName)
				}
				specBytes, err := os.ReadFile(claimSpecPath(state, claim.UID))
				require.NoError(t, err)
				var spec cdispec.Spec
				require.NoError(t, yaml.Unmarshal(specBytes, &spec))
				require.Len(t, spec.Devices, len(tc.want))
				for _, device := range spec.Devices {
					deviceName := strings.TrimPrefix(device.Name, string(claim.UID)+"-")
					want, ok := tc.want[deviceName]
					require.True(t, ok)
					if want {
						assert.Contains(t, device.ContainerEdits.Env, "DRA_ADMIN_ACCESS=true")
					} else {
						assert.Contains(t, device.ContainerEdits.Env, "DRA_ADMIN_ACCESS=false")
					}
				}
			}
		})
	}
}

// TestUnprepareReturnsErrorOnUnreadableCheckpoint verifies that Unprepare returns an error
// (rather than panicking) when checkpoint.json exists but cannot be decoded.
// The fix returns the error immediately without touching the checkpoint, letting
// the kubelet retry once the operator has corrected the file.
func TestUnprepareReturnsErrorOnUnreadableCheckpoint(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
		claimUID   = "some-claim-uid"
	)

	// t.TempDir() is used for both CDI files and the checkpoint directory so
	// the test stays fully self-contained and cleans up automatically.
	tmpDir := t.TempDir()

	flags := &Flags{
		cdiRoot:                     tmpDir,
		driverName:                  driverName,
		profile:                     "cpu",
		nodeName:                    nodeName,
		cpuNUMANodes:                1,
		cpusPerNUMANode:             4,
		kubeletPluginsDirectoryPath: tmpDir,
	}

	state, err := NewDeviceState(&Config{
		flags:   flags,
		profile: cpu.NewProfile(nodeName, driverName, flags.cpuNUMANodes, flags.cpusPerNUMANode),
	})
	require.NoError(t, err)

	// The plugin directory must exist before writing files (NewDeviceState does
	// not create it; that is done by RunPlugin at startup).
	pluginDir := filepath.Join(tmpDir, driverName)
	require.NoError(t, os.MkdirAll(pluginDir, 0750))

	// create a CDI spec file for the claim, simulating a claim that was fully
	// prepared before the checkpoint was corrupted. After Unprepare returns an
	// error the file must still be present — nothing should have been released.
	cdiSpecPath := filepath.Join(tmpDir, "k8s.cpu.example.com-cpu-"+claimUID+"-0.yaml")
	require.NoError(t, os.WriteFile(cdiSpecPath, []byte("placeholder"), 0600))

	// Write garbage bytes to the checkpoint file so that readCheckpoint returns
	// (nil, err) — the exact precondition that triggered the nil dereference.
	corruptData := []byte("THIS IS NOT VALID CHECKPOINT JSON")
	require.NoError(t, os.WriteFile(
		filepath.Join(pluginDir, DriverPluginCheckpointFile),
		corruptData,
		0600,
	))

	// 1. Unprepare must return an error, not panic.
	err = state.Unprepare(types.UID(claimUID))
	require.Error(t, err, "Unprepare must return an error on an unreadable checkpoint")
	assert.Contains(t, err.Error(), "unable to read checkpoint")

	// 2. The corrupt file must be left exactly as it was — the driver must not
	// overwrite it, preserving evidence and avoiding silent data loss.
	data, readErr := os.ReadFile(state.checkpointPath)
	require.NoError(t, readErr)
	assert.Equal(t, corruptData, data, "corrupt checkpoint file must not be modified by Unprepare")

	// 3. The CDI spec file for the claim must still be present — Unprepare
	// must not release anything when it cannot read the checkpoint.
	_, statErr := os.Stat(cdiSpecPath)
	assert.NoError(t, statErr, "CDI spec file must still be present after Unprepare returns an error")
}

func TestPrepareRestoredClaimRecreatesMissingClaimSpec(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)

	prepared, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)
	require.NotEmpty(t, prepared)
	assertClaimSpecResolvesPreparedDevices(t, state, claim.UID, prepared)

	require.NoError(t, os.Remove(claimSpecPath(state, claim.UID)))

	restartedState := newTestCPUDeviceState(t, root, nodeName, driverName)
	restored, err := restartedState.Prepare(context.Background(), claim)
	require.NoError(t, err)
	require.NotEmpty(t, restored)

	assert.Equal(t, prepared.GetDevices(), restored.GetDevices())
	assertClaimSpecResolvesPreparedDevices(t, restartedState, claim.UID, restored)

	checkpoint, err := readCheckpoint(restartedState.checkpointPath, restartedState.checkpointDecoder)
	require.NoError(t, err)
	require.Len(t, checkpoint.PreparedClaims, 1)
	assert.Equal(t, claim.UID, checkpoint.PreparedClaims[0].UID)
}

func TestPrepareRestoredClaimIsIdempotentWhenClaimSpecExists(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)

	prepared, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)
	require.NotEmpty(t, prepared)
	assertClaimSpecResolvesPreparedDevices(t, state, claim.UID, prepared)

	restartedState := newTestCPUDeviceState(t, root, nodeName, driverName)
	restored, err := restartedState.Prepare(context.Background(), claim)
	require.NoError(t, err)
	require.NotEmpty(t, restored)

	assert.Equal(t, prepared.GetDevices(), restored.GetDevices())
	assertClaimSpecResolvesPreparedDevices(t, restartedState, claim.UID, restored)
}

func TestPrepareRestoredClaimFailsWhenClaimSpecCannotBeRecreated(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)

	_, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)

	require.NoError(t, os.Remove(claimSpecPath(state, claim.UID)))

	restartedState := newTestCPUDeviceState(t, root, nodeName, driverName)
	require.NoError(t, os.Mkdir(claimSpecPath(restartedState, claim.UID), 0750))

	restored, err := restartedState.Prepare(context.Background(), claim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to recreate CDI spec file for claim from checkpoint")
	assert.Nil(t, restored)

	checkpoint, readErr := readCheckpoint(restartedState.checkpointPath, restartedState.checkpointDecoder)
	require.NoError(t, readErr)
	require.Len(t, checkpoint.PreparedClaims, 1)
	assert.Equal(t, claim.UID, checkpoint.PreparedClaims[0].UID)
}

// makeExclusive clears AllowMultipleAllocations on an already-registered
// allocatable device, so tests can exercise the exclusivity check against a
// device that is not, like the CPU profile's own numa nodes, shareable by
// design.
func makeExclusive(state *DeviceState, deviceName string) {
	device := state.allocatable[deviceName]
	device.AllowMultipleAllocations = nil
	state.allocatable[deviceName] = device
}

// TestPrepareRejectsConflictingClaim verifies the fix for the double-allocation
// race described in kubernetes/kubernetes#141471: if a claim's device is force-deleted,
// the control plane can reallocate the same device to a second claim before the
// first claim is unprepared. Prepare must reject the second claim rather than
// silently double-booking the device.
func TestPrepareRejectsConflictingClaim(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	makeExclusive(state, "numa-0")

	claimA := testCPUClaim(driverName, nodeName)
	claimA.UID, claimA.Name = "claim-a-uid", "claim-a"
	_, err := state.Prepare(context.Background(), claimA)
	require.NoError(t, err, "first claim should prepare successfully")

	claimB := testCPUClaim(driverName, nodeName)
	claimB.UID, claimB.Name = "claim-b-uid", "claim-b"
	prepared, err := state.Prepare(context.Background(), claimB)
	require.Error(t, err, "second claim for the same device must be rejected while the first is still prepared")
	assert.Contains(t, err.Error(), "already prepared for claim")
	assert.Nil(t, prepared)
}

// TestPrepareSucceedsAfterUnprepareReleasesDevice verifies the normal, non-racy
// lifecycle still works: once a claim is unprepared, its device is free for a
// different claim to prepare without conflict.
func TestPrepareSucceedsAfterUnprepareReleasesDevice(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	makeExclusive(state, "numa-0")

	claimA := testCPUClaim(driverName, nodeName)
	claimA.UID, claimA.Name = "claim-a-uid", "claim-a"
	_, err := state.Prepare(context.Background(), claimA)
	require.NoError(t, err)

	require.NoError(t, state.Unprepare(claimA.UID))

	claimB := testCPUClaim(driverName, nodeName)
	claimB.UID, claimB.Name = "claim-b-uid", "claim-b"
	prepared, err := state.Prepare(context.Background(), claimB)
	require.NoError(t, err, "device should be free once the original claim is unprepared")
	assert.NotEmpty(t, prepared)
}

// TestPrepareIsIdempotentForSameClaim verifies that re-preparing the same claim
// UID (e.g. a kubelet retry before the checkpoint write completed) is not
// mistaken for a conflicting claim.
func TestPrepareIsIdempotentForSameClaim(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)

	_, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)

	// Same claim UID, no Unprepare in between -- must not be treated as a conflict.
	_, err = state.Prepare(context.Background(), claim)
	require.NoError(t, err)
}

// TestExclusiveDeviceNamesExcludesSharedAllocations verifies that AdminAccess
// allocations and devices marked AllowMultipleAllocations are excluded from
// exclusivity checking, since both are designed to be held concurrently by
// multiple claims and must not be flagged as a conflict.
func TestExclusiveDeviceNamesExcludesSharedAllocations(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	makeExclusive(state, "numa-0")
	state.allocatable["shared-device"] = resourceapi.Device{
		Name:                     "shared-device",
		AllowMultipleAllocations: ptr.To(true),
	}

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "claim-uid"},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
					{Request: "exclusive", Driver: driverName, Pool: nodeName, Device: "numa-0"},
					{Request: "admin", Driver: driverName, Pool: nodeName, Device: "numa-0", AdminAccess: ptr.To(true)},
					{Request: "shared", Driver: driverName, Pool: nodeName, Device: "shared-device"},
				}},
			},
		},
	}

	names := state.exclusiveDeviceNames(claim)
	assert.Equal(t, []string{"numa-0"}, names, "AdminAccess and AllowMultipleAllocations results must be excluded")
}

func newTestCPUDeviceState(t *testing.T, root, nodeName, driverName string) *DeviceState {
	t.Helper()

	flags := &Flags{
		cdiRoot:                     root,
		driverName:                  driverName,
		profile:                     "cpu",
		nodeName:                    nodeName,
		cpuNUMANodes:                1,
		cpusPerNUMANode:             4,
		kubeletPluginsDirectoryPath: root,
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, driverName), 0750))

	state, err := NewDeviceState(&Config{
		flags:   flags,
		profile: cpu.NewProfile(nodeName, driverName, flags.cpuNUMANodes, flags.cpusPerNUMANode),
	})
	require.NoError(t, err)
	return state
}

func testCPUClaim(driverName, nodeName string) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "claim-uid",
			Name:      "claim",
			Namespace: "default",
		},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{
							Request: "cpus",
							Driver:  driverName,
							Pool:    nodeName,
							Device:  "numa-0",
						},
					},
				},
			},
		},
	}
}

func claimSpecPath(state *DeviceState, claimUID types.UID) string {
	specName := cdiapi.GenerateTransientSpecName(state.cdi.vendor(), state.cdi.class, string(claimUID))
	return filepath.Join(filepath.Dir(state.checkpointPath), "..", specName+".yaml")
}

func assertClaimSpecResolvesPreparedDevices(t *testing.T, state *DeviceState, claimUID types.UID, prepared PreparedDevices) {
	t.Helper()

	specBytes, err := os.ReadFile(claimSpecPath(state, claimUID))
	require.NoError(t, err)

	var spec cdispec.Spec
	require.NoError(t, yaml.Unmarshal(specBytes, &spec))
	require.Equal(t, state.cdi.kind(), spec.Kind)

	specDevices := map[string]cdispec.Device{}
	for _, device := range spec.Devices {
		specDevices[device.Name] = device
	}

	resolved := 0
	for _, device := range prepared {
		for _, cdiDeviceID := range device.CdiDeviceIds {
			_, _, deviceName, err := cdiparser.ParseQualifiedName(cdiDeviceID)
			require.NoError(t, err)
			if deviceName == cdiCommonDeviceName {
				continue
			}
			assert.Contains(t, specDevices, deviceName)
			resolved++
		}
	}
	assert.Greater(t, resolved, 0, "expected at least one claim-specific CDI device ID")
}

func TestMergeDeviceStatusPreservesConditions(t *testing.T) {
	cond := metav1.Condition{Type: "BindingConditions", Status: metav1.ConditionTrue, Reason: "Ready"}
	existing := []resourceapi.AllocatedDeviceStatus{
		{Driver: "gpu.example.com", Pool: "node-a", Device: "gpu-0", Conditions: []metav1.Condition{cond}},
	}
	updates := []resourceapi.AllocatedDeviceStatus{
		{Driver: "gpu.example.com", Pool: "node-a", Device: "gpu-0", Data: &runtime.RawExtension{Raw: []byte(`{"uuid":"x"}`)}},
		{Driver: "gpu.example.com", Pool: "node-a", Device: "gpu-1", Data: &runtime.RawExtension{Raw: []byte(`{"uuid":"y"}`)}},
	}

	merged := mergeDeviceStatus(existing, updates)

	require.Len(t, merged, 2)
	assert.Equal(t, "gpu-0", merged[0].Device)
	assert.Equal(t, []metav1.Condition{cond}, merged[0].Conditions, "existing conditions must be preserved")
	assert.Equal(t, updates[0].Data, merged[0].Data)
	assert.Equal(t, updates[1], merged[1], "unmatched entries are appended")
	assert.Len(t, existing[0].Conditions, 1, "input must not be mutated")
}

func TestMergeDeviceStatusDistinguishesShareID(t *testing.T) {
	shareA, shareB := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	existing := []resourceapi.AllocatedDeviceStatus{
		{Driver: "gpu.example.com", Pool: "node-a", Device: "gpu-0", ShareID: &shareA, Conditions: []metav1.Condition{{Type: "BindingConditions", Status: metav1.ConditionTrue}}},
	}
	updates := []resourceapi.AllocatedDeviceStatus{
		{Driver: "gpu.example.com", Pool: "node-a", Device: "gpu-0", ShareID: &shareB, Data: &runtime.RawExtension{Raw: []byte(`{}`)}},
	}

	merged := mergeDeviceStatus(existing, updates)

	require.Len(t, merged, 2)
	assert.Equal(t, &shareA, merged[0].ShareID)
	assert.Len(t, merged[0].Conditions, 1)
	assert.Equal(t, &shareB, merged[1].ShareID)
}

func TestUnprepareFailureKeepsDeviceHeld(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("read-only directories do not stop root")
	}
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)
	for name, lockedDir := range map[string]func(root string) string{
		"CDI spec delete fails":  func(root string) string { return root },
		"checkpoint write fails": func(root string) string { return filepath.Join(root, driverName) },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			state := newTestCPUDeviceState(t, root, nodeName, driverName)
			makeExclusive(state, "numa-0")

			claimA := testCPUClaim(driverName, nodeName)
			claimA.UID, claimA.Name = "claim-a-uid", "claim-a"
			_, err := state.Prepare(context.Background(), claimA)
			require.NoError(t, err)

			dir := lockedDir(root)
			require.NoError(t, os.Chmod(dir, 0500))
			err = state.Unprepare(claimA.UID)
			require.NoError(t, os.Chmod(dir, 0750))
			require.Error(t, err)

			claimB := testCPUClaim(driverName, nodeName)
			claimB.UID, claimB.Name = "claim-b-uid", "claim-b"
			_, err = state.Prepare(context.Background(), claimB)
			require.Error(t, err, "claim A holds the device until its Unprepare succeeds")

			require.NoError(t, state.Unprepare(claimA.UID))
			_, err = state.Prepare(context.Background(), claimB)
			require.NoError(t, err)
		})
	}
}

func TestPrepareRejectsConflictingClaimFromNewInstance(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)
	root := t.TempDir()
	old := newTestCPUDeviceState(t, root, nodeName, driverName)
	makeExclusive(old, "numa-0")

	claimA := testCPUClaim(driverName, nodeName)
	claimA.UID, claimA.Name = "claim-a-uid", "claim-a"
	_, err := old.Prepare(context.Background(), claimA)
	require.NoError(t, err)

	// A new instance on the same plugin directory, as after a restart or
	// during a rolling update.
	updated := newTestCPUDeviceState(t, root, nodeName, driverName)
	makeExclusive(updated, "numa-0")

	claimB := testCPUClaim(driverName, nodeName)
	claimB.UID, claimB.Name = "claim-b-uid", "claim-b"
	_, err = updated.Prepare(context.Background(), claimB)
	require.Error(t, err, "claim A is still in the checkpoint")
}
