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

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"
	"k8s.io/apimachinery/pkg/util/wait"

	"k8s.io/apimachinery/pkg/types"
	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	draclient "k8s.io/dynamic-resource-allocation/client"
	"k8s.io/dynamic-resource-allocation/resourceslice"

	"k8s.io/klog/v2"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	checkpointapi "sigs.k8s.io/dra-example-driver/internal/api/checkpoint"
	checkpointinstall "sigs.k8s.io/dra-example-driver/internal/api/checkpoint/install"
	checkpointv1alpha1 "sigs.k8s.io/dra-example-driver/internal/api/checkpoint/v1"
	"sigs.k8s.io/dra-example-driver/internal/profiles"
	"sigs.k8s.io/dra-example-driver/internal/profiles/helpers"
)

type AllocatableDevices map[string]resourceapi.Device
type PreparedDevices []*PreparedDevice

type OpaqueDeviceConfig struct {
	Requests []string
	Config   runtime.Object
}

type PreparedDevice struct {
	drapbv1.Device
	ContainerEdits *cdiapi.ContainerEdits
	AdminAccess    bool
	// ShareID distinguishes one allocation of a device shared via consumable
	// capacity; it is nil for exclusively allocated devices.
	ShareID *types.UID
}

func (pds PreparedDevices) GetDevices() []*drapbv1.Device {
	var devices []*drapbv1.Device
	for _, pd := range pds {
		devices = append(devices, &pd.Device)
	}
	return devices
}

type DeviceState struct {
	sync.Mutex
	driverName      string
	cdi             *CDIHandler
	driverResources resourceslice.DriverResources
	allocatable     AllocatableDevices
	configDecoder   runtime.Decoder
	configHandler   profiles.ConfigHandler

	checkpointPath    string
	checkpointDecoder runtime.Decoder
	checkpointEncoder runtime.Encoder

	coreClient      coreclientset.Interface
	gpuDeviceStatus bool

	// statusUpdater publishes ResourceClaim device status in the background.
	statusUpdater *deviceStatusUpdater

	// recoveryBackoff, recoveryAttempts and recoveryGetTimeout bound the
	// background Get of checkpointed claims after a restart. The zero value
	// uses the device status retry bounds.
	recoveryBackoff    wait.Backoff
	recoveryAttempts   int
	recoveryGetTimeout time.Duration
}

func NewDeviceState(config *Config) (*DeviceState, error) {
	driverResources, err := config.profile.EnumerateDevices()
	if err != nil {
		return nil, fmt.Errorf("error enumerating all possible devices: %v", err)
	}

	cdi, err := NewCDIHandler(config.flags.cdiRoot, config.flags.driverName, config.flags.profile)
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI handler: %v", err)
	}

	err = cdi.CreateCommonSpecFile()
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI spec file for common edits: %v", err)
	}

	configScheme := runtime.NewScheme()
	configHandler := config.profile
	sb := configHandler.SchemeBuilder()
	if err := sb.AddToScheme(configScheme); err != nil {
		return nil, fmt.Errorf("create config scheme: %w", err)
	}

	// Set up a json serializer to decode our types.
	configDecoder := json.NewSerializerWithOptions(
		json.DefaultMetaFactory,
		configScheme,
		configScheme,
		json.SerializerOptions{
			Pretty: true,
			// Config objects are defined by users in ResourceClaims. Strict
			// decoding helps prevent mistakes.
			//
			// Note: this flag only produces errors when decoding objects that
			// define duplicate keys. Unknown fields are still silently dropped.
			Strict: true,
		},
	)

	allocatable := make(AllocatableDevices)
	for _, slice := range driverResources.Pools[config.flags.nodeName].Slices {
		for _, device := range slice.Devices {
			allocatable[device.Name] = device
		}
	}

	checkpointDecoder, checkpointEncoder, err := checkpointSerializer()
	if err != nil {
		return nil, err
	}

	state := &DeviceState{
		driverName:        config.flags.driverName,
		cdi:               cdi,
		driverResources:   driverResources,
		allocatable:       allocatable,
		configDecoder:     configDecoder,
		configHandler:     configHandler,
		checkpointPath:    filepath.Join(config.DriverPluginPath(), DriverPluginCheckpointFile),
		checkpointDecoder: checkpointDecoder,
		checkpointEncoder: checkpointEncoder,
		coreClient:        config.coreclient,
		gpuDeviceStatus:   config.flags.gpuDeviceStatus,
	}
	state.statusUpdater = newDeviceStatusUpdater(state.updateDeviceStatus)

	return state, nil
}

