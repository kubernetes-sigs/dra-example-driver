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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	fakeclient "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiparser "tags.cncf.io/container-device-interface/pkg/parser"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	checkpointapi "sigs.k8s.io/dra-example-driver/internal/api/checkpoint"
	"sigs.k8s.io/dra-example-driver/internal/profiles"
	"sigs.k8s.io/dra-example-driver/internal/profiles/cpu"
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
		for _, env := range device.ContainerEdits.Env {
			if consumed, ok := strings.CutPrefix(env, "CPU_DEVICE_0_CONSUMED_CPU="); ok {
				consumedByShare[*device.ShareID] = consumed
			}
		}
	}
	assert.Equal(t, "1", consumedByShare["share-0"], "share-0 should keep its own consumed CPU edit")
	assert.Equal(t, "3", consumedByShare["share-1"], "share-1 should keep its own consumed CPU edit")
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
	assert.Equal(t, checkpointapi.PreparedClaim{UID: claim.UID, Namespace: claim.Namespace, Name: claim.Name}, checkpoint.PreparedClaims[0])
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
	assert.Equal(t, checkpointapi.PreparedClaim{UID: claim.UID, Namespace: claim.Namespace, Name: claim.Name}, checkpoint.PreparedClaims[0])
}

func TestPrepareDoesNotPublishDeviceStatusWhenCheckpointWriteFails(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)
	published := installRecordingStatusPublisher(t, state)
	state.checkpointPath = filepath.Join(root, "missing-dir", "checkpoint.json")

	_, err := state.Prepare(context.Background(), claim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to sync to checkpoint")
	require.Never(t, func() bool { return len(published.UIDs()) > 0 }, 50*time.Millisecond, 5*time.Millisecond)
}

func TestPrepareRestoredClaimRepublishesDeviceStatus(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)
	first := installRecordingStatusPublisher(t, state)

	prepared, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)
	require.NotEmpty(t, prepared)
	require.Eventually(t, func() bool { return len(first.UIDs()) == 1 }, time.Second, time.Millisecond)
	assert.Equal(t, []types.UID{claim.UID}, first.UIDs())

	restarted := newTestCPUDeviceState(t, root, nodeName, driverName)
	second := installRecordingStatusPublisher(t, restarted)
	restored, err := restarted.Prepare(context.Background(), claim)
	require.NoError(t, err)
	require.NotEmpty(t, restored)
	require.Eventually(t, func() bool { return len(second.UIDs()) == 1 }, time.Second, time.Millisecond)
	assert.Equal(t, []types.UID{claim.UID}, second.UIDs())
}

func TestDriverRestartRepublishesDeviceStatusWithoutPrepare(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)
	first := installRecordingStatusPublisher(t, state)

	prepared, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)
	require.NotEmpty(t, prepared)
	require.Eventually(t, func() bool { return len(first.UIDs()) == 1 }, time.Second, time.Millisecond)

	restarted := newTestCPUDeviceState(t, root, nodeName, driverName)
	restarted.coreClient = fakeclient.NewClientset(claim)
	second := installRecordingStatusPublisher(t, restarted)

	// Kubelet does not call Prepare again after a driver-only restart.
	restarted.republishCheckpointedClaims(context.Background())
	require.Eventually(t, func() bool { return len(second.UIDs()) == 1 }, time.Second, time.Millisecond)
	assert.Equal(t, []types.UID{claim.UID}, second.UIDs())
}

func TestDriverRestartSkipsStatusWhenCheckpointedClaimIsGone(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)
	_, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)

	restarted := newTestCPUDeviceState(t, root, nodeName, driverName)
	restarted.coreClient = fakeclient.NewClientset()
	published := installRecordingStatusPublisher(t, restarted)

	restarted.republishCheckpointedClaims(context.Background())
	require.Never(t, func() bool { return len(published.UIDs()) > 0 }, 50*time.Millisecond, 5*time.Millisecond)
}

func TestRepublishSkipsCheckpointEntriesWithoutName(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)
	_, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)

	checkpoint, err := readCheckpoint(state.checkpointPath, state.checkpointDecoder)
	require.NoError(t, err)
	require.Len(t, checkpoint.PreparedClaims, 1)
	checkpoint.PreparedClaims[0].Namespace = ""
	checkpoint.PreparedClaims[0].Name = ""
	require.NoError(t, writeCheckpoint(state.checkpointPath, state.checkpointEncoder, checkpoint))

	restarted := newTestCPUDeviceState(t, root, nodeName, driverName)
	var gets int
	client := fakeclient.NewClientset(claim)
	client.PrependReactor("get", "resourceclaims", func(clienttesting.Action) (bool, runtime.Object, error) {
		gets++
		return true, nil, apierrors.NewServiceUnavailable("unavailable")
	})
	restarted.coreClient = client
	published := installRecordingStatusPublisher(t, restarted)

	restarted.republishCheckpointedClaims(context.Background())
	assert.Equal(t, 0, gets)
	require.Never(t, func() bool { return len(published.UIDs()) > 0 }, 50*time.Millisecond, 5*time.Millisecond)
}

func TestRepublishRetriesTransientGet(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)
	_, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)

	var mu sync.Mutex
	gets := 0
	client := fakeclient.NewClientset(claim)
	client.PrependReactor("get", "resourceclaims", func(clienttesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		gets++
		call := gets
		mu.Unlock()
		if call < 3 {
			return true, nil, apierrors.NewServiceUnavailable("unavailable")
		}
		return false, nil, nil
	})

	restarted := newTestCPUDeviceState(t, root, nodeName, driverName)
	restarted.coreClient = client
	restarted.recoveryAttempts = 4
	restarted.recoveryBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 1, Cap: time.Millisecond}
	published := installRecordingStatusPublisher(t, restarted)

	restarted.republishCheckpointedClaims(context.Background())
	require.Eventually(t, func() bool { return len(published.UIDs()) == 1 }, time.Second, time.Millisecond)
	assert.Equal(t, []types.UID{claim.UID}, published.UIDs())
	mu.Lock()
	defer mu.Unlock()
	assert.GreaterOrEqual(t, gets, 3)
}

