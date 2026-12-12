/*
 * Copyright 2026 The Kubernetes Authors.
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

package metrics

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStartServerDisabled(t *testing.T) {
	t.Parallel()

	server, err := StartServer(context.Background(), -1)
	require.NoError(t, err)
	require.Nil(t, server)
}

func TestStartServerServesMetrics(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	server, err := StartServer(ctx, 0)
	require.NoError(t, err)
	require.NotNil(t, server)

	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, server.Stop(shutdownCtx))
	})

	addr := server.Addr()
	require.NotEmpty(t, addr)

	var resp *http.Response
	require.Eventually(t, func() bool {
		var err error
		resp, err = http.Get("http://" + addr + "/metrics")
		return err == nil
	}, 5*time.Second, 50*time.Millisecond)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "go_goroutines")
	require.Contains(t, string(body), "dra_example_driver_prepare_claims_total")
	require.Contains(t, string(body), "dra_example_driver_unprepare_claims_total")
}

// TestStartServerIgnoresDeleteReset checks that a DELETE on /metrics is
// rejected and does not reset the registry. It deliberately does not call
// t.Parallel so that it runs before the parallel tests that assert exact
// counter values.
func TestStartServerIgnoresDeleteReset(t *testing.T) {
	ctx := context.Background()
	server, err := StartServer(ctx, 0)
	require.NoError(t, err)
	require.NotNil(t, server)

	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, server.Stop(shutdownCtx))
	})

	url := "http://" + server.Addr() + "/metrics"

	// Give the registry a non-zero value before the DELETE: a reset that
	// wiped values and then recreated the zero-valued init series would leave
	// those series unchanged, so only a non-zero value shows that nothing was
	// reset. fatal_background_errors_total is not asserted by any other test.
	const fatalErrors = "dra_example_driver_fatal_background_errors_total"
	FatalBackgroundErrorsTotal.Inc()
	before := counterValue(t, fatalErrors, map[string]string{})
	require.Positive(t, before)

	req, err := http.NewRequest(http.MethodDelete, url, nil)
	require.NoError(t, err)
	var resp *http.Response
	require.Eventually(t, func() bool {
		var err error
		resp, err = http.DefaultClient.Do(req)
		return err == nil
	}, 5*time.Second, 50*time.Millisecond)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	require.NotContains(t, string(body), "metrics reset")

	require.Equal(t, before, counterValue(t, fatalErrors, map[string]string{}))
	// The zero-valued series created at init time must survive the request.
	for _, name := range []string{"dra_example_driver_prepare_claims_total", "dra_example_driver_unprepare_claims_total"} {
		for _, result := range []string{resultSuccess, resultError} {
			counterValue(t, name, map[string]string{"result": result})
		}
	}

	resp, err = http.Head(url)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp, err = http.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), `dra_example_driver_prepare_claims_total{result="success"}`)
}