func (s *DeviceState) Prepare(ctx context.Context, claim *resourceapi.ResourceClaim) (PreparedDevices, error) {
	s.Lock()
	defer s.Unlock()

	checkpoint, err := readCheckpoint(s.checkpointPath, s.checkpointDecoder)
	if err != nil {
		return nil, fmt.Errorf("unable to sync from checkpoint: %v", err)
	}
	restoredDevices, err := s.restoreClaimFromCheckpoint(checkpoint, claim)
	if err != nil {
		return nil, fmt.Errorf("unable to restore from checkpoint: %v", err)
	}
	if restoredDevices != nil {
		if err = s.cdi.CreateClaimSpecFile(string(claim.UID), restoredDevices); err != nil {
			return nil, fmt.Errorf("unable to recreate CDI spec file for claim from checkpoint: %v", err)
		}
		// Kubelet calls Prepare again after its own restart (the prepared bit
		// is not checkpointed) and when the previous Prepare failed. In-memory
		// retries are gone, and status is derived from the claim, so publish
		// it again. Republishing is idempotent. A driver-only restart does not
		// get another Prepare; startup covers that in
		// republishCheckpointedClaims.
		s.prepareDevices(ctx, claim)
		return restoredDevices, nil
	}

	preparedDevices, err := s.computeDeviceConfig(claim)
	if err != nil {
		return nil, fmt.Errorf("prepare failed: %v", err)
	}
	s.addClaimToCheckpoint(checkpoint, claim, preparedDevices)

	if err = s.cdi.CreateClaimSpecFile(string(claim.UID), preparedDevices); err != nil {
		return nil, fmt.Errorf("unable to create CDI spec file for claim: %v", err)
	}

	if err := writeCheckpoint(s.checkpointPath, s.checkpointEncoder, checkpoint); err != nil {
		return nil, fmt.Errorf("unable to sync to checkpoint: %v", err)
	}

	// Publish only after the CDI file and checkpoint are durable. A failed
	// write must not report devices as prepared.
	s.prepareDevices(ctx, claim)
	return preparedDevices, nil
}

func (s *DeviceState) Unprepare(claimUID types.UID) error {
	s.Lock()
	defer s.Unlock()

	checkpoint, err := readCheckpoint(s.checkpointPath, s.checkpointDecoder)
	if err != nil {
		// The checkpoint file exists but cannot be read or decoded. Return the
		// error and let the kubelet retry rather than attempting any recovery.
		//
		// Deleting the file is not a way out: readCheckpoint treats a missing file
		// as an empty checkpoint, so removing it writes off the records of every
		// other prepared claim just as writing a new one would.
		//
		// This driver keeps only a prepared marker, because computeDeviceConfig
		// rebuilds the CDI data from ResourceClaim.status.allocation and the
		// devices this driver currently has. A fork that produces state during
		// Prepare that it cannot rebuild afterwards, such as a MIG instance or a
		// virtual function it later has to release, needs that state in the
		// checkpoint for Unprepare to act on.
		return fmt.Errorf("unable to read checkpoint: %w", err)
	}

	if err := s.unprepareDevices(claimUID, checkpoint); err != nil {
		return fmt.Errorf("unprepare failed: %v", err)
	}
	s.statusUpdater.Cancel(claimUID)
	s.removeClaimFromCheckpoint(checkpoint, claimUID)

	err = s.cdi.DeleteClaimSpecFile(string(claimUID))
	if err != nil {
		return fmt.Errorf("unable to delete CDI spec file for claim: %v", err)
	}

	if err := writeCheckpoint(s.checkpointPath, s.checkpointEncoder, checkpoint); err != nil {
		return fmt.Errorf("unable to sync to checkpoint: %v", err)
	}

	return nil
}