func TestClaimRecoveryBackoffGrowsUntilCap(t *testing.T) {
	state := &DeviceState{
		recoveryBackoff: wait.Backoff{
			Duration: time.Millisecond,
			Factor:   2,
			Cap:      4 * time.Millisecond,
		},
	}

	backoff := state.claimRecoveryBackoff(4)
	assert.Equal(t, time.Millisecond, backoff.Step())
	assert.Equal(t, 2*time.Millisecond, backoff.Step())
	assert.Equal(t, 4*time.Millisecond, backoff.Step())
	assert.Equal(t, 4*time.Millisecond, backoff.Step())
}

func TestRepublishAfterUnprepareDoesNotEnqueueStatus(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)
	published := installRecordingStatusPublisher(t, state)

	_, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(published.UIDs()) == 1 }, time.Second, time.Millisecond)

	entered := make(chan struct{})
	release := make(chan struct{})
	client := fakeclient.NewClientset(claim)
	client.PrependReactor("get", "resourceclaims", func(clienttesting.Action) (bool, runtime.Object, error) {
		close(entered)
		<-release
		return false, nil, nil
	})
	state.coreClient = client
	state.recoveryAttempts = 1

	done := make(chan struct{})
	go func() {
		state.republishCheckpointedClaims(context.Background())
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		<-done
	})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not start the ResourceClaim get")
	}

	require.NoError(t, state.Unprepare(claim.UID))
	close(release)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not return after the get")
	}
	require.Never(t, func() bool { return len(published.UIDs()) > 1 }, 50*time.Millisecond, 5*time.Millisecond)
}

func TestStatusRecoveryDoesNotBlockStartup(t *testing.T) {
	const (
		nodeName   = "test-node"
		driverName = "cpu.example.com"
	)

	root := t.TempDir()
	state := newTestCPUDeviceState(t, root, nodeName, driverName)
	claim := testCPUClaim(driverName, nodeName)
	_, err := state.Prepare(context.Background(), claim)
	require.NoError(t, err)

	started := make(chan struct{})
	release := make(chan struct{})
	client := fakeclient.NewClientset(claim)
	client.PrependReactor("get", "resourceclaims", func(clienttesting.Action) (bool, runtime.Object, error) {
		close(started)
		<-release
		return true, nil, apierrors.NewServiceUnavailable("unavailable")
	})

	restarted := newTestCPUDeviceState(t, root, nodeName, driverName)
	restarted.coreClient = client
	restarted.recoveryAttempts = 1
	installRecordingStatusPublisher(t, restarted)

	startedCall := make(chan func(), 1)
	go func() {
		startedCall <- restarted.startStatusRecovery(context.Background())
	}()
	var stop func()
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		releaseOnce()
		if stop != nil {
			stop()
		}
	})
	select {
	case stop = <-startedCall:
	case <-time.After(time.Second):
		t.Fatal("startStatusRecovery blocked on the ResourceClaim get")
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not call the API")
	}
	releaseOnce()

	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("stopping status recovery hung after the get returned")
	}
	stop = nil
}

func TestPrepareDoesNotPublishDeviceStatusWhenRestoredClaimSpecCannotBeRecreated(t *testing.T) {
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

	restarted := newTestCPUDeviceState(t, root, nodeName, driverName)
	published := installRecordingStatusPublisher(t, restarted)
	require.NoError(t, os.Mkdir(claimSpecPath(restarted, claim.UID), 0750))

	_, err = restarted.Prepare(context.Background(), claim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to recreate CDI spec file for claim from checkpoint")
	require.Never(t, func() bool { return len(published.UIDs()) > 0 }, 50*time.Millisecond, 5*time.Millisecond)
}

// recordingStatusUpdate records the claim UIDs passed to a status update.
type recordingStatusUpdate struct {
	mu   sync.Mutex
	uids []types.UID
}

func (r *recordingStatusUpdate) update(_ context.Context, _, _ string, uid types.UID, _ ...resourceapi.AllocatedDeviceStatus) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uids = append(r.uids, uid)
	return nil
}

func (r *recordingStatusUpdate) UIDs() []types.UID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]types.UID(nil), r.uids...)
}

// deviceStatusBuilder adds [profiles.DeviceStatusBuilder] to a profile that
// otherwise does not publish status.
type deviceStatusBuilder struct {
	profiles.ConfigHandler
}

func (deviceStatusBuilder) BuildDeviceStatus(_ map[string]resourceapi.Device, result *resourceapi.DeviceRequestAllocationResult) *resourceapi.AllocatedDeviceStatus {
	return &resourceapi.AllocatedDeviceStatus{Driver: result.Driver, Pool: result.Pool, Device: result.Device}
}

func installRecordingStatusPublisher(t *testing.T, state *DeviceState) *recordingStatusUpdate {
	t.Helper()
	rec := &recordingStatusUpdate{}
	state.configHandler = deviceStatusBuilder{ConfigHandler: state.configHandler}
	updater := newDeviceStatusUpdater(rec.update)
	ctx, cancel := context.WithCancel(context.Background())
	updater.Start(ctx)
	t.Cleanup(func() {
		cancel()
		updater.Stop()
	})
	state.statusUpdater = updater
	return rec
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
