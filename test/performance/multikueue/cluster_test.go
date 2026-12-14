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

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/kueue/pkg/features"
	configuration "sigs.k8s.io/kueue/test/performance/multikueue/config"
)

func TestBenchmarkEnvironmentDoesNotUseExistingCluster(t *testing.T) {
	testEnv := benchmarkEnvironment("crds", runtime.NewScheme(), apiServerOptions{})
	if testEnv.UseExistingCluster == nil || *testEnv.UseExistingCluster {
		t.Fatal("UseExistingCluster must be explicitly disabled")
	}
}

func TestBenchmarkEnvironmentMinRequestTimeout(t *testing.T) {
	testCases := map[string]struct {
		minRequestTimeout time.Duration
		want              []string
	}{
		"API server default": {},
		"shortened": {
			minRequestTimeout: 90 * time.Second,
			want:              []string{"90"},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			testEnv := benchmarkEnvironment("crds", runtime.NewScheme(), apiServerOptions{minRequestTimeout: tc.minRequestTimeout})
			got := testEnv.ControlPlane.GetAPIServer().Configure().Get("min-request-timeout").Get(nil)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("min-request-timeout (-want,+got):\n%s", diff)
			}
			inflight := testEnv.ControlPlane.GetAPIServer().Configure().Get("max-requests-inflight").Get(nil)
			if diff := cmp.Diff([]string{"5000"}, inflight); diff != "" {
				t.Errorf("max-requests-inflight (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestWaitForManagerReady(t *testing.T) {
	startErr := errors.New("bind failed")

	testCases := map[string]struct {
		synced  bool
		doneErr error
		sendErr bool
		wantErr string
	}{
		"cache synced": {
			synced: true,
		},
		"cache sync failed": {
			wantErr: "wait for worker-1 manager cache sync",
		},
		"start error is preferred over cache sync failure": {
			doneErr: startErr,
			sendErr: true,
			wantErr: "start worker-1 manager: bind failed",
		},
		"manager exited cleanly before cache sync": {
			sendErr: true,
			wantErr: "worker-1 manager exited before cache sync",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			managerRun := &managerRun{
				done: make(chan struct{}),
				err:  tc.doneErr,
			}
			if tc.sendErr {
				close(managerRun.done)
			}

			manager := &testManager{cacheSynced: tc.synced}
			err := waitForManagerReady(t.Context(), "worker-1", manager.waitForCacheSync, managerRun)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("waitForManagerReady() unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("waitForManagerReady() error = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestWaitForManagerReadyReportsStartErrorWithoutWaitingForCacheSync(t *testing.T) {
	managerRun := &managerRun{
		done: make(chan struct{}),
		err:  errors.New("bind failed"),
	}
	close(managerRun.done)

	manager := &testManager{waitForCancellation: true}
	err := waitForManagerReady(t.Context(), "worker-1", manager.waitForCacheSync, managerRun)
	if err == nil || !strings.Contains(err.Error(), "start worker-1 manager: bind failed") {
		t.Fatalf("waitForManagerReady() error = %v, want start error", err)
	}
}

func TestWaitForManagerReadyDoesNotConsumeDoneOnSuccess(t *testing.T) {
	managerErr := errors.New("still running")
	managerRun := &managerRun{done: make(chan struct{})}
	manager := &testManager{cacheSynced: true}
	if err := waitForManagerReady(t.Context(), "worker-1", manager.waitForCacheSync, managerRun); err != nil {
		t.Fatalf("waitForManagerReady() unexpected error: %v", err)
	}

	managerRun.err = managerErr
	close(managerRun.done)
	<-managerRun.done
	if !errors.Is(managerRun.err, managerErr) {
		t.Fatalf("manager error = %v, want %v", managerRun.err, managerErr)
	}
}

func TestStartManagerRunReportsUnexpectedExit(t *testing.T) {
	managerErr := errors.New("manager failed")
	clusterCtx, failClusters := context.WithCancelCause(t.Context())
	defer failClusters(nil)

	manager := &testManager{err: managerErr}
	managerRun := startManagerRun(clusterCtx, "worker-1", manager.start, failClusters)

	select {
	case <-clusterCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("manager exit did not cancel the cluster context")
	}
	if cause := context.Cause(clusterCtx); !errors.Is(cause, managerErr) || !strings.Contains(cause.Error(), "worker-1 manager exited unexpectedly") {
		t.Fatalf("cluster context cause = %v, want worker-1 manager failure", cause)
	}
	<-managerRun.done
	if !errors.Is(managerRun.err, managerErr) {
		t.Fatalf("latched manager error = %v, want %v", managerRun.err, managerErr)
	}
}

func TestStartManagerRunIgnoresExpectedCancellation(t *testing.T) {
	managerCtx, cancelManager := context.WithCancel(t.Context())
	reported := make(chan error, 1)
	manager := &testManager{waitForCancellation: true, reported: reported}
	managerRun := startManagerRun(managerCtx, "worker-1", manager.start, manager.reportUnexpectedExit)

	cancelManager()
	select {
	case <-managerRun.done:
	case <-time.After(time.Second):
		t.Fatal("manager did not stop after cancellation")
	}
	if managerRun.unexpected {
		t.Fatal("expected manager cancellation was reported as an unexpected exit")
	}
	select {
	case err := <-reported:
		t.Fatalf("unexpected manager exit reported: %v", err)
	default:
	}
}

func TestUnexpectedManagerErrorObservesLatchedExit(t *testing.T) {
	managerErr := errors.New("manager failed")
	startupErr := errors.New("start next cluster")
	managerRun := &managerRun{
		done:       make(chan struct{}),
		err:        managerErr,
		unexpected: true,
	}
	close(managerRun.done)

	err := unexpectedManagerError(t.Context(), t.Context(), &benchmarkCluster{
		name:    "worker-1",
		manager: managerRun,
	})
	if !errors.Is(err, managerErr) || !strings.Contains(err.Error(), "worker-1 manager exited unexpectedly") {
		t.Fatalf("unexpectedManagerError() = %v, want worker-1 manager failure", err)
	}

	err = preferUnexpectedManagerError(startupErr, &benchmarkCluster{
		name:    "worker-1",
		manager: managerRun,
	})
	if !errors.Is(err, managerErr) || errors.Is(err, startupErr) {
		t.Fatalf("preferUnexpectedManagerError() = %v, want established manager failure", err)
	}
}

func TestStopErrors(t *testing.T) {
	managerErr := errors.New("manager stop failed")
	envErr := errors.New("control plane stop failed")

	testCases := map[string]struct {
		managerErr error
		envErr     error
		want       []string
	}{
		"neither": {},
		"manager only": {
			managerErr: managerErr,
			want:       []string{"stop worker-1 manager: manager stop failed"},
		},
		"control plane only": {
			envErr: envErr,
			want:   []string{"stop worker-1 control plane: control plane stop failed"},
		},
		"both": {
			managerErr: managerErr,
			envErr:     envErr,
			want: []string{
				"stop worker-1 manager: manager stop failed",
				"stop worker-1 control plane: control plane stop failed",
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			err := stopErrors("worker-1", tc.managerErr, tc.envErr)
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatalf("stopErrors() unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("stopErrors() returned no error")
			}
			got := err.Error()
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("stopErrors() error %q does not contain %q", got, want)
				}
			}
		})
	}
}

func TestManagerControllersRequireWorkerClientConfiguration(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.MultiKueueReuseClientConnectionConfigForWorkers, false)
	err := setupManagerControllers("kueue-system", configuration.Config{})(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), string(features.MultiKueueReuseClientConnectionConfigForWorkers)) {
		t.Fatalf("setupManagerControllers() error = %v, want disabled worker-client configuration gate", err)
	}
}

type testManager struct {
	cacheSynced         bool
	waitForCancellation bool
	err                 error
	reported            chan<- error
}

func (m *testManager) waitForCacheSync(ctx context.Context) bool {
	if m.waitForCancellation {
		<-ctx.Done()
	}
	return m.cacheSynced
}

func (m *testManager) start(ctx context.Context) error {
	if m.waitForCancellation {
		<-ctx.Done()
	}
	return m.err
}

func (m *testManager) reportUnexpectedExit(err error) {
	m.reported <- err
}