// prepareDevices publishes per-device status (e.g. uuid, model, driverVersion)
// into ResourceClaim.status.devices[].data when the profile implements
// [profiles.DeviceStatusBuilder]. This is a side-effect on the API server and
// therefore lives here rather than in computeDeviceConfig, which must be
// deterministic and side-effect free.
//
// Callers invoke it only after the CDI spec and checkpoint write have
// succeeded, when a prepared claim is restored, and on startup for claims
// already in the checkpoint. Publishing is non-fatal and must not block
// NodePrepareResources: the device is prepared either way. The update is
// retried in the background; see [deviceStatusUpdater].
func (s *DeviceState) prepareDevices(ctx context.Context, claim *resourceapi.ResourceClaim) {
	builder, ok := s.configHandler.(profiles.DeviceStatusBuilder)
	if !ok || claim.Status.Allocation == nil {
		return
	}

	var deviceStatuses []resourceapi.AllocatedDeviceStatus
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != s.driverName {
			continue
		}
		if status := builder.BuildDeviceStatus(s.allocatable, &result); status != nil {
			deviceStatuses = append(deviceStatuses, *status)
		}
	}
	if len(deviceStatuses) == 0 {
		return
	}
	klog.FromContext(ctx).V(2).Info("Queueing device status for ResourceClaim",
		"namespace", claim.Namespace, "name", claim.Name, "uid", claim.UID, "devices", len(deviceStatuses))
	s.statusUpdater.Enqueue(ctx, claim, deviceStatuses)
}

