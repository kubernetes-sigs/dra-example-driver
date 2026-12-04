/*
Copyright 2025 The Kubernetes Authors.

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

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	netconfigapi "sigs.k8s.io/dra-example-driver/api/example.com/resource/net/v1alpha1"
	netprofile "sigs.k8s.io/dra-example-driver/internal/profiles/net"
)

const netDriverName = "net.example.com"

func TestValidProfilesIncludesNet(t *testing.T) {
	_, ok := validProfiles[netprofile.ProfileName]
	assert.True(t, ok, "the webhook must accept --device-profile=%s like the kubelet plugin does", netprofile.ProfileName)
}

func TestResourceClaimValidatingWebhookNetProfile(t *testing.T) {
	configHandler, ok := validProfiles[netprofile.ProfileName]
	require.True(t, ok)
	mux, err := newMux(configHandler, netDriverName)
	require.NoError(t, err)

	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)

	tooLargeBurst := uint64(math.MaxUint32) * 8

	tests := map[string]struct {
		claim           *resourceapi.ResourceClaim
		expectedAllowed bool
		expectedMessage string
	}{
		"valid NetConfig": {
			claim: resourceClaimWithNetConfigs(&netconfigapi.NetConfig{
				BandwidthBurst: &netconfigapi.BandwidthBurstEntry{IngressBurst: 1000, EgressBurst: 2000},
			}),
			expectedAllowed: true,
		},
		"NetConfig with too large bursts": {
			claim: resourceClaimWithNetConfigs(
				&netconfigapi.NetConfig{BandwidthBurst: &netconfigapi.BandwidthBurstEntry{IngressBurst: tooLargeBurst}},
				&netconfigapi.NetConfig{BandwidthBurst: &netconfigapi.BandwidthBurstEntry{EgressBurst: tooLargeBurst}},
			),
			expectedAllowed: false,
			expectedMessage: "2 configs failed to validate: object at spec.devices.config[0].opaque.parameters is invalid: invalid ingressBurst: burst cannot be more than 4GB; object at spec.devices.config[1].opaque.parameters is invalid: invalid egressBurst: burst cannot be more than 4GB",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			requestBody, err := json.Marshal(admissionReviewWithObject(test.claim, resourceClaimResourceV1))
			require.NoError(t, err)

			res, err := http.Post(s.URL+"/validate-resource-claim-parameters", "application/json", bytes.NewReader(requestBody))
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, res.StatusCode)

			responseBody, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			res.Body.Close()

			responseAdmissionReview, err := readAdmissionReview(responseBody)
			require.NoError(t, err)
			assert.Equal(t, test.expectedAllowed, responseAdmissionReview.Response.Allowed)
			if !test.expectedAllowed {
				assert.Equal(t, test.expectedMessage, responseAdmissionReview.Response.Result.Message)
			}
		})
	}
}

func resourceClaimWithNetConfigs(netConfigs ...*netconfigapi.NetConfig) *resourceapi.ResourceClaim {
	claim := &resourceapi.ResourceClaim{}
	for _, netConfig := range netConfigs {
		netConfig.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   netconfigapi.GroupName,
			Version: netconfigapi.Version,
			Kind:    netconfigapi.NetConfigKind,
		})
		claim.Spec.Devices.Config = append(claim.Spec.Devices.Config, resourceapi.DeviceClaimConfiguration{
			DeviceConfiguration: resourceapi.DeviceConfiguration{
				Opaque: &resourceapi.OpaqueDeviceConfiguration{
					Driver:     netDriverName,
					Parameters: runtime.RawExtension{Object: netConfig},
				},
			},
		})
	}
	claim.SetGroupVersionKind(resourceapi.SchemeGroupVersion.WithKind("ResourceClaim"))
	return claim
}