// startStatusRecovery republishes device status for checkpointed claims in
// the background. The returned function cancels that work and waits for it
// to exit. Profiles that do not publish device status return a cancel with
// no goroutine, so startup does not touch the API server.
//
// Kubelet skips NodePrepareResources when its in-memory prepared flag is
// set, and that flag survives a driver restart. This is the path that
// finishes a status update lost with the process. Republishing is idempotent.
func (s *DeviceState) startStatusRecovery(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	if _, ok := s.configHandler.(profiles.DeviceStatusBuilder); !ok || s.coreClient == nil {
		return cancel
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.republishCheckpointedClaims(ctx)
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

// republishCheckpointedClaims Gets each checkpointed claim and enqueues its
// device status. Transient Get failures are retried with a capped backoff for
// the claims still outstanding. A missing claim, a replaced UID, and a
// checkpoint entry written without a namespace and name are skipped.
func (s *DeviceState) republishCheckpointedClaims(ctx context.Context) {
	if _, ok := s.configHandler.(profiles.DeviceStatusBuilder); !ok || s.coreClient == nil {
		return
	}
	logger := klog.FromContext(ctx)
	checkpoint, err := readCheckpoint(s.checkpointPath, s.checkpointDecoder)
	if err != nil {
		logger.Error(err, "Reading checkpoint for device status republish failed")
		return
	}

	var pending []checkpointapi.PreparedClaim
	for _, claim := range checkpoint.PreparedClaims {
		if claim.Namespace == "" || claim.Name == "" {
			logger.V(2).Info("Skipping device status republish for checkpointed claim without namespace and name", "uid", claim.UID)
			continue
		}
		pending = append(pending, claim)
	}
	if len(pending) == 0 {
		return
	}

	attempts := s.recoveryAttempts
	if attempts <= 0 {
		attempts = deviceStatusMaxRetries + 1
	}
	timeout := s.recoveryGetTimeout
	if timeout <= 0 {
		timeout = deviceStatusAttemptTimeout
	}
	// Steps starts at zero. Step() then returns Duration unchanged and never
	// applies Factor, so every retry would wait the base delay. The attempt
	// limit is this loop's, Steps only lets the delay grow up to Cap.
	backoff := s.claimRecoveryBackoff(attempts)

	rc := draclient.New(s.coreClient)
	for attempt := 1; attempt <= attempts && len(pending) > 0; attempt++ {
		var retry []checkpointapi.PreparedClaim
		for _, prepared := range pending {
			if ctx.Err() != nil {
				return
			}
			getCtx, cancel := context.WithTimeout(ctx, timeout)
			claim, err := rc.ResourceClaims(prepared.Namespace).Get(getCtx, prepared.Name, metav1.GetOptions{})
			cancel()
			switch {
			case err == nil:
				if claim.UID != prepared.UID {
					logger.V(2).Info("Skipping device status republish; ResourceClaim UID changed",
						"namespace", prepared.Namespace, "name", prepared.Name, "uid", prepared.UID, "found", claim.UID)
					continue
				}
				enqueued, err := s.enqueueRecoveredStatus(ctx, claim)
				if err != nil {
					logger.V(1).Info("Failed to confirm checkpointed claim before device status republish, will retry",
						"namespace", prepared.Namespace, "name", prepared.Name, "uid", prepared.UID, "err", err, "attempt", attempt)
					retry = append(retry, prepared)
					continue
				}
				if !enqueued {
					logger.V(2).Info("Skipping device status republish, claim is no longer prepared",
						"namespace", prepared.Namespace, "name", prepared.Name, "uid", prepared.UID)
				}
			case apierrors.IsNotFound(err) || apierrors.IsGone(err):
				logger.V(2).Info("Skipping device status republish; ResourceClaim no longer exists",
					"namespace", prepared.Namespace, "name", prepared.Name, "uid", prepared.UID)
			case ctx.Err() != nil:
				return
			default:
				logger.V(1).Info("Failed to get ResourceClaim for device status republish, will retry",
					"namespace", prepared.Namespace, "name", prepared.Name, "uid", prepared.UID, "err", err, "attempt", attempt)
				retry = append(retry, prepared)
			}
		}
		pending = retry
		if len(pending) == 0 || attempt == attempts {
			break
		}
		timer := time.NewTimer(backoff.Step())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	if len(pending) > 0 && ctx.Err() == nil {
		logger.Error(nil, "Giving up on device status republish for checkpointed claims", "claims", len(pending))
	}
}

// claimRecoveryBackoff returns the delay sequence for recovery Gets. Steps is
// set to attempts so Step() grows the delay up to Cap. A zero Steps value
// makes Step() return Duration forever.
func (s *DeviceState) claimRecoveryBackoff(attempts int) wait.Backoff {
	backoff := s.recoveryBackoff
	if backoff.Duration <= 0 {
		backoff = wait.Backoff{
			Duration: deviceStatusBaseDelay,
			Factor:   2,
			Cap:      deviceStatusMaxDelay,
		}
	}
	backoff.Steps = attempts
	return backoff
}

// enqueueRecoveredStatus publishes device status when the claim is still in
// the checkpoint. The membership check and the enqueue hold DeviceState's
// mutex, so Unprepare cannot remove the claim between them. The caller must
// not hold that mutex, the ResourceClaim GET stays outside it.
func (s *DeviceState) enqueueRecoveredStatus(ctx context.Context, claim *resourceapi.ResourceClaim) (bool, error) {
	s.Lock()
	defer s.Unlock()

	checkpoint, err := readCheckpoint(s.checkpointPath, s.checkpointDecoder)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(checkpoint.PreparedClaims, func(c checkpointapi.PreparedClaim) bool {
		return c.UID == claim.UID
	}) {
		return false, nil
	}
	s.prepareDevices(ctx, claim)
	return true, nil
}

// unprepareDevices undoes any side-effects produced by
// [DeviceState.prepareDevices].
func (s *DeviceState) unprepareDevices(claimUID types.UID, checkpoint *checkpointapi.Checkpoint) error {
	return nil
}

// computeDeviceConfig computes the CDI config for devices allocated to the claim
// designated for this driver. It is called each time the kubelet tells the
// driver to prepare a claim which may occur more than once, and therefore
// should be deterministic and produce no side-effects. Non-deterministic data or
// side-effects should be produced by [DeviceState.prepareDevices] directly and
// recorded in the checkpoint by [DeviceState.addClaimToCheckpoint].
func (s *DeviceState) computeDeviceConfig(claim *resourceapi.ResourceClaim) (PreparedDevices, error) {
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim not yet allocated")
	}
	// Check if any device request has admin access
	hasAdminAccess := s.checkAdminAccess(claim)

	// Retrieve the full set of device configs for the driver.
	configs, err := GetOpaqueDeviceConfigs(
		s.configDecoder,
		s.driverName,
		claim.Status.Allocation.Devices.Config,
	)
	if err != nil {
		return nil, fmt.Errorf("error getting opaque device configs: %v", err)
	}

	// Add the default GPU Config to the front of the config list with the
	// lowest precedence. This guarantees there will be at least one config in
	// the list with len(Requests) == 0 for the lookup below.
	configs = slices.Insert(configs, 0, &OpaqueDeviceConfig{})

	// Look through the configs and figure out which one will be applied to
	// each device allocation result based on their order of precedence.
	configResultsMap := make(map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult)
	for _, result := range claim.Status.Allocation.Devices.Results {
		// The claim may include allocations meant for other drivers.
		if result.Driver != s.driverName {
			continue
		}
		if _, exists := s.allocatable[result.Device]; !exists {
			return nil, fmt.Errorf("requested device is not allocatable: %v", result.Device)
		}

		for _, c := range slices.Backward(configs) {
			if len(c.Requests) == 0 || slices.Contains(c.Requests, result.Request) {
				configResultsMap[c.Config] = append(configResultsMap[c.Config], &result)
				break
			}
		}
	}

	// Apply all configs associated with devices that need to be prepared.
	// Track container edits generated from applying the config to the set
	// of device allocation results.
	perDeviceCDIContainerEdits := make(profiles.PerDeviceCDIContainerEdits)
	for config, results := range configResultsMap {
		// Apply the config to the list of results associated with it.
		containerEdits, err := s.configHandler.ApplyConfig(config, results)
		if err != nil {
			return nil, fmt.Errorf("error applying config: %w", err)
		}

		// Merge any new container edits with the overall per device map.
		for k, v := range containerEdits {
			perDeviceCDIContainerEdits[k] = v
		}
	}

	// Walk through each config and its associated device allocation results
	// and construct the list of prepared devices to return.
	var preparedDevices PreparedDevices
	for _, results := range configResultsMap {
		for _, result := range results {
			deviceID := helpers.GetCDIDeviceID(result.Device, (*string)(result.ShareID))
			device := &PreparedDevice{
				Device: drapbv1.Device{
					RequestNames: []string{result.Request},
					PoolName:     result.Pool,
					DeviceName:   result.Device,
					CdiDeviceIds: s.cdi.GetClaimDevices(string(claim.UID), []string{deviceID}),
				},
				ContainerEdits: perDeviceCDIContainerEdits[deviceID],
				AdminAccess:    hasAdminAccess,
				ShareID:        result.ShareID,
			}
			preparedDevices = append(preparedDevices, device)
		}
	}

	return preparedDevices, nil
}

// addClaimToCheckpoint updates the checkpoint with results of preparing the
// devices for the claim. If any parts of the [PreparedDevices] are
// non-deterministic or expensive to recompute, then those should also be added
// to the checkpoint here.
func (*DeviceState) addClaimToCheckpoint(checkpoint *checkpointapi.Checkpoint, claim *resourceapi.ResourceClaim, _ PreparedDevices) {
	checkpoint.PreparedClaims = append(checkpoint.PreparedClaims, checkpointapi.PreparedClaim{
		UID:       claim.UID,
		Namespace: claim.Namespace,
		Name:      claim.Name,
	})
}

// removeClaimFromCheckpoint updates the checkpoint to remove all data
// associated with the claim.
func (*DeviceState) removeClaimFromCheckpoint(checkpoint *checkpointapi.Checkpoint, claimUID types.UID) {
	checkpoint.PreparedClaims = slices.DeleteFunc(checkpoint.PreparedClaims, func(c checkpointapi.PreparedClaim) bool { return c.UID == claimUID })
}

// restoreClaimFromCheckpoint returns the device definitions for devices already prepared
// for the given claim. If the claim has not yet been prepared, it returns nil.
func (s *DeviceState) restoreClaimFromCheckpoint(checkpoint *checkpointapi.Checkpoint, claim *resourceapi.ResourceClaim) (PreparedDevices, error) {
	if slices.ContainsFunc(checkpoint.PreparedClaims, func(c checkpointapi.PreparedClaim) bool { return c.UID == claim.UID }) {
		// If [DeviceState.addClaimToCheckpoint] associated any other data with
		// the claim in the checkpoint, then that should be added to the
		// returned [PreparedDevices] here.
		return s.computeDeviceConfig(claim)
	}
	return nil, nil
}

// checkAdminAccess determines if a resource claim requires admin access.
func (s *DeviceState) checkAdminAccess(claim *resourceapi.ResourceClaim) bool {
	if claim != nil && claim.Status.Allocation != nil {
		for _, result := range claim.Status.Allocation.Devices.Results {
			if result.AdminAccess != nil && *result.AdminAccess {
				return true
			}
		}
	}
	return false
}

func checkpointSerializer() (runtime.Decoder, runtime.Encoder, error) {
	checkpointScheme := checkpointinstall.NewScheme()
	checkpointJSON := json.NewSerializerWithOptions(
		json.DefaultMetaFactory,
		checkpointScheme,
		checkpointScheme,
		json.SerializerOptions{
			Pretty: true,
			// Checkpoints are meant to be read and written only by the driver,
			// so there is minimal risk that strict decoding will identify any
			// mistakes. Performance is the better trade-off.
			Strict: false,
		},
	)
	checkpointCodecFactory := serializer.NewCodecFactory(checkpointScheme)
	checkpointEncoder := checkpointCodecFactory.EncoderForVersion(checkpointJSON, checkpointv1alpha1.SchemeGroupVersion)
	checkpointDecoder := checkpointCodecFactory.UniversalDecoder(checkpointapi.SchemeGroupVersion)

	return checkpointDecoder, checkpointEncoder, nil
}

// GetOpaqueDeviceConfigs returns an ordered list of the configs contained in possibleConfigs for this driver.
//
// Configs can either come from the resource claim itself or from the device
// class associated with the request. Configs coming directly from the resource
// claim take precedence over configs coming from the device class. Moreover,
// configs found later in the list of configs attached to its source take
// precedence over configs found earlier in the list for that source.
//
// All of the configs relevant to the driver from the list of possibleConfigs
// will be returned in order of precedence (from lowest to highest). If no
// configs are found, nil is returned.
func GetOpaqueDeviceConfigs(
	decoder runtime.Decoder,
	driverName string,
	possibleConfigs []resourceapi.DeviceAllocationConfiguration,
) ([]*OpaqueDeviceConfig, error) {
	// Collect all configs in order of reverse precedence.
	var classConfigs []resourceapi.DeviceAllocationConfiguration
	var claimConfigs []resourceapi.DeviceAllocationConfiguration
	var candidateConfigs []resourceapi.DeviceAllocationConfiguration
	for _, config := range possibleConfigs {
		switch config.Source {
		case resourceapi.AllocationConfigSourceClass:
			classConfigs = append(classConfigs, config)
		case resourceapi.AllocationConfigSourceClaim:
			claimConfigs = append(claimConfigs, config)
		default:
			return nil, fmt.Errorf("invalid config source: %v", config.Source)
		}
	}
	candidateConfigs = append(candidateConfigs, classConfigs...)
	candidateConfigs = append(candidateConfigs, claimConfigs...)

	// Decode all configs that are relevant for the driver.
	var resultConfigs []*OpaqueDeviceConfig
	for _, config := range candidateConfigs {
		// If this is nil, the driver doesn't support some future API extension
		// and needs to be updated.
		if config.Opaque == nil {
			return nil, fmt.Errorf("only opaque parameters are supported by this driver")
		}

		// Configs for different drivers may have been specified because a
		// single request can be satisfied by different drivers. This is not
		// an error -- drivers must skip over other driver's configs in order
		// to support this.
		if config.Opaque.Driver != driverName {
			continue
		}

		decodedConfig, err := runtime.Decode(decoder, config.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("error decoding config parameters: %w", err)
		}

		resultConfig := &OpaqueDeviceConfig{
			Requests: config.Requests,
			Config:   decodedConfig,
		}

		resultConfigs = append(resultConfigs, resultConfig)
	}

	return resultConfigs, nil
}

func (s *DeviceState) updateDeviceStatus(ctx context.Context, ns, name string, uid types.UID, devices ...resourceapi.AllocatedDeviceStatus) error {
	// Converting wrapper to use latest API types,
	// converts to/from server-supported version.
	c := draclient.New(s.coreClient)
	rc := c.ResourceClaims(ns)

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		claim, err := rc.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if err := checkClaimUID(claim, uid); err != nil {
			return err
		}

		// copy the object and update only status.devices
		claim = claim.DeepCopy()
		claim.Status.Devices = mergeDeviceStatus(claim.Status.Devices, devices)

		_, err = rc.UpdateStatus(ctx, claim, metav1.UpdateOptions{})
		return err
	})
}

// mergeDeviceStatus merges updates into existing per-device status entries,
// matched on driver, pool, device and shareID. Only the Data field of a
// matching entry is replaced, so fields written by other actors (for example
// Conditions set by the binding conditions controller) are preserved. Entries
// with no existing match are appended.
func mergeDeviceStatus(existing, updates []resourceapi.AllocatedDeviceStatus) []resourceapi.AllocatedDeviceStatus {
	merged := slices.Clone(existing)
	for _, u := range updates {
		idx := slices.IndexFunc(merged, func(d resourceapi.AllocatedDeviceStatus) bool {
			return d.Driver == u.Driver && d.Pool == u.Pool && d.Device == u.Device && ptr.Equal(d.ShareID, u.ShareID)
		})
		if idx < 0 {
			merged = append(merged, u)
			continue
		}
		merged[idx].Data = u.Data
	}
	return merged
}
