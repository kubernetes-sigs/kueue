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

package multikueue

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/component-base/featuregate"
	"k8s.io/utils/clock"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	inventoryv1alpha2 "sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	utilwait "sigs.k8s.io/kueue/pkg/util/wait"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	errInvalidConfig             = errors.New("invalid kubeconfig")
	errCannotWatch               = errors.New("client cannot watch")
	errUnsupportedAccessProvider = errors.New("unsupported access provider")
)

const (
	TestNamespace = "ns"
)

func getClientBuilder(ctx context.Context) *fake.ClientBuilder {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(kueue.AddToScheme(scheme))
	utilruntime.Must(kueuealpha.AddToScheme(scheme))
	utilruntime.Must(inventoryv1alpha2.AddToScheme(scheme))

	utilruntime.Must(jobs.NewIntegrationManager().ForEachIntegration(func(_ string, cb jobframework.IntegrationCallbacks) error {
		if cb.MultiKueueAdapter != nil && cb.AddToScheme != nil {
			return cb.AddToScheme(scheme)
		}
		return nil
	}))

	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(utiltesting.MakeNamespace(TestNamespace))
	utilruntime.Must(indexer.Setup(ctx, utiltesting.AsIndexer(builder)))
	utilruntime.Must(SetupIndexer(ctx, utiltesting.AsIndexer(builder), TestNamespace))
	return builder
}

func fakeClientBuilder(ctx context.Context) func(context.Context, *clientConfig, client.Options) (SelectivelyCachingClient, error) {
	return func(builderCtx context.Context, config *clientConfig, options client.Options) (SelectivelyCachingClient, error) {
		kubeconfig := config.Kubeconfig
		if strings.Contains(string(kubeconfig), "invalid") {
			return nil, errInvalidConfig
		}
		b := getClientBuilder(ctx)
		b = b.WithInterceptorFuncs(interceptor.Funcs{
			Watch: func(ctx context.Context, client client.WithWatch, obj client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
				if strings.Contains(string(kubeconfig), "nowatch") {
					return nil, errCannotWatch
				}
				if _, isJobList := obj.(*batchv1.JobList); isJobList && strings.Contains(string(kubeconfig), "nojobwatch") {
					return nil, errCannotWatch
				}
				return client.Watch(ctx, obj, opts...)
			},
		})
		return NewNeverCachingClient(b.Build()), nil
	}
}

func newTestClient(ctx context.Context, kubeconfig []byte, restConfig *rest.Config, watchCancel func()) *remoteClient {
	b := getClientBuilder(ctx)
	localClient := b.Build()
	ret := &remoteClient{
		config:      &clientConfig{Kubeconfig: kubeconfig, RestConfig: restConfig},
		localClient: localClient,
		watchCancel: watchCancel,
		clock:       clock.RealClock{},

		builderOverride: fakeClientBuilder(ctx),
	}
	// Match newRemoteClient's initial state: a client that has never connected still records
	// the loss from creation, so connState never sits in the illegal disconnected/nil combination.
	ret.connState.markDisconnected(ret.clock.Now())
	return ret
}

type testMultiKueueWatcher struct {
	emptyList      client.ObjectList
	onWorkloadKeys func()
}

type testMultiKueueAdapter struct {
	jobframework.MultiKueueAdapter
	testMultiKueueWatcher
}

type testWatch struct {
	result   chan watch.Event
	stopped  chan struct{}
	onStop   func()
	stopOnce sync.Once
}

func (w *testWatch) Stop() {
	w.stopOnce.Do(func() {
		close(w.stopped)
		w.onStop()
	})
}

func (w *testWatch) ResultChan() <-chan watch.Event {
	return w.result
}

func (w *testMultiKueueWatcher) GetEmptyList() client.ObjectList {
	return w.emptyList
}

func (w *testMultiKueueWatcher) WorkloadKeysFor(runtime.Object) ([]types.NamespacedName, error) {
	if w.onWorkloadKeys != nil {
		w.onWorkloadKeys()
	}
	return nil, nil
}

func setReconnectState(rc *remoteClient, a uint) *remoteClient {
	rc.failedConnAttempts = a
	return rc
}

func makeTestSecret(name string, kubeconfig string) corev1.Secret {
	return *utiltesting.MakeSecret(name, TestNamespace).Data(kueue.MultiKueueConfigSecretKey, []byte(kubeconfig)).Obj()
}

type testClusterProfileAccessProvider struct {
	supportedProviders map[string]bool
}

func (t *testClusterProfileAccessProvider) BuildConfigFromCP(clusterprofile *inventoryv1alpha2.ClusterProfile) (*rest.Config, error) {
	for _, provider := range clusterprofile.Status.AccessProviders {
		if t.supportedProviders[provider.Name] {
			if strings.Contains(clusterprofile.Name, "invalid") {
				return testRestConfigInvalid(), nil
			}
			return testRestConfig(), nil
		}
	}
	return nil, errUnsupportedAccessProvider
}

func testRestConfig() *rest.Config {
	return &rest.Config{
		Host: "https://10.10.10.10",
		ExecProvider: &clientcmdapi.ExecConfig{
			APIVersion: "v1",
			Command:    "/test-command",
		},
	}
}

func testRestConfigInvalid() *rest.Config {
	return &rest.Config{
		Host:            "invalid-host",
		BearerTokenFile: "/path/to/file",
	}
}

func makeTestClusterProfile(name string, providerName string) inventoryv1alpha2.ClusterProfile {
	return inventoryv1alpha2.ClusterProfile{
		Name:      name,
		Namespace: TestNamespace,
		Status: inventoryv1alpha2.ClusterProfileStatus{
			AccessProviders: []inventoryv1alpha2.AccessProvider{
				{
					Name: providerName,
				},
			},
		},
	}
}

func kubeconfigBase(user string) *utiltesting.TestKubeconfigWrapper {
	return utiltesting.NewTestKubeConfigWrapper().
		Cluster("test", "https://10.10.10.10", []byte{'-', '-', '-', '-', '-'}).
		User(user, nil, nil).
		Context("test-context", "test", user).
		CurrentContext("test-context")
}

func testKubeconfig(user string) string {
	kubeconfig, _ := kubeconfigBase(user).
		TokenAuthInfo(user, "FAKE-TOKEN-123456").
		Build()
	return string(kubeconfig)
}

func testKubeconfigInsecure(user string, tokenFile *string) string {
	kubeconfig, _ := kubeconfigBase(user).
		TokenFileAuthInfo(user, *tokenFile).
		Build()
	return string(kubeconfig)
}

func TestUpdateConfig(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	cancelCalledCount := 0
	cancelCalled := func() { cancelCalledCount++ }
	validKubeconfigLocation := filepath.Join(t.TempDir(), "worker1KubeConfig")

	cases := map[string]struct {
		reconcileFor     string
		remoteClients    map[string]*remoteClient
		clusters         []kueue.MultiKueueCluster
		cachedClusters   []kueue.MultiKueueCluster
		secrets          []corev1.Secret
		clusterprofiles  []inventoryv1alpha2.ClusterProfile
		cpAccessProvider clusterProfileAccessProvider

		wantRemoteClients             map[string]*remoteClient
		wantClusters                  []kueue.MultiKueueCluster
		wantRequeueAfter              time.Duration
		wantCancelCalled              int
		wantErr                       error
		wantEvents                    []utiltesting.EventRecord
		overrideKubeConfigPrefix      bool
		multiKueueSafePathFeatureGate bool
		clusterProfileAPINotServed    bool
		disableClusterProfileGate     bool
	}{
		"new valid client is added": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfig("worker1")),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionTrue, "Active", "Connected", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte(testKubeconfig("worker1")), nil, nil),
			},
		},
		"update client with valid secret config": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfig("worker1")),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte(testKubeconfig("worker1 old kubeconfig")), nil, cancelCalled),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionTrue, "Active", "Connected", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": {
					config: &clientConfig{
						Kubeconfig: []byte(testKubeconfig("worker1")),
					},
				},
			},
			wantCancelCalled: 1,
		},
		"update client with valid path config": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.PathLocationType, validKubeconfigLocation).
					Generation(1).
					Obj(),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte(testKubeconfig("worker1 old kubeconfig")), nil, cancelCalled),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.PathLocationType, validKubeconfigLocation).
					Active(metav1.ConditionTrue, "Active", "Connected", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte(testKubeconfig("worker1")), nil, nil),
			},
			wantCancelCalled:              1,
			overrideKubeConfigPrefix:      true,
			multiKueueSafePathFeatureGate: true,
		},
		"update client with invalid secret config": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfig("invalid")),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte("worker1 old kubeconfig"), nil, cancelCalled),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": setReconnectState(newTestClient(ctx, []byte(testKubeconfig("invalid")), nil, nil), 1),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "ClientConnectionFailed", "invalid kubeconfig; connection attempts: 1", 1).
					Generation(1).
					Obj(),
			},
			wantRequeueAfter: 5 * time.Second,
			wantCancelCalled: 1,
		},
		"update client with invalid path config": {
			reconcileFor:                  "worker1",
			multiKueueSafePathFeatureGate: true,
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.PathLocationType, "").
					Generation(1).
					Obj(),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte("worker1 old kubeconfig"), nil, cancelCalled),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.PathLocationType, "").
					Active(metav1.ConditionFalse, "BadKubeConfig", "load client config failed: kubeconfig path must not be empty", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte("worker1 old kubeconfig"), nil, nil),
			},
			wantCancelCalled: 1,
			wantErr:          errKubeConfigPathEmpty,
		},
		"missing cluster is removed": {
			reconcileFor: "worker2",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte("worker1 kubeconfig"), nil, cancelCalled),
				"worker2": newTestClient(ctx, []byte("worker2 kubeconfig"), nil, cancelCalled),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": {
					config: &clientConfig{
						Kubeconfig: []byte("worker1 kubeconfig"),
					},
				},
			},
			wantCancelCalled: 1,
		},
		"update client config, nowatch": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfig("nowatch")),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte("worker1 old kubeconfig"), nil, cancelCalled),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": setReconnectState(newTestClient(ctx, []byte(testKubeconfig("nowatch")), nil, nil), 1),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "ClientConnectionFailed", "client cannot watch; connection attempts: 1", 1).
					Generation(1).
					Obj(),
			},
			wantRequeueAfter: 5 * time.Second,
			wantCancelCalled: 1,
		},
		"update client config, nowatch 3rd try": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "ClientConnectionFailed", "client cannot watch", 1).
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfig("nowatch")),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": setReconnectState(newTestClient(ctx, []byte(testKubeconfig("nowatch")), nil, cancelCalled), 2),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": setReconnectState(newTestClient(ctx, []byte(testKubeconfig("nowatch")), nil, nil), 3),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "ClientConnectionFailed", "client cannot watch; connection attempts: 3", 1).
					Generation(1).
					Obj(),
			},
			wantRequeueAfter: 20 * time.Second,
			wantCancelCalled: 1,
		},
		"update client config, no watch for the job kind": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfig("nojobwatch")),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte(testKubeconfig("nojobwatch")), nil, nil),
			},
			// Reconcile again when the failing job watch reaches workerLostTimeout.
			wantRequeueAfter: defaultWorkerLostTimeout,
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionTrue, "Active", "Connected", 1).
					Generation(1).
					Obj(),
			},
		},
		"failed attempts are set to 0 on successful connection": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "ClientConnectionFailed", "client cannot watch", 1).
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfig("good_user")),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": setReconnectState(newTestClient(ctx, []byte(testKubeconfig("nowatch")), nil, cancelCalled), 5),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte(testKubeconfig("good_user")), nil, nil),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionTrue, "Active", "Connected", 1).
					Generation(1).
					Obj(),
			},
			wantCancelCalled: 1,
		},
		"failed attempts are set to 0 on config change": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "ClientConnectionFailed", "client cannot watch", 1).
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfig("invalid")),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": setReconnectState(newTestClient(ctx, []byte("nowatch"), nil, cancelCalled), 5),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": setReconnectState(newTestClient(ctx, []byte(testKubeconfig("invalid")), nil, nil), 1),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "ClientConnectionFailed", "invalid kubeconfig; connection attempts: 1", 1).
					Generation(1).
					Obj(),
			},
			wantRequeueAfter: 5 * time.Second,
			wantCancelCalled: 1,
		},
		"failed due to insecure kubeconfig": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfigInsecure("worker1", new("/path/to/tokenfile"))),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "InsecureKubeConfig", "load client config failed: tokenFile is not allowed", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": {},
			},
			wantErr: errTokenFileNotAllowed,
		},
		"missing kubeconfig secret": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "BadKubeConfig", `load client config failed: secrets "worker1" not found`, 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": {},
			},
		},
		"remove client with invalid kubeconfig": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{
				makeTestSecret("worker1", testKubeconfigInsecure("worker1", new("/path/to/tokenfile"))),
			},
			remoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte("worker1 old kubeconfig"), nil, cancelCalled),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.SecretLocationType, "worker1").
					Active(metav1.ConditionFalse, "InsecureKubeConfig", "load client config failed: tokenFile is not allowed", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte("worker1 old kubeconfig"), nil, nil),
			},
			wantCancelCalled: 1,
			wantErr:          errTokenFileNotAllowed,
		},
		"use cluster profile": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{},
			clusterprofiles: []inventoryv1alpha2.ClusterProfile{
				makeTestClusterProfile("worker1", "accessProvider1"),
			},
			cpAccessProvider: &testClusterProfileAccessProvider{
				supportedProviders: map[string]bool{
					"accessProvider1": true,
				},
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Active(metav1.ConditionTrue, "Active", "Connected", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": {
					config: &clientConfig{
						RestConfig: testRestConfig(),
					},
				},
			},
		},
		"unsupported access provider": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{},
			clusterprofiles: []inventoryv1alpha2.ClusterProfile{
				makeTestClusterProfile("worker1", "accessProvider1"),
			},
			cpAccessProvider: &testClusterProfileAccessProvider{
				supportedProviders: map[string]bool{},
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Active(metav1.ConditionFalse, "BadClusterProfile", "load client config failed: unsupported access provider", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": {},
			},
			wantErr: errUnsupportedAccessProvider,
		},
		"cluster profile not found": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{},
			clusterprofiles: []inventoryv1alpha2.ClusterProfile{
				makeTestClusterProfile("worker2", "accessProvider2"),
			},
			cpAccessProvider: &testClusterProfileAccessProvider{
				supportedProviders: map[string]bool{},
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Active(metav1.ConditionFalse, "BadClusterProfile", `load client config failed: clusterprofiles.multicluster.x-k8s.io "worker1" not found`, 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": {},
			},
			wantErr: nil,
		},
		"cluster profile feature gate disabled": {
			reconcileFor:              "worker1",
			disableClusterProfileGate: true,
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{},
			cpAccessProvider: &testClusterProfileAccessProvider{
				supportedProviders: map[string]bool{},
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Active(metav1.ConditionFalse, "MultiKueueClusterProfileFeatureDisabled", "load client config failed: MultiKueueClusterProfile feature gate is disabled", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": {},
			},
			wantErr: errClusterProfileGateDisabled,
		},
		"cluster profile API not served yet": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Generation(1).
					Obj(),
			},
			clusterprofiles: []inventoryv1alpha2.ClusterProfile{
				makeTestClusterProfile("worker1", "accessProvider1"),
			},
			cpAccessProvider: &testClusterProfileAccessProvider{
				supportedProviders: map[string]bool{
					"accessProvider1": true,
				},
			},
			clusterProfileAPINotServed: true,
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Active(metav1.ConditionFalse, "BadClusterProfile", "load client config failed: the ClusterProfile API is not served", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": {},
			},
			wantErr: errClusterProfileAPINotServed,
		},
		"path with feature gate off emits deprecation warning": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.PathLocationType, validKubeconfigLocation).
					Generation(1).
					Obj(),
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					KubeConfig(kueue.PathLocationType, validKubeconfigLocation).
					Active(metav1.ConditionTrue, "Active", "Connected", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"worker1": newTestClient(ctx, []byte(testKubeconfig("worker1")), nil, nil),
			},
			multiKueueSafePathFeatureGate: false,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "worker1"},
					EventType: "Warning",
					Reason:    "DeprecatedPathUsage",
					Message:   "Using locationType=Path without MultiKueueKubeConfigPathValidation feature gate is deprecated and will be removed in a future release. Enable the MultiKueueKubeConfigPathValidation feature gate and place kubeconfig files under /etc/multikueue/kubeconfigs/.",
				},
			},
		},
		"invalid rest config from cluster profile": {
			reconcileFor: "invalid",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("invalid").
					ClusterProfile("invalid").
					Generation(1).
					Obj(),
			},
			secrets: []corev1.Secret{},
			clusterprofiles: []inventoryv1alpha2.ClusterProfile{
				makeTestClusterProfile("invalid", "accessProvider1"),
			},
			cpAccessProvider: &testClusterProfileAccessProvider{
				supportedProviders: map[string]bool{
					"accessProvider1": true,
				},
			},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("invalid").
					ClusterProfile("invalid").
					Active(metav1.ConditionFalse, "BadRestConfig", "load client config failed: bearerTokenFile is not allowed", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{
				"invalid": {},
			},
			wantErr: errBearerTokenFileNotAllowed,
		},
		"stale cached status matching the new condition is not skipped": {
			reconcileFor: "worker1",
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Active(metav1.ConditionFalse, "BadClusterProfile", "load client config failed: no access provider configured", 1).
					Generation(1).
					Obj(),
			},
			cachedClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Active(metav1.ConditionFalse, "BadClusterProfile", `load client config failed: clusterprofiles.multicluster.x-k8s.io "worker1" not found`, 1).
					Generation(1).
					ResourceVersion("1").
					Obj(),
			},
			cpAccessProvider: &testClusterProfileAccessProvider{supportedProviders: map[string]bool{}},
			wantClusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					ClusterProfile("worker1").
					Active(metav1.ConditionFalse, "BadClusterProfile", "load client config failed: no access provider configured", 1).
					Generation(1).
					Obj(),
			},
			wantRemoteClients: map[string]*remoteClient{"worker1": {}},
			wantErr:           errStatusUpdateFailed,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := getClientBuilder(ctx)
			builder = builder.WithLists(&kueue.MultiKueueClusterList{Items: tc.clusters})
			builder = builder.WithLists(&corev1.SecretList{Items: tc.secrets})
			builder = builder.WithLists(&inventoryv1alpha2.ClusterProfileList{Items: tc.clusterprofiles})
			builder = builder.WithStatusSubresource(slices.Map(tc.clusters, func(c *kueue.MultiKueueCluster) client.Object { return c })...)
			builder = builder.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if mkc, isMKC := obj.(*kueue.MultiKueueCluster); isMKC {
						for i := range tc.cachedClusters {
							if tc.cachedClusters[i].Name == key.Name {
								tc.cachedClusters[i].DeepCopyInto(mkc)
								return nil
							}
						}
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			})
			c := builder.Build()

			adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
			recorder := &utiltesting.EventRecorder{}
			reconciler := newClustersReconciler(c, TestNamespace,
				withAdapters(adapters),
				withClusterProfileAccessProvider(tc.cpAccessProvider),
				withEventRecorder(recorder),
				withClusterProfileCRDPresent(!tc.clusterProfileAPINotServed),
			)

			reconciler.rootContext = ctx

			if len(tc.remoteClients) > 0 {
				reconciler.remoteClients = tc.remoteClients
			}
			reconciler.builderOverride = fakeClientBuilder(ctx)

			t.Cleanup(func() {
				for _, rc := range reconciler.remoteClients {
					rc.StopWatchers()
				}
			})

			features.SetFeatureGateDuringTest(t, features.MultiKueueKubeConfigPathValidation, tc.multiKueueSafePathFeatureGate)

			if tc.overrideKubeConfigPrefix {
				// Override the hardcoded prefix for testing with temp dirs.
				reconciler.kubeConfigPathPrefix = filepath.Dir(validKubeconfigLocation)
			}

			features.SetFeatureGateDuringTest(t, features.MultiKueueClusterProfile, !tc.disableClusterProfileGate)

			// Create test kubeconfig file for path location type
			if tc.clusters != nil && tc.clusters[0].Spec.ClusterSource.KubeConfig != nil && tc.clusters[0].Spec.ClusterSource.KubeConfig.LocationType == kueue.PathLocationType &&
				tc.clusters[0].Spec.ClusterSource.KubeConfig.Location != "" {
				kubeconfigBytes := testKubeconfig("worker1")
				if err := os.WriteFile(tc.clusters[0].Spec.ClusterSource.KubeConfig.Location, []byte(kubeconfigBytes), 0666); err != nil {
					t.Errorf("Failed to create test file (%s): %v", tc.clusters[0].Spec.ClusterSource.KubeConfig.Location, err)
				}
			}

			cancelCalledCount = 0
			res, gotErr := reconciler.Reconcile(ctx, reconcile.Request{Name: tc.reconcileFor})
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected reconcile error (-want/+got):\n%s", diff)
			}

			// The requeue for a failing adapter watch is measured on the real clock, so allow for the test's run time.
			if diff := cmp.Diff(tc.wantRequeueAfter, res.RequeueAfter, cmp.Comparer(func(a, b time.Duration) bool {
				return (a - b).Abs() < time.Second
			})); diff != "" {
				t.Errorf("unexpected requeue after (-want/+got):\n%s", diff)
			}

			if tc.wantCancelCalled != cancelCalledCount {
				t.Errorf("unexpected watch cancel call count want: %d,  got: %d", tc.wantCancelCalled, cancelCalledCount)
			}

			lst := &kueue.MultiKueueClusterList{}
			gotErr = c.List(ctx, lst)
			if gotErr != nil {
				t.Errorf("unexpected list clusters error: %s", gotErr)
			}

			// The next-retry timestamp in the Active message is derived from the wall
			// clock, so strip it before comparing; TestActiveConditionSurfacesBackoff
			// asserts the full message (including the timestamp) deterministically.
			for i := range lst.Items {
				if cond := apimeta.FindStatusCondition(lst.Items[i].Status.Conditions, kueue.MultiKueueClusterActive); cond != nil {
					if idx := strings.Index(cond.Message, ", next connection attempt: "); idx != -1 {
						cond.Message = cond.Message[:idx]
					}
				}
			}

			if diff := cmp.Diff(tc.wantClusters, lst.Items, cmpopts.EquateEmpty(),
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
				cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); diff != "" {
				t.Errorf("unexpected clusters (-want/+got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantRemoteClients, reconciler.remoteClients, cmpopts.EquateEmpty(),
				cmp.Comparer(func(a, b *remoteClient) bool {
					if a.failedConnAttempts != b.failedConnAttempts {
						return false
					}
					if a.config == nil || b.config == nil {
						return a.config == b.config
					}
					if string(a.config.Kubeconfig) != string(b.config.Kubeconfig) {
						return false
					}
					if cmp.Diff(a.config.RestConfig, b.config.RestConfig) != "" {
						return false
					}
					return true
				})); diff != "" {
				t.Errorf("unexpected controllers (-want/+got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents); diff != "" {
				t.Errorf("unexpected events (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestReconnectBackoff(t *testing.T) {
	now := time.Now()

	type step struct {
		advance            time.Duration
		wantBuildCalls     int
		wantFailedAttempts uint
		wantRequeueAfter   time.Duration
	}

	cases := map[string]struct {
		kubeconfig string
		steps      []step
	}{
		"double reconcile within backoff window does not advance attempts": {
			kubeconfig: testKubeconfig("nowatch"),
			steps: []step{
				{advance: 0, wantBuildCalls: 1, wantFailedAttempts: 1, wantRequeueAfter: 5 * time.Second},
				{advance: 0, wantBuildCalls: 0, wantFailedAttempts: 1, wantRequeueAfter: 5 * time.Second},
				{advance: 2 * time.Second, wantBuildCalls: 0, wantFailedAttempts: 1, wantRequeueAfter: 3 * time.Second},
			},
		},
		"backoff progresses once window elapses": {
			kubeconfig: testKubeconfig("nowatch"),
			steps: []step{
				{advance: 0, wantBuildCalls: 1, wantFailedAttempts: 1, wantRequeueAfter: 5 * time.Second},
				{advance: 5 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 2, wantRequeueAfter: 10 * time.Second},
				{advance: 10 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 3, wantRequeueAfter: 20 * time.Second},
			},
		},
		"deferred reconciles between failures do not consume backoff slots": {
			kubeconfig: testKubeconfig("nowatch"),
			steps: []step{
				{advance: 0, wantBuildCalls: 1, wantFailedAttempts: 1, wantRequeueAfter: 5 * time.Second},
				{advance: 0, wantBuildCalls: 0, wantFailedAttempts: 1, wantRequeueAfter: 5 * time.Second},
				{advance: 5 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 2, wantRequeueAfter: 10 * time.Second},
				{advance: 0, wantBuildCalls: 0, wantFailedAttempts: 2, wantRequeueAfter: 10 * time.Second},
				{advance: 10 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 3, wantRequeueAfter: 20 * time.Second},
			},
		},
		"backoff saturates at retryMaxSteps": {
			kubeconfig: testKubeconfig("nowatch"),
			steps: []step{
				{advance: 0, wantBuildCalls: 1, wantFailedAttempts: 1, wantRequeueAfter: 5 * time.Second},
				{advance: 5 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 2, wantRequeueAfter: 10 * time.Second},
				{advance: 10 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 3, wantRequeueAfter: 20 * time.Second},
				{advance: 20 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 4, wantRequeueAfter: 40 * time.Second},
				{advance: 40 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 5, wantRequeueAfter: 80 * time.Second},
				{advance: 80 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 6, wantRequeueAfter: 160 * time.Second},
				{advance: 160 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 7, wantRequeueAfter: 320 * time.Second},
				{advance: 320 * time.Second, wantBuildCalls: 1, wantFailedAttempts: 8, wantRequeueAfter: 320 * time.Second},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			fc := testingclock.NewFakeClock(now)

			cluster := utiltestingapi.MakeMultiKueueCluster("worker1").
				KubeConfig(kueue.SecretLocationType, "worker1").
				Generation(1).
				Obj()
			secret := makeTestSecret("worker1", tc.kubeconfig)

			builder := getClientBuilder(ctx)
			builder = builder.WithObjects(cluster, &secret)
			builder = builder.WithStatusSubresource(&kueue.MultiKueueCluster{})
			c := builder.Build()

			adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
			recorder := &utiltesting.EventRecorder{}
			reconciler := newClustersReconciler(c, TestNamespace,
				withAdapters(adapters),
				withClusterProfileAccessProvider(&testClusterProfileAccessProvider{}),
				withEventRecorder(recorder),
			)
			reconciler.rootContext = ctx

			var buildCalls int
			inner := fakeClientBuilder(ctx)
			reconciler.builderOverride = func(builderCtx context.Context, cfg *clientConfig, opts client.Options) (SelectivelyCachingClient, error) {
				buildCalls++
				return inner(builderCtx, cfg, opts)
			}

			rc := newRemoteClient(c, reconciler.wlUpdateCh, reconciler.watchEndedCh, reconciler.cqUpdateCh, defaultOrigin, "worker1", adapters)
			rc.clock = fc
			rc.builderOverride = reconciler.builderOverride
			reconciler.remoteClients["worker1"] = rc
			t.Cleanup(rc.StopWatchers)

			req := reconcile.Request{Name: "worker1"}

			for i, s := range tc.steps {
				fc.Step(s.advance)
				before := buildCalls
				res, err := reconciler.Reconcile(ctx, req)
				if err != nil {
					t.Fatalf("step %d: unexpected reconcile error: %v", i, err)
				}
				if got := buildCalls - before; got != s.wantBuildCalls {
					t.Errorf("step %d: builder invocations: want %d, got %d", i, s.wantBuildCalls, got)
				}
				if rc.failedConnAttempts != s.wantFailedAttempts {
					t.Errorf("step %d: failedConnAttempts: want %d, got %d", i, s.wantFailedAttempts, rc.failedConnAttempts)
				}
				if res.RequeueAfter != s.wantRequeueAfter {
					t.Errorf("step %d: RequeueAfter: want %v, got %v", i, s.wantRequeueAfter, res.RequeueAfter)
				}
			}
		})
	}
}

func TestDisconnectedClientReconnectsWithSameConfig(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	kubeconfig := testKubeconfig("worker1")

	cluster := utiltestingapi.MakeMultiKueueCluster("worker1").
		KubeConfig(kueue.SecretLocationType, "worker1").
		Active(metav1.ConditionFalse, "BadKubeConfig", "load client config failed", 1).
		Generation(1).
		Obj()
	secret := makeTestSecret("worker1", kubeconfig)

	builder := getClientBuilder(ctx)
	builder = builder.WithObjects(cluster, &secret)
	builder = builder.WithStatusSubresource(&kueue.MultiKueueCluster{})
	c := builder.Build()

	adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
	recorder := &utiltesting.EventRecorder{}
	reconciler := newClustersReconciler(c, TestNamespace,
		withAdapters(adapters),
		withClusterProfileAccessProvider(&testClusterProfileAccessProvider{}),
		withEventRecorder(recorder),
	)
	reconciler.rootContext = ctx

	var buildCalls int
	inner := fakeClientBuilder(ctx)
	reconciler.builderOverride = func(builderCtx context.Context, cfg *clientConfig, opts client.Options) (SelectivelyCachingClient, error) {
		buildCalls++
		return inner(builderCtx, cfg, opts)
	}

	rc := newTestClient(ctx, []byte(kubeconfig), nil, nil)
	rc.builderOverride = reconciler.builderOverride
	reconciler.remoteClients["worker1"] = rc
	defer rc.StopWatchers()

	_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: "worker1"})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if buildCalls != 1 {
		t.Fatalf("builder invocations: want 1, got %d", buildCalls)
	}
	if !rc.connState.isConnected() {
		t.Errorf("expected state to be connected")
	}
}

// queueCacheTestClient registers cache event handlers at once, except for the type of neverSyncs:
// that registration waits until its context ends, like a cache that never syncs.
type queueCacheTestClient struct {
	client.WithWatch
	neverSyncs client.Object
}

func (c *queueCacheTestClient) AddCacheEventHandler(ctx context.Context, obj client.Object, _ toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	if c.neverSyncs == nil || reflect.TypeOf(obj) != reflect.TypeOf(c.neverSyncs) {
		return nil, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestReconnectWaitsForQueueCachesWithTimeout(t *testing.T) {
	errWorkloadWatch := errors.New("workload watch failed")
	cases := map[string]struct {
		neverSyncs         client.Object
		workloadWatchErr   error
		wantErr            error
		wantRetryAfter     *time.Duration
		wantConnected      bool
		wantFailedAttempts uint
		wantWatchStopped   bool
		wantCacheStopped   bool
	}{
		"queue caches sync": {
			wantConnected: true,
		},
		"ClusterQueue cache never syncs": {
			neverSyncs:         &kueue.ClusterQueue{},
			wantErr:            context.DeadlineExceeded,
			wantRetryAfter:     new(retryAfter(1)),
			wantFailedAttempts: 1,
			wantWatchStopped:   true,
			wantCacheStopped:   true,
		},
		"LocalQueue cache never syncs": {
			neverSyncs:         &kueue.LocalQueue{},
			wantErr:            context.DeadlineExceeded,
			wantRetryAfter:     new(retryAfter(1)),
			wantFailedAttempts: 1,
			wantWatchStopped:   true,
			wantCacheStopped:   true,
		},
		"Workload watch fails": {
			workloadWatchErr:   errWorkloadWatch,
			wantErr:            errWorkloadWatch,
			wantRetryAfter:     new(retryAfter(1)),
			wantFailedAttempts: 1,
			wantCacheStopped:   true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.DQOMultiKueueCapacityProvider, true)
			ctx, _ := utiltesting.ContextWithLog(t)
			defaultEstablishBackoff := establishBackoff
			establishBackoff = utilwait.NewBackoff(100*time.Millisecond, time.Second, 2, 0)
			t.Cleanup(func() { establishBackoff = defaultEstablishBackoff })

			rc := newTestClient(ctx, []byte(testKubeconfig("worker1")), nil, nil)
			workloadWatch := watch.NewFake()
			var cacheDone <-chan struct{}
			rc.builderOverride = func(builderCtx context.Context, _ *clientConfig, _ client.Options) (SelectivelyCachingClient, error) {
				cacheDone = builderCtx.Done()
				remoteClient := getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
					Watch: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) (watch.Interface, error) {
						if tc.workloadWatchErr != nil {
							return nil, tc.workloadWatchErr
						}
						return workloadWatch, nil
					},
				}).Build()
				return &queueCacheTestClient{WithWatch: remoteClient, neverSyncs: tc.neverSyncs}, nil
			}
			t.Cleanup(rc.StopWatchers)

			type result struct {
				retryAfter *time.Duration
				err        error
			}
			resultCh := make(chan result, 1)
			go func() {
				_, retryAfter, err := rc.updateConfigAndRefreshWatchers(ctx, rc.config)
				resultCh <- result{retryAfter: retryAfter, err: err}
			}()

			var got result
			select {
			case got = <-resultCh:
			case <-time.After(5 * time.Second):
				t.Fatal("the reconnect did not return")
			}
			if diff := cmp.Diff(tc.wantErr, got.err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantRetryAfter, got.retryAfter); diff != "" {
				t.Errorf("unexpected retry interval (-want/+got):\n%s", diff)
			}
			if connected := rc.connState.isConnected(); connected != tc.wantConnected {
				t.Errorf("connected: want %v, got %v", tc.wantConnected, connected)
			}
			if diff := cmp.Diff(tc.wantFailedAttempts, rc.getFailedConnAttempts()); diff != "" {
				t.Errorf("unexpected failedConnAttempts (-want/+got):\n%s", diff)
			}
			if stopped := workloadWatch.IsStopped(); stopped != tc.wantWatchStopped {
				t.Errorf("Workload watch stopped: want %v, got %v", tc.wantWatchStopped, stopped)
			}
			cacheStopped := false
			select {
			case <-cacheDone:
				cacheStopped = true
			default:
			}
			if cacheStopped != tc.wantCacheStopped {
				t.Errorf("remote cache stopped: want %v, got %v", tc.wantCacheStopped, cacheStopped)
			}
		})
	}
}

func TestReconnectBoundsStalledDiscovery(t *testing.T) {
	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
	}{
		"discovery stalls while the client is built": {
			featureGates: map[featuregate.Feature]bool{features.DQOMultiKueueCapacityProvider: true},
		},
		"discovery stalls while the Workload watch is opened": {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			defaultEstablishBackoff, defaultDiscoveryTimeout := establishBackoff, remoteDiscoveryTimeout
			establishBackoff = utilwait.NewBackoff(2*time.Second, 10*time.Second, 2, 0)
			remoteDiscoveryTimeout = 200 * time.Millisecond
			t.Cleanup(func() {
				establishBackoff = defaultEstablishBackoff
				remoteDiscoveryTimeout = defaultDiscoveryTimeout
			})

			// The fake worker API server holds every request that arrives while stalled, without
			// answering it, until the client gives up. After that it serves discovery, empty lists
			// and watches that stay open.
			var stalled atomic.Bool
			stalled.Store(true)
			release := make(chan struct{})
			gv := kueue.SchemeGroupVersion.String()
			kinds := map[string]string{"workloads": "Workload", "localqueues": "LocalQueue", "clusterqueues": "ClusterQueue"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stalled.Load() {
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api":
					fmt.Fprint(w, `{"kind":"APIVersions","versions":["v1"]}`)
				case "/apis":
					fmt.Fprintf(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":%q,"versions":[{"groupVersion":%q,"version":%q}],"preferredVersion":{"groupVersion":%q,"version":%q}}]}`,
						kueue.SchemeGroupVersion.Group, gv, kueue.SchemeGroupVersion.Version, gv, kueue.SchemeGroupVersion.Version)
				case "/apis/" + gv:
					fmt.Fprintf(w, `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":%q,"resources":[`+
						`{"name":"workloads","namespaced":true,"kind":"Workload","verbs":["list","watch"]},`+
						`{"name":"localqueues","namespaced":true,"kind":"LocalQueue","verbs":["list","watch"]},`+
						`{"name":"clusterqueues","namespaced":false,"kind":"ClusterQueue","verbs":["list","watch"]}]}`, gv)
				default:
					kind, found := kinds[path.Base(r.URL.Path)]
					if !found {
						http.NotFound(w, r)
						return
					}
					if r.URL.Query().Get("watch") != "true" {
						fmt.Fprintf(w, `{"kind":%q,"apiVersion":%q,"metadata":{"resourceVersion":"1"},"items":[]}`, kind+"List", gv)
						return
					}
					if r.URL.Query().Get("sendInitialEvents") == "true" {
						fmt.Fprintf(w, `{"type":"BOOKMARK","object":{"kind":%q,"apiVersion":%q,"metadata":{"resourceVersion":"1","annotations":{%q:"true"}}}}`+"\n",
							kind, gv, metav1.InitialEventsAnnotationKey)
					}
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-release:
					}
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })

			rc := newTestClient(ctx, nil, &rest.Config{Host: server.URL}, nil)
			rc.builderOverride = nil
			fakeClock := testingclock.NewFakeClock(time.Now())
			rc.clock = fakeClock
			t.Cleanup(rc.StopWatchers)

			type result struct {
				retryAfter *time.Duration
				err        error
			}
			results := make(chan result, 2)
			recovered := make(chan struct{})
			go func() {
				_, retryAfter, err := rc.updateConfigAndRefreshWatchers(ctx, rc.config)
				results <- result{retryAfter: retryAfter, err: err}
				<-recovered
				_, retryAfter, err = rc.updateConfigAndRefreshWatchers(ctx, rc.config)
				results <- result{retryAfter: retryAfter, err: err}
			}()

			var first result
			select {
			case first = <-results:
			case <-time.After(5 * time.Second):
				t.Fatal("the first connection attempt did not return while discovery was stalled")
			}
			if diff := cmp.Diff(context.DeadlineExceeded, first.err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error from the first connection attempt (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(new(retryAfter(1)), first.retryAfter); diff != "" {
				t.Fatalf("unexpected retry interval after the first attempt (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(uint(1), rc.getFailedConnAttempts()); diff != "" {
				t.Errorf("unexpected failedConnAttempts after the first attempt (-want/+got):\n%s", diff)
			}

			stalled.Store(false)
			fakeClock.Step(*first.retryAfter)
			close(recovered)

			var second result
			select {
			case second = <-results:
			case <-time.After(5 * time.Second):
				t.Fatal("the second connection attempt did not return after discovery recovered")
			}
			if diff := cmp.Diff(nil, second.err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error from the second connection attempt (-want/+got):\n%s", diff)
			}
			if !rc.connState.isConnected() {
				t.Error("the worker is not connected after discovery recovered")
			}
		})
	}
}

func TestConnectionStateTransitions(t *testing.T) {
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)
	cs := &connectionState{}

	if was := cs.markDisconnected(now); was {
		t.Fatal("want wasConnected=false for the initial disconnect")
	}
	if cs.isConnected() {
		t.Fatal("want disconnected initially")
	}
	if s := cs.lostSince(); s == nil || !s.Equal(now) {
		t.Fatalf("initial disconnect must record now (%v), got %v", now, s)
	}

	// Fully connected: clears the recorded loss.
	cs.markConnected()
	if !cs.isConnected() || cs.lostSince() != nil {
		t.Fatalf("after markConnected want connected with nil disconnectedSince, got connected=%v since=%v", cs.isConnected(), cs.lostSince())
	}

	// A drop from a connected client records the loss time and reports the transition.
	if was := cs.markDisconnected(now); !was {
		t.Fatal("want wasConnected=true when dropping from connected")
	}
	if s := cs.lostSince(); s == nil || !s.Equal(now) {
		t.Fatalf("drop from connected must record now (%v), got %v", now, s)
	}

	// A repeated drop while already disconnected reports no transition and preserves the time.
	fakeClock.Step(time.Minute)
	if was := cs.markDisconnected(fakeClock.Now()); was {
		t.Fatal("want wasConnected=false when already disconnected")
	}
	if s := cs.lostSince(); s == nil || !s.Equal(now) {
		t.Fatalf("want preserved first-drop time (%v), got %v", now, s)
	}

	// A fully successful reconnect clears the recorded loss.
	cs.markConnected()
	if !cs.isConnected() || cs.lostSince() != nil {
		t.Fatalf("after reconnect want connected with nil disconnectedSince, got connected=%v since=%v", cs.isConnected(), cs.lostSince())
	}
}

func TestClustersReconcilerConnectedClient(t *testing.T) {
	workerClient := NewNeverCachingClient(utiltesting.NewClientBuilder().Build())
	cases := map[string]struct {
		// setupRemoteClient configures the remote client of "worker1". When nil, there is no remote client.
		setupRemoteClient func(rc *remoteClient)
		wantClient        client.Reader
		wantConnected     bool
	}{
		"no remote client": {},
		"remote client not connected": {
			setupRemoteClient: func(rc *remoteClient) {
				rc.client = workerClient
			},
		},
		"remote client connected, but its client is nil": {
			setupRemoteClient: func(rc *remoteClient) {
				rc.connState.markConnected()
			},
		},
		"remote client connected": {
			setupRemoteClient: func(rc *remoteClient) {
				rc.client = workerClient
				rc.connState.markConnected()
			},
			wantClient:    workerClient,
			wantConnected: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			managerClient := getClientBuilder(ctx).Build()
			cRec := newClustersReconciler(managerClient, TestNamespace, withEventRecorder(&utiltesting.EventRecorder{}))
			if tc.setupRemoteClient != nil {
				rc := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "worker1", nil)
				tc.setupRemoteClient(rc)
				cRec.remoteClients["worker1"] = rc
			}

			gotClient, gotConnected := cRec.ConnectedClient(ctx, "worker1")
			if gotConnected != tc.wantConnected {
				t.Errorf("Unexpected connected, want %v, got %v", tc.wantConnected, gotConnected)
			}
			if gotClient != tc.wantClient {
				t.Errorf("Unexpected client, want %v, got %v", tc.wantClient, gotClient)
			}
		})
	}
}

func TestConnectionStatePendingDisconnect(t *testing.T) {
	now := time.Now()
	cs := &connectionState{}
	cs.markConnected()

	cs.recordPendingDisconnect(now)
	if !cs.isConnected() || cs.lostSince() != nil {
		t.Fatalf("pending disconnect must keep the worker connected, got connected=%v since=%v", cs.isConnected(), cs.lostSince())
	}
	if cs.pendingDisconnectSince == nil || !cs.pendingDisconnectSince.Equal(now) {
		t.Fatalf("pending disconnect must record now (%v), got %v", now, cs.pendingDisconnectSince)
	}

	if was := cs.markDisconnected(now.Add(time.Minute)); !was {
		t.Fatal("want the pending disconnect to transition from connected")
	}
	if s := cs.lostSince(); s == nil || !s.Equal(now) {
		t.Fatalf("disconnect must use pending time (%v), got %v", now, s)
	}
	if cs.pendingDisconnectSince != nil {
		t.Fatal("markDisconnected must clear the pending disconnect")
	}

	cs.markConnected()
	cs.recordPendingDisconnect(now)
	cs.clearPendingDisconnect()
	if !cs.isConnected() || cs.lostSince() != nil || cs.pendingDisconnectSince != nil {
		t.Fatalf("successful re-establishment must clear pending state, got connected=%v since=%v pending=%v", cs.isConnected(), cs.lostSince(), cs.pendingDisconnectSince)
	}
}

func TestWorkloadWatchRecoveryTracksPendingDisconnect(t *testing.T) {
	now := time.Now()
	cases := map[string]struct {
		replacementResult func(watch.Interface) (watch.Interface, error)
		wantConnected     bool
		wantLostSince     *time.Time
	}{
		"failed replacement preserves stream close time": {
			replacementResult: func(watch.Interface) (watch.Interface, error) {
				return nil, errCannotWatch
			},
			wantConnected: false,
			wantLostSince: new(now),
		},
		"successful replacement clears pending disconnect": {
			replacementResult: func(replacementWatcher watch.Interface) (watch.Interface, error) {
				return replacementWatcher, nil
			},
			wantConnected: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			firstWatcher := watch.NewFake()
			replacementWatcher := watch.NewFake()
			t.Cleanup(firstWatcher.Stop)
			t.Cleanup(replacementWatcher.Stop)
			replacementStarted := make(chan struct{})
			releaseReplacement := make(chan struct{})
			var releaseReplacementOnce sync.Once

			fakeClock := testingclock.NewFakeClock(now)
			rc := newTestClient(ctx, []byte("placeholder"), nil, nil)
			rc.clock = fakeClock
			rc.connState.markConnected()
			var watchCalls atomic.Int32
			rc.client = NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
					switch watchCalls.Add(1) {
					case 1:
						return firstWatcher, nil
					case 2:
						close(replacementStarted)
						<-releaseReplacement
						return tc.replacementResult(replacementWatcher)
					default:
						return replacementWatcher, nil
					}
				},
			}).Build())

			watchCtx, cancel := context.WithCancel(ctx)
			rc.setWatchCancel(cancel)
			t.Cleanup(rc.StopWatchers)
			t.Cleanup(func() { releaseReplacementOnce.Do(func() { close(releaseReplacement) }) })

			workloadWatch, err := rc.newWatcher(watchCtx, "Workload.kueue.x-k8s.io", &workloadKueueWatcher{})
			if err != nil {
				t.Fatalf("establishing workload watcher: %v", err)
			}
			startWatcher := rc.startWatcher(watchCtx, "Workload.kueue.x-k8s.io", &workloadKueueWatcher{}, workloadWatch)
			startWatcher()
			firstWatcher.Stop()

			// The watch ended right after it opened, so the watcher backs off before reopening it.
			if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
				return fakeClock.HasWaiters(), nil
			}); err != nil {
				t.Fatalf("watcher did not back off: %v", err)
			}
			fakeClock.Step(retryAfter(1))

			select {
			case <-replacementStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("replacement workload watcher was not started")
			}
			if !rc.connState.isConnected() {
				t.Fatal("workload stream close marked the worker disconnected before replacement failed")
			}
			fakeClock.Step(time.Minute)
			releaseReplacementOnce.Do(func() { close(releaseReplacement) })

			if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
				rc.connState.mu.RLock()
				defer rc.connState.mu.RUnlock()
				return rc.connState.connected == tc.wantConnected && rc.connState.pendingDisconnectSince == nil, nil
			}); err != nil {
				t.Fatalf("connection state did not become connected=%v: %v", tc.wantConnected, err)
			}
			if got := rc.connState.lostSince(); !cmp.Equal(got, tc.wantLostSince) {
				t.Fatalf("disconnectedSince = %v, want %v", got, tc.wantLostSince)
			}
			rc.connState.mu.RLock()
			pendingDisconnectSince := rc.connState.pendingDisconnectSince
			rc.connState.mu.RUnlock()
			if pendingDisconnectSince != nil {
				t.Fatalf("pendingDisconnectSince = %v, want nil", pendingDisconnectSince)
			}
		})
	}
}

func TestWorkloadWatchEndDisconnectsExecCredentialsWorker(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	cluster := utiltestingapi.MakeMultiKueueCluster("worker1").Obj()
	localClient := getClientBuilder(ctx).WithObjects(cluster).Build()
	watchEndedCh := make(chan event.GenericEvent, 1)
	rc := newRemoteClient(localClient, nil, watchEndedCh, nil, defaultOrigin, "worker1", nil)
	rc.config = &clientConfig{RestConfig: testRestConfig()}
	rc.connState.markConnected()

	firstWatcher := watch.NewFake()
	t.Cleanup(firstWatcher.Stop)
	releaseHungWatch := make(chan struct{})
	t.Cleanup(func() { close(releaseHungWatch) })
	var watchCalls atomic.Int32
	rc.client = NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
		Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
			if watchCalls.Add(1) == 1 {
				return firstWatcher, nil
			}
			// An exec plugin that hangs and ignores cancellation.
			<-releaseHungWatch
			return nil, errCannotWatch
		},
	}).Build())

	watchCtx, cancel := context.WithCancel(ctx)
	rc.setWatchCancel(cancel)
	workloadWatch, err := rc.newWatcher(watchCtx, "Workload.kueue.x-k8s.io", &workloadKueueWatcher{})
	if err != nil {
		t.Fatalf("establishing workload watcher: %v", err)
	}
	startWatcher := rc.startWatcher(watchCtx, "Workload.kueue.x-k8s.io", &workloadKueueWatcher{}, workloadWatch)
	startWatcher()
	firstWatcher.Stop()

	select {
	case <-watchEndedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("watch end did not queue a reconcile to reconnect")
	}
	if rc.connState.isConnected() {
		t.Fatal("worker is still connected after its Workload watch ended")
	}

	stopped := make(chan struct{})
	go func() {
		rc.StopWatchers()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopWatchers is blocked")
	}
	if got := watchCalls.Load(); got != 1 {
		t.Fatalf("Watch calls = %d, want 1", got)
	}
}

func TestWatchReplacementRequeuesWorkerWorkloads(t *testing.T) {
	type enqueued struct {
		Key      types.NamespacedName
		Priority int
	}
	cases := map[string]struct {
		kind         string
		watcher      jobframework.MultiKueueWatcher
		wantEnqueued []enqueued
	}{
		"workload watch replacement requeues the worker's workloads": {
			kind:    "Workload.kueue.x-k8s.io",
			watcher: &workloadKueueWatcher{},
			wantEnqueued: []enqueued{
				{Key: types.NamespacedName{Namespace: TestNamespace, Name: "on-worker1"}, Priority: handler.LowPriority},
			},
		},
		"adapter watch replacement does not requeue workloads": {
			kind:    "batch/v1, Kind=Job",
			watcher: &testMultiKueueWatcher{emptyList: &batchv1.JobList{}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			localClient := getClientBuilder(ctx).WithLists(&kueue.WorkloadList{Items: []kueue.Workload{
				*utiltestingapi.MakeWorkload("on-worker1", TestNamespace).ClusterName("worker1").Obj(),
				*utiltestingapi.MakeWorkload("on-worker2", TestNamespace).ClusterName("worker2").Obj(),
			}}).Build()
			wlUpdateCh := make(chan event.TypedGenericEvent[workloadEvent], 2)
			rc := newRemoteClient(localClient, wlUpdateCh, nil, nil, defaultOrigin, "worker1", nil)
			fakeClock := testingclock.NewFakeClock(time.Now())
			rc.clock = fakeClock
			rc.connState.markConnected()

			firstWatcher := watch.NewFake()
			replacementWatcher := watch.NewFake()
			t.Cleanup(firstWatcher.Stop)
			t.Cleanup(replacementWatcher.Stop)
			var watchCalls atomic.Int32
			rc.client = NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
					if watchCalls.Add(1) == 1 {
						return firstWatcher, nil
					}
					return replacementWatcher, nil
				},
			}).Build())

			watchCtx, cancel := context.WithCancel(ctx)
			rc.setWatchCancel(cancel)
			t.Cleanup(rc.StopWatchers)
			remoteWatch, err := rc.newWatcher(watchCtx, tc.kind, tc.watcher)
			if err != nil {
				t.Fatalf("establishing watcher: %v", err)
			}
			startWatcher := rc.startWatcher(watchCtx, tc.kind, tc.watcher, remoteWatch)
			startWatcher()
			// The fake watch is unbuffered, so this returns once the watcher consumes the first watch.
			firstWatcher.Action(watch.Bookmark, &kueue.Workload{})

			// A watch that ends after a healthy lifetime is reopened without a backoff.
			fakeClock.Step(minHealthyWatchDuration)
			firstWatcher.Stop()
			// This returns once the replacement watch is consumed, which happens after any resync.
			replacementWatcher.Action(watch.Bookmark, &kueue.Workload{})

			var gotEnqueued []enqueued
			for len(wlUpdateCh) > 0 {
				e := (<-wlUpdateCh).Object
				gotEnqueued = append(gotEnqueued, enqueued{Key: client.ObjectKeyFromObject(e.workload), Priority: ptr.Deref(e.priority, 0)})
			}
			if diff := cmp.Diff(tc.wantEnqueued, gotEnqueued); diff != "" {
				t.Errorf("unexpected requeued workloads (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestActiveConditionSurfacesBackoff(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	cluster := utiltestingapi.MakeMultiKueueCluster("worker1").Obj()
	managerClient := getClientBuilder(ctx).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
	recorder := &utiltesting.EventRecorder{}
	cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters), withEventRecorder(recorder))

	nextRetry := time.Now().Truncate(time.Second).Add(20 * time.Second)
	rc := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "", adapters)
	rc.failedConnAttempts = 3
	rc.retryConnNextAttempt = metav1.NewTime(nextRetry)
	cRec.remoteClients["worker1"] = rc

	// Disconnected: the Active message appends the failed reconnect attempts and the
	// next retry time.
	if err := cRec.updateStatus(ctx, cluster, false, "ClientConnectionFailed", "client cannot watch"); err != nil {
		t.Fatalf("updateStatus(disconnected): %v", err)
	}
	got := &kueue.MultiKueueCluster{}
	if err := managerClient.Get(ctx, client.ObjectKeyFromObject(cluster), got); err != nil {
		t.Fatalf("get cluster: %v", err)
	}
	act := apimeta.FindStatusCondition(got.Status.Conditions, kueue.MultiKueueClusterActive)
	if act == nil || act.Status != metav1.ConditionFalse {
		t.Fatalf("want Active=False, got %+v", act)
	}
	wantMsg := fmt.Sprintf("client cannot watch; connection attempts: 3, next connection attempt: %s", nextRetry.UTC().Format(time.RFC3339))
	if act.Message != wantMsg {
		t.Errorf("Active message:\n got: %q\nwant: %q", act.Message, wantMsg)
	}

	// Reconnected: the Active message is used as-is (no backoff suffix).
	if err := cRec.updateStatus(ctx, got, true, "Active", "Connected"); err != nil {
		t.Fatalf("updateStatus(connected): %v", err)
	}
	got2 := &kueue.MultiKueueCluster{}
	if err := managerClient.Get(ctx, client.ObjectKeyFromObject(cluster), got2); err != nil {
		t.Fatalf("get cluster: %v", err)
	}
	if act := apimeta.FindStatusCondition(got2.Status.Conditions, kueue.MultiKueueClusterActive); act == nil ||
		act.Status != metav1.ConditionTrue || act.Message != "Connected" {
		t.Fatalf("want Active=True message %q, got %+v", "Connected", act)
	}

	got2.Generation = 2
	if err := cRec.updateStatus(ctx, got2, true, "Active", "Connected"); err != nil {
		t.Fatalf("updateStatus with stale observed generation: %v", err)
	}
	got3 := &kueue.MultiKueueCluster{}
	if err := managerClient.Get(ctx, client.ObjectKeyFromObject(got2), got3); err != nil {
		t.Fatalf("get cluster after generation update: %v", err)
	}
	if act := apimeta.FindStatusCondition(got3.Status.Conditions, kueue.MultiKueueClusterActive); act == nil ||
		act.ObservedGeneration != 2 {
		t.Fatalf("want Active observed generation 2, got %+v", act)
	}
}

func TestConnectedMessageReportsLastingAdapterWatchFailures(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	const (
		jobKind     = "batch/v1, Kind=Job"
		rayJobKind  = "ray.io/v1, Kind=RayJob"
		lostTimeout = 5 * time.Minute
	)
	cases := map[string]struct {
		failingSince     map[string]time.Time
		wantMessage      string
		wantRequeueAfter *time.Duration
	}{
		"no failing watch": {
			wantMessage: "Connected",
		},
		"watch failing for less than workerLostTimeout is not reported": {
			failingSince:     map[string]time.Time{rayJobKind: now.Add(-time.Minute)},
			wantMessage:      "Connected",
			wantRequeueAfter: new(4 * time.Minute),
		},
		"watch failing for workerLostTimeout is reported": {
			failingSince: map[string]time.Time{rayJobKind: now.Add(-lostTimeout)},
			wantMessage:  "Connected; unable to watch ray.io/v1, Kind=RayJob since 2026-12-12T09:55:00Z",
		},
		"only the watches failing for workerLostTimeout are reported, sorted by kind": {
			failingSince: map[string]time.Time{
				rayJobKind:       now.Add(-time.Hour),
				jobKind:          now.Add(-lostTimeout - time.Second),
				"other, Kind=Ok": now.Add(-2 * time.Minute),
			},
			wantMessage:      "Connected; unable to watch batch/v1, Kind=Job since 2026-12-12T09:54:59Z; unable to watch ray.io/v1, Kind=RayJob since 2026-12-12T09:00:00Z",
			wantRequeueAfter: new(3 * time.Minute),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cRec := newClustersReconciler(getClientBuilder(ctx).Build(), TestNamespace, withClusterWorkerLostTimeout(lostTimeout))
			rc := newRemoteClient(cRec.localClient, nil, nil, nil, defaultOrigin, "worker1", nil)
			rc.clock = testingclock.NewFakeClock(now)
			rc.adapterWatchFailingSince = tc.failingSince
			cRec.remoteClients["worker1"] = rc

			gotMessage, gotRequeueAfter := cRec.connectedMessage("worker1")
			if diff := cmp.Diff(tc.wantMessage, gotMessage); diff != "" {
				t.Errorf("unexpected message (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantRequeueAfter, gotRequeueAfter); diff != "" {
				t.Errorf("unexpected requeue after (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestRemoteClientGC(t *testing.T) {
	baseJobBuilder := testingjob.MakeJob("job1", TestNamespace)
	baseWlBuilder := utiltestingapi.MakeWorkload("wl1", TestNamespace).ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "test-uuid")

	cases := map[string]struct {
		managersWorkloads []kueue.Workload
		workersWorkloads  []kueue.Workload
		managersJobs      []batchv1.Job
		workersJobs       []batchv1.Job

		wantWorkersWorkloads []kueue.Workload
		wantWorkersJobs      []batchv1.Job
		// wantQueuedCleanups lists the manager's workloads queued to have their remote
		// objects removed from the worker.
		wantQueuedCleanups []types.NamespacedName
	}{
		"existing workers and jobs are not deleted": {
			managersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().ClusterName("worker1").Obj(),
			},
			workersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			workersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			wantWorkersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantWorkersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
		},
		"workers and jobs on a cluster nominated by the manager's workload are not deleted": {
			managersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().NominatedClusterNames("worker1", "worker2").Obj(),
			},
			workersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			workersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			wantWorkersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantWorkersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
		},
		"workers and jobs are queued for cleanup when the manager's workload names another cluster": {
			managersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().ClusterName("worker2").Obj(),
			},
			workersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			workersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			wantWorkersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantWorkersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			wantQueuedCleanups: []types.NamespacedName{{Namespace: TestNamespace, Name: "wl1"}},
		},
		"workers and jobs are queued for cleanup when the manager's workload names no cluster": {
			managersWorkloads: []kueue.Workload{
				*baseWlBuilder.DeepCopy(),
			},
			workersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			workersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			wantWorkersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantWorkersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			wantQueuedCleanups: []types.NamespacedName{{Namespace: TestNamespace, Name: "wl1"}},
		},
		"missing worker workloads are deleted": {
			workersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
		},
		"missing worker workloads are deleted (no job adapter)": {
			workersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("NptAJob"), "job1", "test-uuid").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"missing worker workloads and their owner jobs are deleted": {
			workersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			workersJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"unrelated workers and jobs are not deleted": {
			workersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, "other-gc-key").
					Obj(),
			},
			workersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			wantWorkersWorkloads: []kueue.Workload{
				*baseWlBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, "other-gc-key").
					Obj(),
			},
			wantWorkersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
		},
	}

	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.EquateEmpty(),
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			manageBuilder := getClientBuilder(ctx)
			manageBuilder = manageBuilder.WithLists(&kueue.WorkloadList{Items: tc.managersWorkloads}, &batchv1.JobList{Items: tc.managersJobs})
			managerClient := manageBuilder.Build()

			worker1Builder := getClientBuilder(ctx)
			worker1Builder = worker1Builder.WithLists(&kueue.WorkloadList{Items: tc.workersWorkloads}, &batchv1.JobList{Items: tc.workersJobs})
			worker1Client := NewNeverCachingClient(worker1Builder.Build())

			adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
			wlUpdateCh := make(chan event.TypedGenericEvent[workloadEvent], len(tc.workersWorkloads))
			w1remoteClient := newRemoteClient(managerClient, wlUpdateCh, nil, nil, defaultOrigin, "worker1", adapters)
			w1remoteClient.client = worker1Client
			w1remoteClient.connState.markConnected()

			w1remoteClient.runGC(ctx)
			close(wlUpdateCh)

			var gotQueuedCleanups []types.NamespacedName
			for e := range wlUpdateCh {
				key := client.ObjectKeyFromObject(e.Object.workload)
				if e.Object.previousCluster != "worker1" {
					t.Errorf("unexpected previous cluster of the queued workload %s: %q", key, e.Object.previousCluster)
				}
				gotQueuedCleanups = append(gotQueuedCleanups, key)
			}
			if diff := cmp.Diff(tc.wantQueuedCleanups, gotQueuedCleanups); diff != "" {
				t.Errorf("unexpected queued cleanups (-want/+got):\n%s", diff)
			}

			gotWorker1Workloads := &kueue.WorkloadList{}
			err := worker1Client.List(ctx, gotWorker1Workloads)
			if err != nil {
				t.Error("unexpected list worker's workloads error")
			}

			if diff := cmp.Diff(tc.wantWorkersWorkloads, gotWorker1Workloads.Items, objCheckOpts...); diff != "" {
				t.Errorf("unexpected worker's workloads (-want/+got):\n%s", diff)
			}

			gotWorker1Job := &batchv1.JobList{}
			err = worker1Client.List(ctx, gotWorker1Job)
			if err != nil {
				t.Error("unexpected list worker's jobs error")
			}

			if diff := cmp.Diff(tc.wantWorkersJobs, gotWorker1Job.Items, objCheckOpts...); diff != "" {
				t.Errorf("unexpected worker's jobs (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestValidateKubeconfig(t *testing.T) {
	kubeconfigBase := utiltesting.NewTestKubeConfigWrapper().Cluster("test", "https://10.10.10.10", []byte{0x2d, 0x2d, 0x2d, 0x2d, 0x2d}).
		User("u", nil, nil).
		Context("test-context", "test", "u").
		CurrentContext("test-context")

	cases := map[string]struct {
		cfgFn   func() *clientcmdapi.Config
		wantErr bool
	}{
		"tokenFile not allowed": {
			cfgFn: func() *clientcmdapi.Config {
				return new(kubeconfigBase.Clone().TokenFileAuthInfo("u", "/tmp/tokenfile").Obj())
			},
			wantErr: true,
		},
		"insecure skip-tls": {
			cfgFn: func() *clientcmdapi.Config {
				return new(kubeconfigBase.Clone().InsecureSkipTLSVerify("test", true).Obj())
			},
			wantErr: true,
		},
		"certificate-authority file disallowed": {
			cfgFn: func() *clientcmdapi.Config {
				return new(kubeconfigBase.Clone().CAFileCluster("test", "/tmp/ca").Obj())
			},
			wantErr: true,
		},
		"valid config": {
			cfgFn: func() *clientcmdapi.Config {
				return kubeconfigBase.DeepCopy()
			},
			wantErr: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := tc.cfgFn()
			raw, _ := clientcmd.Write(*c)
			err := validateKubeconfig(raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("wantErr=%v, got err: %v", tc.wantErr, err)
			}
		})
	}
}

func TestValidateRestConfig(t *testing.T) {
	cases := map[string]struct {
		cfg     *rest.Config
		wantErr error
	}{
		"ipv6 loopback without port": {
			cfg: &rest.Config{
				Host: "https://[::1]",
			},
		},
		"ipv6 address without port": {
			cfg: &rest.Config{
				Host: "https://[2001:db8::1]",
			},
		},
		"ipv6 with port": {
			cfg: &rest.Config{
				Host: "https://[::1]:6443",
			},
		},
		"ipv4 without port": {
			cfg: &rest.Config{
				Host: "https://10.10.10.10",
			},
		},
		"ipv4 with port": {
			cfg: &rest.Config{
				Host: "https://10.10.10.10:6443",
			},
		},
		"dns hostname without port": {
			cfg: &rest.Config{
				Host: "https://api.worker.example.com",
			},
		},
		"dns hostname with port": {
			cfg: &rest.Config{
				Host: "https://api.worker.example.com:6443",
			},
		},
		"uppercase dns hostname": {
			cfg: &rest.Config{
				Host: "https://API.Worker.Example.COM:6443",
			},
		},
		"malformed ipv6 unclosed bracket": {
			cfg: &rest.Config{
				Host: "https://[::1",
			},
			wantErr: errUntrustedServerEndpoint,
		},
		"unbracketed ipv6": {
			cfg: &rest.Config{
				Host: "https://::1",
			},
			wantErr: errUntrustedServerEndpoint,
		},
		"ipv6 with invalid port": {
			cfg: &rest.Config{
				Host: "https://[::1]:notaport",
			},
			wantErr: errUntrustedServerEndpoint,
		},
		"empty host": {
			cfg: &rest.Config{
				Host: "https://",
			},
			wantErr: errUntrustedServerEndpoint,
		},
		"empty string": {
			cfg: &rest.Config{
				Host: "",
			},
			wantErr: errUntrustedServerEndpoint,
		},
		"invalid dns hostname": {
			cfg: &rest.Config{
				Host: "https://invalid_host.example.com",
			},
			wantErr: errUntrustedServerEndpoint,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := validateRestConfig(tc.cfg, validateRestConfigOptions{})
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestClustersReconcilerEventFilters(t *testing.T) {
	baseCluster := utiltestingapi.MakeMultiKueueCluster("worker1").
		KubeConfig(kueue.SecretLocationType, "secret1").Generation(1).Obj()
	baseClusterWithPath := utiltestingapi.MakeMultiKueueCluster("worker1").
		KubeConfig(kueue.PathLocationType, "/tmp/worker1.kubeconfig").Generation(1).Obj()

	deletingCluster := baseCluster.DeepCopy()
	deletingCluster.DeletionTimestamp = new(metav1.Now())

	cases := map[string]struct {
		invoke        func(p predicate.Predicate) bool
		wantReconcile bool
	}{
		"create cluster with secret location triggers reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Create(event.CreateEvent{Object: baseCluster})
			},
			wantReconcile: true,
		},
		"create cluster with path location triggers reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Create(event.CreateEvent{Object: baseClusterWithPath})
			},
			wantReconcile: true,
		},
		"update cluster spec change triggers reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Update(event.UpdateEvent{
					ObjectOld: baseCluster,
					ObjectNew: utiltestingapi.MakeMultiKueueCluster("worker1").
						KubeConfig(kueue.SecretLocationType, "secret2").Generation(2).Obj(),
				})
			},
			wantReconcile: true,
		},
		"update cluster status only change skips reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Update(event.UpdateEvent{
					ObjectOld: baseCluster,
					ObjectNew: utiltestingapi.MakeMultiKueueCluster("worker1").
						KubeConfig(kueue.SecretLocationType, "secret1").Generation(1).
						Active(metav1.ConditionTrue, "Active", "Connected", 1).
						Obj(),
				})
			},
			wantReconcile: false,
		},
		"update cluster deletion timestamp triggers reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Update(event.UpdateEvent{
					ObjectOld: baseCluster,
					ObjectNew: deletingCluster,
				})
			},
			wantReconcile: true,
		},
		"update cluster no change skips reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Update(event.UpdateEvent{
					ObjectOld: baseCluster,
					ObjectNew: baseCluster.DeepCopy(),
				})
			},
			wantReconcile: false,
		},
		"update cluster path location changed to secret triggers reconcile": {
			invoke: func(p predicate.Predicate) bool {
				objNew := baseCluster.DeepCopy()
				objNew.SetGeneration(2)
				return p.Update(event.UpdateEvent{
					ObjectOld: baseClusterWithPath,
					ObjectNew: objNew,
				})
			},
			wantReconcile: true,
		},
		"update non-cluster objects triggers reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Update(event.UpdateEvent{
					ObjectOld: &corev1.Secret{},
					ObjectNew: &corev1.Secret{},
				})
			},
			wantReconcile: true,
		},
		"delete cluster with secret location triggers reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Delete(event.DeleteEvent{Object: baseCluster})
			},
			wantReconcile: true,
		},
		"delete cluster with path location triggers reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Delete(event.DeleteEvent{Object: baseClusterWithPath})
			},
			wantReconcile: true,
		},
		"generic event does not trigger reconcile": {
			invoke: func(p predicate.Predicate) bool {
				return p.Generic(event.GenericEvent{Object: baseCluster})
			},
			wantReconcile: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			c := getClientBuilder(ctx).Build()
			recorder := &utiltesting.EventRecorder{}
			reconciler := newClustersReconciler(c, TestNamespace, withFSWatcher(newKubeConfigFSWatcher()), withEventRecorder(recorder))
			reconciler.rootContext = ctx

			if got := tc.invoke(reconciler); got != tc.wantReconcile {
				t.Errorf("unexpected reconcile decision: want %v, got %v", tc.wantReconcile, got)
			}
		})
	}
}

func TestEstablishWatch(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	const testTimeout = 100 * time.Millisecond
	errBoom := errors.New("boom")

	cases := map[string]struct {
		interceptor  interceptor.Funcs
		establishing *atomic.Bool
		wantErr      error
		maxElapsed   time.Duration
	}{
		"hung Watch times out": {
			interceptor: interceptor.Funcs{
				Watch: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			},
			wantErr:    errWatchEstablishTimeout,
			maxElapsed: 10 * testTimeout,
		},
		"Watch error propagates": {
			interceptor: interceptor.Funcs{
				Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
					return nil, errBoom
				},
			},
			wantErr: errBoom,
		},
		"watch establishment in progress returns error": {
			establishing: func() *atomic.Bool {
				b := &atomic.Bool{}
				b.Store(true)
				return b
			}(),
			wantErr: errWatchEstablishInProgress,
		},
		"success returns without waiting": {
			maxElapsed: testTimeout,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := getClientBuilder(ctx).WithInterceptorFuncs(tc.interceptor).Build()

			establishing := tc.establishing
			if establishing == nil {
				establishing = &atomic.Bool{}
			}

			start := time.Now()
			w, err := establishWatch(ctx, c, &kueue.WorkloadList{}, "test-origin", testTimeout, establishing, true)
			elapsed := time.Since(start)

			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("want err %v, got: %v", tc.wantErr, err)
			}
			if (err == nil) != (w != nil) {
				t.Fatalf("watcher/err mismatch: err=%v, w=%v", err, w)
			}
			if w != nil {
				w.Stop()
			}
			if tc.maxElapsed > 0 && elapsed >= tc.maxElapsed {
				t.Fatalf("took %v, expected < %v", elapsed, tc.maxElapsed)
			}
		})
	}

	// Watch races with the timeout: returns a non-nil watcher just after
	// time.After fires. Must Stop() it to avoid leaking the stream, and
	// establishWatch must return immediately without blocking on the late Watch call.
	t.Run("racing watcher is stopped on timeout", func(t *testing.T) {
		fw := watch.NewFake()
		releaseWatch := make(chan struct{})
		c := getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
			Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
				time.Sleep(2 * testTimeout)
				<-releaseWatch
				return fw, nil
			},
		}).Build()

		var establishing atomic.Bool
		start := time.Now()
		w, err := establishWatch(ctx, c, &kueue.WorkloadList{}, "test-origin", testTimeout, &establishing, true)
		elapsed := time.Since(start)
		if !errors.Is(err, errWatchEstablishTimeout) {
			t.Fatalf("want errWatchEstablishTimeout, got: %v", err)
		}
		if w != nil {
			t.Fatalf("want nil watcher, got: %v", w)
		}
		if elapsed >= 2*testTimeout {
			t.Fatalf("took %v, expected < %v; establishWatch blocked on the late watch call", elapsed, 2*testTimeout)
		}
		close(releaseWatch)
		select {
		case _, ok := <-fw.ResultChan():
			if ok {
				t.Fatal("unexpected event before watcher was stopped")
			}
		case <-time.After(5 * testTimeout):
			t.Fatal("racing watcher was not Stop()ed; would leak")
		}

		if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*testTimeout, true, func(context.Context) (bool, error) {
			return !establishing.Load(), nil
		}); err != nil {
			t.Fatal("watch establishment guard was not released")
		}
	})

	t.Run("watch establishment in progress blocks concurrent attempt until finished", func(t *testing.T) {
		fw := watch.NewFake()
		c := getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
			Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
				time.Sleep(2 * testTimeout)
				return fw, nil
			},
		}).Build()

		var establishing atomic.Bool
		w, err := establishWatch(ctx, c, &kueue.WorkloadList{}, "test-origin", testTimeout, &establishing, true)
		if !errors.Is(err, errWatchEstablishTimeout) {
			t.Fatalf("want errWatchEstablishTimeout, got: %v", err)
		}
		if w != nil {
			t.Fatalf("want nil watcher, got: %v", w)
		}
		// Subsequent attempt while background watch establishment is still running must fail with errWatchEstablishInProgress.
		w2, err2 := establishWatch(ctx, c, &kueue.WorkloadList{}, "test-origin", testTimeout, &establishing, true)
		if !errors.Is(err2, errWatchEstablishInProgress) {
			t.Fatalf("want errWatchEstablishInProgress, got: %v", err2)
		}
		if w2 != nil {
			t.Fatalf("want nil watcher, got: %v", w2)
		}

		// Wait for the background watch to complete and clean up.
		select {
		case _, ok := <-fw.ResultChan():
			if ok {
				t.Fatal("unexpected event before watcher was stopped")
			}
		case <-time.After(5 * testTimeout):
			t.Fatal("racing watcher was not Stop()ed; would leak")
		}

		// Now that the late watch is cleaned up and establishing reset to false, another attempt should succeed.
		cFast := getClientBuilder(ctx).Build()
		w3, err3 := establishWatch(ctx, cFast, &kueue.WorkloadList{}, "test-origin", testTimeout, &establishing, true)
		if err3 != nil {
			t.Fatalf("unexpected error establishing watch after background finished: %v", err3)
		}
		if w3 == nil {
			t.Fatal("expected non-nil watcher")
		}
		w3.Stop()
	})
}

// Pins the schedule produced by establishBackoff: 1m, 2m, 4m, 8m, 10m, 10m, ...
// The helper itself is tested in pkg/util/wait; this is a guard against
// accidental changes to the initial/cap/factor wiring.
func TestEstablishBackoffSchedule(t *testing.T) {
	cases := map[string]struct {
		failedAttempts uint
		want           time.Duration
	}{
		"first attempt is initial":  {failedAttempts: 0, want: 1 * time.Minute},
		"one failure doubles":       {failedAttempts: 1, want: 2 * time.Minute},
		"two failures":              {failedAttempts: 2, want: 4 * time.Minute},
		"three failures":            {failedAttempts: 3, want: 8 * time.Minute},
		"four failures hits cap":    {failedAttempts: 4, want: maxEstablishTimeout},
		"many failures stay at cap": {failedAttempts: 20, want: maxEstablishTimeout},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := establishBackoff.WaitTime(int(tc.failedAttempts) + 1)
			if got != tc.want {
				t.Fatalf("WaitTime(%d) = %v, want %v", tc.failedAttempts+1, got, tc.want)
			}
		})
	}
}

// Regression for #11297. A remote stuck inside Watch must not stop
// reconciles of other clusters.
func TestSetRemoteClientConfigDoesNotBlockOtherClusters(t *testing.T) {
	// stuckWatchTimeout is the per-phase budget for the test: how long we
	// wait for the slow watch to be reached, for the fast reconcile to
	// finish, and for the slow goroutine to clean up after release. Generous
	// enough to survive a loaded CI runner.
	const stuckWatchTimeout = 5 * time.Second

	ctx, _ := utiltesting.ContextWithLog(t)

	slowReached := make(chan struct{})
	slowRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseSlow := func() { releaseOnce.Do(func() { close(slowRelease) }) }
	t.Cleanup(releaseSlow)

	gatedBuilder := func(_ context.Context, config *clientConfig, _ client.Options) (SelectivelyCachingClient, error) {
		kubeconfig := string(config.Kubeconfig)
		b := getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
			Watch: func(watchCtx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
				if strings.Contains(kubeconfig, "slow-user") {
					close(slowReached)
					select {
					case <-slowRelease:
						return nil, errors.New("released")
					case <-watchCtx.Done():
						return nil, watchCtx.Err()
					}
				}
				return c.Watch(watchCtx, obj, opts...)
			},
		})
		return NewNeverCachingClient(b.Build()), nil
	}

	slowCluster := utiltestingapi.MakeMultiKueueCluster("cluster-slow").
		KubeConfig(kueue.SecretLocationType, "secret-slow").Generation(1).Obj()
	fastCluster := utiltestingapi.MakeMultiKueueCluster("cluster-fast").
		KubeConfig(kueue.SecretLocationType, "secret-fast").Generation(1).Obj()
	slowSecret := makeTestSecret("secret-slow", testKubeconfig("slow-user"))
	fastSecret := makeTestSecret("secret-fast", testKubeconfig("fast-user"))

	localClient := getClientBuilder(ctx).
		WithLists(&kueue.MultiKueueClusterList{Items: []kueue.MultiKueueCluster{*slowCluster, *fastCluster}}).
		WithLists(&corev1.SecretList{Items: []corev1.Secret{slowSecret, fastSecret}}).
		WithStatusSubresource(slowCluster, fastCluster).
		Build()

	recorder := &utiltesting.EventRecorder{}
	reconciler := newClustersReconciler(localClient, TestNamespace, withEventRecorder(recorder))
	reconciler.rootContext = ctx
	reconciler.builderOverride = gatedBuilder
	t.Cleanup(func() {
		for _, rc := range reconciler.remoteClients {
			rc.StopWatchers()
		}
	})

	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		_, _ = reconciler.Reconcile(ctx, reconcile.Request{Name: "cluster-slow"})
	}()

	select {
	case <-slowReached:
	case <-time.After(stuckWatchTimeout):
		t.Fatal("slow cluster's reconcile did not reach the Watch call in time")
	}

	fastDone := make(chan error, 1)
	go func() {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: "cluster-fast"})
		fastDone <- err
	}()

	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatalf("cluster-fast reconcile returned err: %v", err)
		}
	case <-time.After(stuckWatchTimeout):
		t.Fatal("cluster-fast reconcile was blocked by cluster-slow (head-of-line)")
	}

	releaseSlow()
	select {
	case <-slowDone:
	case <-time.After(stuckWatchTimeout):
		t.Fatal("slow goroutine did not exit after release")
	}
}

func TestValidateKubeConfigPath(t *testing.T) {
	root := t.TempDir()
	allowedDir := filepath.Join(root, "kueue")
	// A sibling directory whose name starts with the name of the allowed dir.
	siblingDir := filepath.Join(root, "kueue-other")
	for _, dir := range []string{allowedDir, siblingDir} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}
	// Create a real file under the allowed dir to test symlink resolution.
	validFile := filepath.Join(allowedDir, "worker.kubeconfig")
	if err := os.WriteFile(validFile, []byte("test"), 0644); err != nil {
		t.Fatalf("setup: %v", err)
	}
	siblingFile := filepath.Join(siblingDir, "worker.kubeconfig")
	if err := os.WriteFile(siblingFile, []byte("test"), 0644); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// Create a symlink inside allowedDir that points outside.
	externalFile := filepath.Join(root, "external-secret")
	if err := os.WriteFile(externalFile, []byte("token"), 0644); err != nil {
		t.Fatalf("setup: %v", err)
	}
	symlink := filepath.Join(allowedDir, "escape-symlink")
	if err := os.Symlink(externalFile, symlink); err != nil {
		t.Fatalf("setup: %v", err)
	}

	cases := map[string]struct {
		path          string
		allowedPrefix string
		featureGate   bool
		wantErr       error
	}{
		"safe FG disabled allows any path (legacy)": {
			path:          "/any/arbitrary/path",
			allowedPrefix: allowedDir,
			featureGate:   false,
		},
		"valid path under prefix": {
			path:          validFile,
			allowedPrefix: allowedDir,
			featureGate:   true,
		},
		"empty path": {
			path:          "",
			allowedPrefix: allowedDir,
			wantErr:       errKubeConfigPathEmpty,
			featureGate:   true,
		},
		"path with dot-dot traversal": {
			path:          filepath.Join(allowedDir, "..", "etc", "passwd"),
			allowedPrefix: allowedDir,
			wantErr:       fs.ErrNotExist,
			featureGate:   true,
		},
		"path outside prefix": {
			path:          externalFile,
			allowedPrefix: allowedDir,
			wantErr:       errPathNotAllowed,
			featureGate:   true,
		},
		"relative path rejected": {
			path:          "relative/path/file",
			allowedPrefix: allowedDir,
			wantErr:       errPathNotAllowed,
			featureGate:   true,
		},
		"symlink escape rejected": {
			path:          symlink,
			allowedPrefix: allowedDir,
			wantErr:       errPathNotAllowed,
			featureGate:   true,
		},
		"SA token path rejected": {
			path:          "/var/run/secrets/kubernetes.io/serviceaccount/token",
			allowedPrefix: "/etc/multikueue/kubeconfigs",
			wantErr:       errPathNotAllowed,
			featureGate:   true,
		},
		"prefix name collision": {
			// kueue-other should not match prefix kueue
			path:          siblingFile,
			allowedPrefix: allowedDir,
			wantErr:       errPathNotAllowed,
			featureGate:   true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.MultiKueueKubeConfigPathValidation, tc.featureGate)
			_, err := validateKubeConfigPath(t.Context(), tc.path, tc.allowedPrefix)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}
		})
	}
}

// hammerSetConfigWithReader runs reader concurrently with updateConfigAndRefreshWatchers
// swapping rc.client, as a regression harness for the #12557 data race. Only meaningful
// under `go test -race`.
func hammerSetConfigWithReader(t *testing.T, reader func(ctx context.Context, rc *remoteClient)) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	rc := newTestClient(ctx, []byte(testKubeconfig("worker1")), nil, nil)
	rc.origin = defaultOrigin
	rc.adapters = map[string]jobframework.MultiKueueAdapter{}

	// Seed an initial client so the first read has a client to observe.
	if _, _, err := rc.updateConfigAndRefreshWatchers(ctx, rc.config); err != nil {
		t.Fatalf("seeding initial client: %v", err)
	}

	const iterations = 200
	var writerDone atomic.Bool
	var wg sync.WaitGroup

	// Writer: swap rc.client each iteration; fail if the update errors (swaps would stop).
	var writerErr error
	wg.Go(func() {
		defer writerDone.Store(true)
		for i := range iterations {
			cfg := &clientConfig{Kubeconfig: []byte(testKubeconfig(fmt.Sprintf("worker-%d", i)))}
			if _, _, err := rc.updateConfigAndRefreshWatchers(ctx, cfg); err != nil {
				writerErr = err
				return
			}
		}
	})

	wg.Go(func() {
		for !writerDone.Load() {
			reader(ctx, rc)
		}
	})

	wg.Wait()
	if writerErr != nil {
		t.Fatalf("writer updateConfigAndRefreshWatchers: %v", writerErr)
	}
}

func TestRemoteClientConcurrentSetConfigAndGC(t *testing.T) {
	hammerSetConfigWithReader(t, func(ctx context.Context, rc *remoteClient) {
		rc.runGC(ctx)
	})
}

func TestRemoteClientConcurrentSetConfigAndReaders(t *testing.T) {
	wlKey := client.ObjectKey{Namespace: metav1.NamespaceDefault, Name: "wl"}
	hammerSetConfigWithReader(t, func(ctx context.Context, rc *remoteClient) {
		remoteCl := rc.getClient()
		if remoteCl == nil {
			return
		}
		_ = remoteCl.Get(ctx, wlKey, &kueue.Workload{}) // workload.go-style read
		_ = remoteCl.List(ctx, &kueue.LocalQueueList{}) // capacityprovider-style read
	})
}

func TestRemoteClientRetriesInitialAdapterWatchFailure(t *testing.T) {
	cases := map[string]struct {
		restConfig *rest.Config
		// wantRetried means the worker connects and the adapter watch is retried in its goroutine;
		// otherwise the connection attempt fails and the worker stays disconnected.
		wantRetried bool
	}{
		"worker without exec credentials connects and retries the adapter watch": {
			wantRetried: true,
		},
		"worker with exec credentials fails the connection attempt": {
			restConfig: testRestConfig(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			workloadWatcher := watch.NewFake()
			adapterWatcher := watch.NewFake()
			t.Cleanup(workloadWatcher.Stop)
			t.Cleanup(adapterWatcher.Stop)
			adapterWatchEstablished := make(chan struct{})
			adapterEventConsumed := make(chan struct{})
			var adapterWatchCalls atomic.Int32
			workerClient := NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(_ context.Context, _ client.WithWatch, obj client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
					if _, isWorkload := obj.(*kueue.WorkloadList); isWorkload {
						return workloadWatcher, nil
					}
					if adapterWatchCalls.Add(1) == 1 {
						return nil, errCannotWatch
					}
					close(adapterWatchEstablished)
					return adapterWatcher, nil
				},
			}).Build())
			adapters, err := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
			if err != nil {
				t.Fatalf("getting adapters: %v", err)
			}
			rc := newTestClient(ctx, []byte("placeholder"), tc.restConfig, nil)
			var jobAdapter jobframework.MultiKueueAdapter
			for _, adapter := range adapters {
				jobAdapter = adapter
				break
			}
			rc.adapters = map[string]jobframework.MultiKueueAdapter{
				"batch/job": &testMultiKueueAdapter{
					MultiKueueAdapter: jobAdapter,
					emptyList:         &batchv1.JobList{},
					onWorkloadKeys: func() {
						close(adapterEventConsumed)
					},
				},
			}
			rc.builderOverride = func(context.Context, *clientConfig, client.Options) (SelectivelyCachingClient, error) {
				return workerClient, nil
			}
			t.Cleanup(rc.StopWatchers)

			refreshed, _, err := rc.updateConfigAndRefreshWatchers(ctx, rc.config)
			if !tc.wantRetried {
				if !errors.Is(err, errCannotWatch) {
					t.Fatalf("refreshing watchers: got error %v, want %v", err, errCannotWatch)
				}
				if rc.connState.isConnected() {
					t.Fatal("adapter watch failure left an exec-credentials worker connected")
				}
				if got := adapterWatchCalls.Load(); got != 1 {
					t.Fatalf("adapter Watch calls = %d, want 1", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error refreshing watchers: %v", err)
			}
			if !refreshed {
				t.Fatal("expected watchers to be refreshed")
			}
			if !rc.connState.isConnected() {
				t.Fatal("adapter watch failure left the worker disconnected")
			}
			select {
			case <-adapterWatchEstablished:
			case <-time.After(5 * time.Second):
				t.Fatal("adapter watcher was not retried after its initial failure")
			}
			if got := adapterWatchCalls.Load(); got != 2 {
				t.Fatalf("adapter Watch calls = %d, want 2", got)
			}
			adapterWatcher.Add(&batchv1.Job{})
			select {
			case <-adapterEventConsumed:
			case <-time.After(5 * time.Second):
				t.Fatal("replacement adapter watcher did not consume an event")
			}
			if failures, untilNext := rc.adapterWatchFailuresOlderThan(0); len(failures) != 0 || untilNext != nil {
				t.Fatalf("the reopened adapter watch is still recorded as failing: %v", failures)
			}
		})
	}
}

func TestReconnectTracksAdapterWatchFailingSince(t *testing.T) {
	const jobKind = "batch/v1, Kind=Job"
	firstFailure := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	now := firstFailure.Add(time.Hour)
	cases := map[string]struct {
		changeConfig      bool
		adapterWatchFails bool
		wantFailures      []adapterWatchFailure
	}{
		"same config keeps the first failure time of a watch that still fails": {
			adapterWatchFails: true,
			wantFailures:      []adapterWatchFailure{{kind: jobKind, since: firstFailure}},
		},
		"same config clears the failure of a watch that opens": {},
		"changed config restarts the failure time": {
			changeConfig:      true,
			adapterWatchFails: true,
			wantFailures:      []adapterWatchFailure{{kind: jobKind, since: now}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			workerClient := NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(_ context.Context, _ client.WithWatch, obj client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
					if _, isWorkload := obj.(*kueue.WorkloadList); !isWorkload && tc.adapterWatchFails {
						return nil, errCannotWatch
					}
					return watch.NewFake(), nil
				},
			}).Build())
			rc := newTestClient(ctx, []byte("placeholder"), nil, nil)
			rc.clock = testingclock.NewFakeClock(now)
			rc.adapters = map[string]jobframework.MultiKueueAdapter{
				jobKind: &testMultiKueueAdapter{emptyList: &batchv1.JobList{}},
			}
			rc.adapterWatchFailingSince = map[string]time.Time{jobKind: firstFailure}
			rc.builderOverride = func(context.Context, *clientConfig, client.Options) (SelectivelyCachingClient, error) {
				return workerClient, nil
			}
			t.Cleanup(rc.StopWatchers)

			config := rc.config
			if tc.changeConfig {
				config = &clientConfig{Kubeconfig: []byte("other")}
			}
			if _, _, err := rc.updateConfigAndRefreshWatchers(ctx, config); err != nil {
				t.Fatalf("unexpected error refreshing watchers: %v", err)
			}
			gotFailures, _ := rc.adapterWatchFailuresOlderThan(0)
			if diff := cmp.Diff(tc.wantFailures, gotFailures, cmp.AllowUnexported(adapterWatchFailure{})); diff != "" {
				t.Errorf("unexpected failing adapter watches (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestRemoteClientEstablishesDifferentWatchKindsConcurrently(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseFirstOnce sync.Once
	t.Cleanup(func() { releaseFirstOnce.Do(func() { close(releaseFirst) }) })
	firstWatcher := watch.NewFake()
	secondWatcher := watch.NewFake()
	t.Cleanup(firstWatcher.Stop)
	t.Cleanup(secondWatcher.Stop)
	var watchCalls atomic.Int32
	rc := newTestClient(ctx, []byte("placeholder"), nil, nil)
	rc.client = NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
		Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
			if watchCalls.Add(1) == 1 {
				close(firstStarted)
				<-releaseFirst
				return firstWatcher, nil
			}
			return secondWatcher, nil
		},
	}).Build())

	type establishResult struct {
		watcher watch.Interface
		err     error
	}
	firstResult := make(chan establishResult, 1)
	go func() {
		watcher, err := rc.newWatcher(ctx, "batch/v1, Kind=Job", &testMultiKueueWatcher{emptyList: &batchv1.JobList{}})
		firstResult <- establishResult{watcher: watcher, err: err}
	}()

	<-firstStarted
	workloadWatcher, err := rc.newWatcher(ctx, "Workload.kueue.x-k8s.io", &workloadKueueWatcher{})
	if err != nil {
		t.Fatalf("establishing workload watcher while adapter watcher is pending: %v", err)
	}
	workloadWatcher.Stop()
	releaseFirstOnce.Do(func() { close(releaseFirst) })
	result := <-firstResult
	if result.err != nil {
		t.Fatalf("establishing adapter watcher: %v", result.err)
	}
	result.watcher.Stop()
}

func TestAdapterWatchRetriesReplacementFailureWithoutDisconnectingWorker(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	firstWatcher := watch.NewFake()
	secondWatcher := watch.NewFake()
	t.Cleanup(secondWatcher.Stop)
	replacementFailed := make(chan struct{})
	replacementStarted := make(chan struct{})
	replacementConsumed := make(chan struct{})
	var watchCalls atomic.Int32
	rc := newTestClient(ctx, []byte("placeholder"), nil, nil)
	fakeClock := testingclock.NewFakeClock(time.Now())
	rc.clock = fakeClock
	rc.client = NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
		Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
			switch watchCalls.Add(1) {
			case 1:
				return firstWatcher, nil
			case 2:
				close(replacementFailed)
				return nil, errCannotWatch
			case 3:
				close(replacementStarted)
				return secondWatcher, nil
			default:
				return secondWatcher, nil
			}
		},
	}).Build())
	rc.connState.markConnected()

	watchCtx, cancel := context.WithCancel(ctx)
	rc.setWatchCancel(cancel)
	t.Cleanup(rc.StopWatchers)

	adapterWatcher := &testMultiKueueWatcher{
		emptyList: &batchv1.JobList{},
		onWorkloadKeys: func() {
			select {
			case <-replacementConsumed:
			default:
				close(replacementConsumed)
			}
		},
	}
	adapterWatch, err := rc.newWatcher(watchCtx, "batch/v1, Kind=Job", adapterWatcher)
	if err != nil {
		t.Fatalf("unexpected error establishing adapter watcher: %v", err)
	}
	startWatcher := rc.startWatcher(watchCtx, "batch/v1, Kind=Job", adapterWatcher, adapterWatch)
	startWatcher()
	firstWatcher.Stop()

	// The watch ended right after it opened, so the watcher backs off before reopening it.
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		return fakeClock.HasWaiters(), nil
	}); err != nil {
		t.Fatalf("watcher did not back off: %v", err)
	}
	fakeClock.Step(retryAfter(1))

	select {
	case <-replacementFailed:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement adapter watcher did not fail")
	}
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		return fakeClock.HasWaiters(), nil
	}); err != nil {
		t.Fatalf("watcher did not back off after the failed replacement: %v", err)
	}
	failures, _ := rc.adapterWatchFailuresOlderThan(0)
	if diff := cmp.Diff([]adapterWatchFailure{{kind: "batch/v1, Kind=Job", since: fakeClock.Now()}}, failures, cmp.AllowUnexported(adapterWatchFailure{})); diff != "" {
		t.Fatalf("unexpected failing adapter watches (-want/+got):\n%s", diff)
	}
	fakeClock.Step(retryAfter(2))
	select {
	case <-replacementStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("adapter watcher was not re-established after a failed replacement")
	}
	secondWatcher.Add(&batchv1.Job{})
	select {
	case <-replacementConsumed:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement adapter watcher did not consume an event")
	}
	if !rc.connState.isConnected() {
		t.Fatal("adapter watcher ending marked the worker disconnected")
	}
	if failures, untilNext := rc.adapterWatchFailuresOlderThan(0); len(failures) != 0 || untilNext != nil {
		t.Fatalf("the reopened adapter watch is still recorded as failing: %v", failures)
	}
}

func TestRemoteClientStopsCompletedWatch(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	watchCtx, cancel := context.WithCancel(ctx)
	completedWatch := &testWatch{
		result:  make(chan watch.Event),
		stopped: make(chan struct{}),
		onStop:  cancel,
	}
	rc := newTestClient(ctx, []byte("placeholder"), nil, nil)
	rc.setWatchCancel(cancel)
	t.Cleanup(rc.StopWatchers)

	startWatcher := rc.startWatcher(watchCtx, "batch/v1, Kind=Job", &testMultiKueueWatcher{emptyList: &batchv1.JobList{}}, completedWatch)
	startWatcher()
	close(completedWatch.result)

	select {
	case <-completedWatch.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("completed watcher was not stopped")
	}
}

func TestStopWatchersJoinsParkedWatcher(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	fw := watch.NewFake()
	t.Cleanup(fw.Stop)

	rc := newTestClient(ctx, []byte("placeholder"), nil, nil)
	rc.client = NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
		Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
			return fw, nil
		},
	}).Build())

	watchCtx, cancel := context.WithCancel(ctx)
	rc.setWatchCancel(cancel)

	workloadWatch, err := rc.newWatcher(watchCtx, "Workload", &workloadKueueWatcher{})
	if err != nil {
		t.Fatalf("unexpected error establishing the watcher: %v", err)
	}
	startWatcher := rc.startWatcher(watchCtx, "Workload", &workloadKueueWatcher{}, workloadWatch)
	startWatcher()

	stopped := make(chan struct{})
	go func() {
		rc.StopWatchers()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(30 * time.Second):
		t.Fatal("StopWatchers did not return: the watcher goroutine was never joined")
	}
}

func TestStopWatchersStopsRemoteWatch(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	fw := watch.NewFake()

	rc := newTestClient(ctx, []byte("placeholder"), nil, nil)
	rc.client = NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
		Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
			return fw, nil
		},
	}).Build())

	watchCtx, cancel := context.WithCancel(ctx)
	rc.setWatchCancel(cancel)

	workloadWatch, err := rc.newWatcher(watchCtx, "Workload", &workloadKueueWatcher{})
	if err != nil {
		t.Fatalf("unexpected error establishing the watcher: %v", err)
	}
	// Cancel before the watcher goroutine starts, so it exits before its first loop check.
	cancel()
	startWatcher := rc.startWatcher(watchCtx, "Workload", &workloadKueueWatcher{}, workloadWatch)
	startWatcher()
	rc.StopWatchers()

	if !fw.IsStopped() {
		t.Error("the remote watch was not stopped after its watcher goroutine exited")
	}
}

func TestStopWatchersDuringWatchOpenIsNotAWatchFailure(t *testing.T) {
	cases := map[string]struct {
		kind    string
		watcher jobframework.MultiKueueWatcher
	}{
		"Workload watch": {
			kind:    "Workload.kueue.x-k8s.io",
			watcher: &workloadKueueWatcher{},
		},
		"adapter watch": {
			kind:    "batch/v1, Kind=Job",
			watcher: &testMultiKueueWatcher{emptyList: &batchv1.JobList{}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			watchStarted := make(chan struct{})
			cluster := utiltestingapi.MakeMultiKueueCluster("worker1").Obj()
			localClient := getClientBuilder(ctx).WithObjects(cluster).Build()
			watchEndedCh := make(chan event.GenericEvent, 1)
			rc := newRemoteClient(localClient, nil, watchEndedCh, nil, defaultOrigin, "worker1", nil)
			rc.client = NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
					close(watchStarted)
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}).Build())
			rc.connState.markConnected()

			watchCtx, cancel := context.WithCancel(ctx)
			rc.setWatchCancel(cancel)
			t.Cleanup(rc.StopWatchers)

			rc.startWatcher(watchCtx, tc.kind, tc.watcher, nil)()
			select {
			case <-watchStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("the watch was not opened")
			}
			rc.StopWatchers()

			if !rc.connState.isConnected() {
				t.Error("stopping the watchers while the watch was opening disconnected the worker")
			}
			select {
			case <-watchEndedCh:
				t.Error("stopping the watchers while the watch was opening queued a reconcile")
			default:
			}
			failures, _ := rc.adapterWatchFailuresOlderThan(0)
			if diff := cmp.Diff([]adapterWatchFailure(nil), failures, cmp.AllowUnexported(adapterWatchFailure{})); diff != "" {
				t.Errorf("unexpected failing adapter watches (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestFailedReconnectDuringWorkloadWatchOpenIsRetried(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	cluster := utiltestingapi.MakeMultiKueueCluster("worker1").
		KubeConfig(kueue.SecretLocationType, "worker1").
		Generation(1).
		Obj()
	secret := makeTestSecret("worker1", testKubeconfig("invalid"))
	c := getClientBuilder(ctx).
		WithObjects(cluster, &secret).
		WithStatusSubresource(&kueue.MultiKueueCluster{}).
		Build()
	reconciler := newClustersReconciler(c, TestNamespace, withEventRecorder(&utiltesting.EventRecorder{}))
	reconciler.rootContext = ctx

	watchStarted := make(chan struct{})
	rc := newTestClient(ctx, []byte(testKubeconfig("worker1")), nil, nil)
	rc.client = NewNeverCachingClient(getClientBuilder(ctx).WithInterceptorFuncs(interceptor.Funcs{
		Watch: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
			close(watchStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}).Build())
	rc.connState.markConnected()
	watchLostAt := time.Now().Add(-time.Minute)
	rc.connState.recordPendingDisconnect(watchLostAt)
	reconciler.remoteClients["worker1"] = rc

	watchCtx, cancel := context.WithCancel(ctx)
	rc.setWatchCancel(cancel)
	t.Cleanup(rc.StopWatchers)
	rc.startWatcher(watchCtx, "Workload.kueue.x-k8s.io", &workloadKueueWatcher{}, nil)()
	select {
	case <-watchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch was not opened")
	}

	gotResult, err := reconciler.Reconcile(ctx, reconcile.Request{Name: "worker1"})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if diff := cmp.Diff(reconcile.Result{RequeueAfter: 5 * time.Second}, gotResult); diff != "" {
		t.Errorf("unexpected reconcile result (-want/+got):\n%s", diff)
	}
	if rc.connState.isConnected() {
		t.Error("the worker is still connected after the reconnect failed")
	}
	if diff := cmp.Diff(&watchLostAt, rc.connState.lostSince()); diff != "" {
		t.Errorf("unexpected time of the connection loss (-want/+got):\n%s", diff)
	}
}

func TestClientConfigToRESTConfig(t *testing.T) {
	testKubeconfigData := []byte(testKubeconfig("worker1"))
	existingRateLimiter := flowcontrol.NewFakeNeverRateLimiter()
	cases := map[string]struct {
		config                  *clientConfig
		enableFeatureGate       bool
		wantQPS                 float32
		wantBurst               int
		wantRateLimiter         bool
		wantRateLimiterReplaced bool
	}{
		"feature disabled with Kubeconfig": {
			config: &clientConfig{
				Kubeconfig:       testKubeconfigData,
				ClientConnection: &configapi.ClientConnection{QPS: new(float32(100)), Burst: new(int32(200))},
			},
			wantQPS:   0,
			wantBurst: 0,
		},
		"feature disabled with RestConfig": {
			config: &clientConfig{
				RestConfig:       &rest.Config{QPS: 5, Burst: 10},
				ClientConnection: &configapi.ClientConnection{QPS: new(float32(100)), Burst: new(int32(200))},
			},
			wantQPS:   5,
			wantBurst: 10,
		},
		"feature enabled with nil ClientConnection and Kubeconfig": {
			enableFeatureGate: true,
			config:            &clientConfig{Kubeconfig: testKubeconfigData},
			wantQPS:           0,
			wantBurst:         0,
		},
		"feature enabled with nil ClientConnection and RestConfig": {
			enableFeatureGate: true,
			config:            &clientConfig{RestConfig: &rest.Config{QPS: 5, Burst: 10}},
			wantQPS:           5,
			wantBurst:         10,
		},
		"feature enabled with empty ClientConnection": {
			enableFeatureGate: true,
			config:            &clientConfig{Kubeconfig: testKubeconfigData, ClientConnection: &configapi.ClientConnection{}},
			wantQPS:           0, wantBurst: 0,
		},
		"feature enabled with custom QPS and Burst and Kubeconfig": {
			enableFeatureGate: true,
			config: &clientConfig{
				Kubeconfig:       testKubeconfigData,
				ClientConnection: &configapi.ClientConnection{QPS: new(float32(100)), Burst: new(int32(200))},
			},
			wantQPS: 100, wantBurst: 200, wantRateLimiter: true,
		},
		"feature enabled with custom QPS and Burst and RestConfig": {
			enableFeatureGate: true,
			config: &clientConfig{
				RestConfig:       &rest.Config{QPS: 5, Burst: 10},
				ClientConnection: &configapi.ClientConnection{QPS: new(float32(100)), Burst: new(int32(200))},
			},
			wantQPS: 100, wantBurst: 200, wantRateLimiter: true,
		},
		"feature enabled with QPS-only and Kubeconfig": {
			enableFeatureGate: true,
			config: &clientConfig{
				Kubeconfig:       testKubeconfigData,
				ClientConnection: &configapi.ClientConnection{QPS: new(float32(100))},
			},
			wantQPS: 100, wantBurst: 0, wantRateLimiter: true,
		},
		"feature enabled with QPS-only and RestConfig": {
			enableFeatureGate: true,
			config: &clientConfig{
				RestConfig:       &rest.Config{Burst: 10},
				ClientConnection: &configapi.ClientConnection{QPS: new(float32(100))},
			},
			wantQPS: 100, wantBurst: 10, wantRateLimiter: true,
		},
		"feature enabled with Burst-only and Kubeconfig": {
			enableFeatureGate: true,
			config: &clientConfig{
				Kubeconfig:       testKubeconfigData,
				ClientConnection: &configapi.ClientConnection{Burst: new(int32(200))},
			},
			wantQPS: 0, wantBurst: 200, wantRateLimiter: true,
		},
		"feature enabled with Burst-only and RestConfig": {
			enableFeatureGate: true,
			config: &clientConfig{
				RestConfig:       &rest.Config{QPS: 5},
				ClientConnection: &configapi.ClientConnection{Burst: new(int32(200))},
			},
			wantQPS: 5, wantBurst: 200, wantRateLimiter: true,
		},
		"feature enabled replaces existing RateLimiter": {
			enableFeatureGate: true,
			config: &clientConfig{
				RestConfig:       &rest.Config{QPS: 5, Burst: 10, RateLimiter: existingRateLimiter},
				ClientConnection: &configapi.ClientConnection{Burst: new(int32(200))},
			},
			wantQPS: 5, wantBurst: 200, wantRateLimiter: true, wantRateLimiterReplaced: true,
		},
		"feature enabled with negative QPS disables rate limiting": {
			enableFeatureGate: true,
			config: &clientConfig{
				Kubeconfig:       testKubeconfigData,
				ClientConnection: &configapi.ClientConnection{QPS: new(float32(-1)), Burst: new(int32(200))},
			},
			wantQPS: -1, wantBurst: 200,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.MultiKueueReuseClientConnectionConfigForWorkers, tc.enableFeatureGate)
			restConfig, err := tc.config.toRESTConfig()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if restConfig.QPS != tc.wantQPS || restConfig.Burst != tc.wantBurst {
				t.Errorf("unexpected QPS/Burst: want %v/%v, got %v/%v", tc.wantQPS, tc.wantBurst, restConfig.QPS, restConfig.Burst)
			}
			if got := restConfig.RateLimiter != nil; got != tc.wantRateLimiter {
				t.Errorf("unexpected RateLimiter presence: want %t, got %t", tc.wantRateLimiter, got)
			}
			if tc.wantRateLimiterReplaced && restConfig.RateLimiter == tc.config.RestConfig.RateLimiter {
				t.Error("expected configured QPS/Burst to replace the existing RateLimiter")
			}
		})
	}
}

func TestClientConfigRateLimiterSharedAcrossRESTConfigCopies(t *testing.T) {
	config := &clientConfig{
		Kubeconfig: []byte(testKubeconfig("worker1")),
		ClientConnection: &configapi.ClientConnection{
			QPS:   new(float32(0.0001)),
			Burst: new(int32(1)),
		},
	}

	restConfig, err := config.toRESTConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	directClientConfig := rest.CopyConfig(restConfig)
	cacheConfig := rest.CopyConfig(restConfig)

	if directClientConfig.RateLimiter != cacheConfig.RateLimiter {
		t.Fatal("expected direct client and remote cache configs to share the same RateLimiter")
	}
	if !directClientConfig.RateLimiter.TryAccept() {
		t.Fatal("expected the shared RateLimiter to allow its initial request")
	}
	if cacheConfig.RateLimiter.TryAccept() {
		t.Fatal("expected the remote cache to observe the token consumed by the direct client")
	}
}

func TestClustersReconcilerWorkerClientConstruction(t *testing.T) {
	cases := map[string]struct {
		enableFeatureGate bool
		clientConn        *configapi.ClientConnection
		wantQPS           float32
		wantBurst         int
		wantRateLimiter   bool
	}{
		"feature enabled propagates configured QPS and Burst": {
			enableFeatureGate: true,
			clientConn:        &configapi.ClientConnection{QPS: new(float32(120)), Burst: new(int32(240))},
			wantQPS:           120,
			wantBurst:         240,
			wantRateLimiter:   true,
		},
		"feature disabled preserves default behavior": {
			clientConn: &configapi.ClientConnection{QPS: new(float32(120)), Burst: new(int32(240))},
			wantQPS:    0,
			wantBurst:  0,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.MultiKueueReuseClientConnectionConfigForWorkers, tc.enableFeatureGate)
			ctx, _ := utiltesting.ContextWithLog(t)
			cluster := utiltestingapi.MakeMultiKueueCluster("worker1").
				KubeConfig(kueue.SecretLocationType, "worker1").
				Generation(1).
				Obj()

			c := getClientBuilder(ctx).
				WithObjects(cluster, new(makeTestSecret("worker1", testKubeconfig("worker1")))).
				WithStatusSubresource(&kueue.MultiKueueCluster{}).
				Build()

			adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
			reconciler := newClustersReconciler(c, TestNamespace,
				withAdapters(adapters),
				withEventRecorder(&utiltesting.EventRecorder{}),
				withClientConnection(tc.clientConn),
			)
			reconciler.rootContext = ctx

			var constructedRESTConfig *rest.Config
			reconciler.builderOverride = func(builderCtx context.Context, cfg *clientConfig, opts client.Options) (SelectivelyCachingClient, error) {
				var err error
				constructedRESTConfig, err = cfg.toRESTConfig()
				if err != nil {
					return nil, err
				}
				return fakeClientBuilder(ctx)(builderCtx, cfg, opts)
			}

			if _, err := reconciler.Reconcile(ctx, reconcile.Request{Name: "worker1"}); err != nil {
				t.Fatalf("unexpected reconcile error: %v", err)
			}

			rc, found := reconciler.remoteClients["worker1"]
			if !found {
				t.Fatalf("expected remote client for worker1 to be registered")
			}
			defer rc.StopWatchers()

			if constructedRESTConfig == nil {
				t.Fatalf("expected worker-client builder to be invoked")
			}
			if constructedRESTConfig.QPS != tc.wantQPS || constructedRESTConfig.Burst != tc.wantBurst {
				t.Errorf("unexpected constructed client QPS/Burst: want %v/%v, got %v/%v", tc.wantQPS, tc.wantBurst, constructedRESTConfig.QPS, constructedRESTConfig.Burst)
			}
			if got := constructedRESTConfig.RateLimiter != nil; got != tc.wantRateLimiter {
				t.Errorf("unexpected constructed client RateLimiter presence: want %t, got %t", tc.wantRateLimiter, got)
			}
		})
	}
}

func TestClustersReconcilerClearsMetricsOfRemovedCluster(t *testing.T) {
	counters := map[string]*prometheus.CounterVec{
		"dispatched": metrics.MultiKueueWorkloadsDispatchedTotal,
		"admitted":   metrics.MultiKueueWorkloadsAdmittedTotal,
		"evicted":    metrics.MultiKueueWorkloadsEvictedTotal,
	}
	for _, vec := range counters {
		vec.Reset()
		t.Cleanup(vec.Reset)
	}

	ctx, _ := utiltesting.ContextWithLog(t)
	adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
	reconciler := newClustersReconciler(getClientBuilder(ctx).Build(), TestNamespace,
		withAdapters(adapters),
		withEventRecorder(&utiltesting.EventRecorder{}),
	)

	// The same ClusterQueue references both workers.
	for _, cluster := range []string{"worker1", "worker2"} {
		metrics.ReportMultiKueueWorkloadDispatched("cq1", cluster, nil)
		metrics.ReportMultiKueueWorkloadAdmitted("cq1", cluster, nil)
		metrics.ReportMultiKueueWorkloadEvicted("cq1", cluster, kueue.WorkloadEvictedByPreemption, nil)
	}

	// worker1 has no MultiKueueCluster, as after its deletion.
	if _, err := reconciler.Reconcile(ctx, reconcile.Request{Name: "worker1"}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	// worker1 series are dropped, while other clusters keep their series.
	for name, vec := range counters {
		if got := len(testingmetrics.CollectFilteredGaugeVec(vec, map[string]string{"cluster": "worker1"})); got != 0 {
			t.Errorf("expected worker1 %s series to be dropped, got %d series", name, got)
		}
		if got := len(testingmetrics.CollectFilteredGaugeVec(vec, map[string]string{"cluster": "worker2"})); got != 1 {
			t.Errorf("expected worker2 %s series to remain, got %d series", name, got)
		}
	}
}

func TestShouldWatchClusterProfiles(t *testing.T) {
	cases := map[string]struct {
		gateEnabled bool
		crdPresent  bool
		want        bool
	}{
		"gate off, crd absent":  {gateEnabled: false, crdPresent: false, want: false},
		"gate off, crd present": {gateEnabled: false, crdPresent: true, want: false},
		// Regression for issue 17133: gate on without the CRD must not register
		// the watch, otherwise cache sync fails and the manager exits.
		"gate on, crd absent":  {gateEnabled: true, crdPresent: false, want: false},
		"gate on, crd present": {gateEnabled: true, crdPresent: true, want: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.MultiKueueClusterProfile, tc.gateEnabled)
			c := &clustersReconciler{clusterProfileCRDPresent: tc.crdPresent}
			if got := c.shouldWatchClusterProfiles(); got != tc.want {
				t.Errorf("shouldWatchClusterProfiles() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReconnectResync(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	now := metav1.Now()
	finished := func(reason string) metav1.Condition {
		return metav1.Condition{
			Type:               kueue.WorkloadFinished,
			Status:             metav1.ConditionTrue,
			Reason:             reason,
			LastTransitionTime: now,
		}
	}
	workloads := []kueue.Workload{
		*utiltestingapi.MakeWorkload("running", TestNamespace).ClusterName("worker1").Obj(),
		*utiltestingapi.MakeWorkload("nominated", TestNamespace).NominatedClusterNames("worker1").Obj(),
		*utiltestingapi.MakeWorkload("on-other-cluster", TestNamespace).ClusterName("worker2").Obj(),
		*utiltestingapi.MakeWorkload("finished", TestNamespace).
			ClusterName("worker1").
			Condition(finished(kueue.WorkloadFinishedReasonSucceeded)).
			Obj(),
		*utiltestingapi.MakeWorkload("finished-deleting", TestNamespace).
			ClusterName("worker1").
			Condition(finished(kueue.WorkloadFinishedReasonSucceeded)).
			Finalizers(kueue.ResourceInUseFinalizerName).
			DeletionTimestamp(now.Time).
			Obj(),
		*utiltestingapi.MakeWorkload("replaced-slice", TestNamespace).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			ClusterName("worker1").
			Condition(finished(kueue.WorkloadSliceReplaced)).
			Obj(),
		// Quota reserved and pending on a check whose config lists worker1, but not nominated on it,
		// for example because worker1 was disconnected when the workload was nominated.
		*utiltestingapi.MakeWorkload("pending-not-nominated", TestNamespace).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now.Time).
			NominatedClusterNames("worker2").
			AdmissionCheck(kueue.AdmissionCheckState{Name: "mk-check", State: kueue.CheckStatePending}).
			Obj(),
		// Pending on a check whose config lists worker1, but without a quota reservation.
		*utiltestingapi.MakeWorkload("pending-no-quota", TestNamespace).
			AdmissionCheck(kueue.AdmissionCheckState{Name: "mk-check", State: kueue.CheckStatePending}).
			Obj(),
		*utiltestingapi.MakeWorkload("ready-check", TestNamespace).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now.Time).
			AdmissionCheck(kueue.AdmissionCheckState{Name: "mk-check", State: kueue.CheckStateReady}).
			Obj(),
		*utiltestingapi.MakeWorkload("pending-on-other-config", TestNamespace).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now.Time).
			AdmissionCheck(kueue.AdmissionCheckState{Name: "other-check", State: kueue.CheckStatePending}).
			Obj(),
		*utiltestingapi.MakeWorkload("pending-finished", TestNamespace).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now.Time).
			AdmissionCheck(kueue.AdmissionCheckState{Name: "mk-check", State: kueue.CheckStatePending}).
			Condition(finished(kueue.WorkloadFinishedReasonSucceeded)).
			Obj(),
	}
	kubeconfig := testKubeconfig("worker1")
	cluster := utiltestingapi.MakeMultiKueueCluster("worker1").
		KubeConfig(kueue.SecretLocationType, "worker1").
		Generation(1).
		Obj()
	secret := makeTestSecret("worker1", kubeconfig)
	config := utiltestingapi.MakeMultiKueueConfig("config").Clusters("worker1", "worker2").Obj()
	check := utiltestingapi.MakeAdmissionCheck("mk-check").
		ControllerName(kueue.MultiKueueControllerName).
		Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config").
		Obj()
	otherConfig := utiltestingapi.MakeMultiKueueConfig("other-config").Clusters("worker2").Obj()
	otherCheck := utiltestingapi.MakeAdmissionCheck("other-check").
		ControllerName(kueue.MultiKueueControllerName).
		Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "other-config").
		Obj()
	c := getClientBuilder(ctx).
		WithObjects(cluster, &secret, config, check, otherConfig, otherCheck).
		WithLists(&kueue.WorkloadList{Items: workloads}).
		WithStatusSubresource(&kueue.MultiKueueCluster{}).
		Build()
	adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
	reconciler := newClustersReconciler(c, TestNamespace,
		withAdapters(adapters),
		withClusterProfileAccessProvider(&testClusterProfileAccessProvider{}),
	)
	reconciler.rootContext = ctx
	reconciler.builderOverride = fakeClientBuilder(ctx)

	// A worker that was connected with the same kubeconfig and lost its connection:
	// a non-nil client means it was connected before, the unchanged config means this
	// is not a config change, and a new remoteClient starts disconnected.
	rc := newRemoteClient(c, reconciler.wlUpdateCh, reconciler.watchEndedCh, reconciler.cqUpdateCh, defaultOrigin, "worker1", adapters)
	rc.builderOverride = reconciler.builderOverride
	rc.config = &clientConfig{Kubeconfig: []byte(kubeconfig)}
	rc.client = NewNeverCachingClient(getClientBuilder(ctx).Build())
	reconciler.remoteClients["worker1"] = rc
	t.Cleanup(rc.StopWatchers)

	// Reconnect: the reconcile re-establishes the watchers of the disconnected worker,
	// which triggers the resync.
	if _, err := reconciler.Reconcile(ctx, reconcile.Request{Name: "worker1"}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if !rc.connState.isConnected() {
		t.Fatal("expected the worker to be reconnected")
	}

	type enqueued struct {
		name     string
		priority int
	}
	var gotEnqueued []enqueued
	for len(reconciler.wlUpdateCh) > 0 {
		e := (<-reconciler.wlUpdateCh).Object
		gotEnqueued = append(gotEnqueued, enqueued{name: e.workload.Name, priority: ptr.Deref(e.priority, 0)})
	}
	// Finished workloads are skipped, and the others are requeued at low priority. This includes
	// the workloads with a quota reservation that are pending on a check using the worker, even
	// when they are not nominated on it. Workloads pending on a check whose config does not list
	// the worker, whose check is not pending, or without a quota reservation, are not requeued.
	wantEnqueued := []enqueued{
		{name: "finished-deleting", priority: handler.LowPriority},
		{name: "nominated", priority: handler.LowPriority},
		{name: "pending-not-nominated", priority: handler.LowPriority},
		{name: "running", priority: handler.LowPriority},
	}
	if diff := cmp.Diff(wantEnqueued, gotEnqueued, cmp.AllowUnexported(enqueued{}),
		cmpopts.SortSlices(func(a, b enqueued) bool { return a.name < b.name })); diff != "" {
		t.Errorf("unexpected enqueued workloads (-want/+got):\n%s", diff)
	}

	// The re-established watch replays existing remote objects as ADDED events, which
	// are requeued at low priority too, while changes on the worker keep the default priority.
	nextEnqueued := func() enqueued {
		t.Helper()
		select {
		case e := <-reconciler.wlUpdateCh:
			return enqueued{name: e.Object.workload.Name, priority: ptr.Deref(e.Object.priority, 0)}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for a workload event")
			return enqueued{}
		}
	}
	// The fake client does not replay existing objects, so create the remote Workload
	// to get an ADDED event. A Workload created on the worker is also an ADDED event,
	// and the watch cannot tell it from a replayed one.
	remoteWl := utiltestingapi.MakeWorkload("running", TestNamespace).Label(kueue.MultiKueueOriginLabel, defaultOrigin).Obj()
	if err := rc.client.Create(ctx, remoteWl); err != nil {
		t.Fatalf("unexpected error creating the remote workload: %v", err)
	}
	if diff := cmp.Diff(enqueued{name: "running", priority: handler.LowPriority}, nextEnqueued(), cmp.AllowUnexported(enqueued{})); diff != "" {
		t.Errorf("unexpected event for an added remote workload (-want/+got):\n%s", diff)
	}
	remoteWl.Labels["changed"] = "true"
	if err := rc.client.Update(ctx, remoteWl); err != nil {
		t.Fatalf("unexpected error updating the remote workload: %v", err)
	}
	if diff := cmp.Diff(enqueued{name: "running", priority: 0}, nextEnqueued(), cmp.AllowUnexported(enqueued{})); diff != "" {
		t.Errorf("unexpected event for a modified remote workload (-want/+got):\n%s", diff)
	}

	// Non-AllAtOnce dispatchers (e.g. Incremental) do not nominate reconnected workers on
	// reconcile, so pending non-nominated workloads must not be requeued.
	incReconciler := newClustersReconciler(c, TestNamespace,
		withAdapters(adapters),
		withClusterProfileAccessProvider(&testClusterProfileAccessProvider{}),
		withClustersDispatcherName(configapi.MultiKueueDispatcherModeIncremental),
	)
	incReconciler.rootContext = ctx
	incReconciler.builderOverride = fakeClientBuilder(ctx)
	incRC := newRemoteClient(c, incReconciler.wlUpdateCh, incReconciler.watchEndedCh, incReconciler.cqUpdateCh, defaultOrigin, "worker1", adapters)
	incRC.dispatcherName = incReconciler.dispatcherName
	incRC.builderOverride = incReconciler.builderOverride
	incRC.config = &clientConfig{Kubeconfig: []byte(kubeconfig)}
	incRC.client = NewNeverCachingClient(getClientBuilder(ctx).Build())
	incReconciler.remoteClients["worker1"] = incRC
	t.Cleanup(incRC.StopWatchers)

	if _, err := incReconciler.Reconcile(ctx, reconcile.Request{Name: "worker1"}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	var gotIncEnqueued []enqueued
	for len(incReconciler.wlUpdateCh) > 0 {
		e := (<-incReconciler.wlUpdateCh).Object
		gotIncEnqueued = append(gotIncEnqueued, enqueued{name: e.workload.Name, priority: ptr.Deref(e.priority, 0)})
	}
	wantIncEnqueued := []enqueued{
		{name: "finished-deleting", priority: handler.LowPriority},
		{name: "nominated", priority: handler.LowPriority},
		{name: "running", priority: handler.LowPriority},
	}
	if diff := cmp.Diff(wantIncEnqueued, gotIncEnqueued, cmp.AllowUnexported(enqueued{}),
		cmpopts.SortSlices(func(a, b enqueued) bool { return a.name < b.name })); diff != "" {
		t.Errorf("unexpected enqueued workloads for Incremental dispatcher (-want/+got):\n%s", diff)
	}
}

const backgroundTestTimeout = 5 * time.Second

func TestBackgroundWorkers(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.MultiKueueConnectInBackground, true)
	ctx, _ := utiltesting.ContextWithLog(t)
	slow := utiltestingapi.MakeMultiKueueCluster("slow").KubeConfig(kueue.SecretLocationType, "slow").Obj()
	fast := utiltestingapi.MakeMultiKueueCluster("fast").KubeConfig(kueue.SecretLocationType, "fast").Obj()
	slowSecret := makeTestSecret("slow", testKubeconfig("slow"))
	fastSecret := makeTestSecret("fast", testKubeconfig("fast"))
	var clusterReadUnavailable atomic.Bool
	local := getClientBuilder(ctx).WithObjects(slow, fast, &slowSecret, &fastSecret).
		WithStatusSubresource(slow, fast).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*kueue.MultiKueueCluster); ok && clusterReadUnavailable.Load() {
				return errors.New("cluster temporarily unavailable")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	reconciler := newClustersReconciler(local, TestNamespace)
	reconciler.rootContext = ctx
	entered := make(chan struct{})
	release := make(chan struct{})
	var slowCalls, fastCalls atomic.Int32
	build := fakeClientBuilder(ctx)
	reconciler.builderOverride = func(builderCtx context.Context, cfg *clientConfig, opts client.Options) (SelectivelyCachingClient, error) {
		if string(cfg.Kubeconfig) == string(slowSecret.Data[kueue.MultiKueueConfigSecretKey]) {
			if slowCalls.Add(1) == 1 {
				close(entered)
			}
			select {
			case <-release:
			case <-time.After(backgroundTestTimeout):
				return nil, errors.New("slow builder timed out waiting for release")
			case <-builderCtx.Done():
				return nil, builderCtx.Err()
			}
		} else {
			fastCalls.Add(1)
		}
		return build(builderCtx, cfg, opts)
	}
	t.Cleanup(func() {
		for _, rc := range reconciler.remoteClients {
			rc.StopWatchers()
		}
	})
	wantActive := utiltestingapi.MakeMultiKueueCluster("").Active(metav1.ConditionTrue, "Active", "Connected", 0).Obj().Status

	for _, step := range []struct {
		name       string
		fromEvent  bool
		wantActive bool
	}{
		{name: slow.Name},
		{name: slow.Name},
		{name: fast.Name},
		{name: fast.Name, fromEvent: true, wantActive: true},
		{name: slow.Name, fromEvent: true, wantActive: true},
		{name: slow.Name, wantActive: true},
	} {
		req := reconcile.Request{Name: step.name}
		if step.fromEvent {
			if step.name == slow.Name {
				clusterReadUnavailable.Store(true)
				close(release)
			}
			select {
			case e := <-reconciler.watchEndedCh:
				clusterReadUnavailable.Store(false)
				req.NamespacedName = client.ObjectKeyFromObject(e.Object)
				if diff := cmp.Diff(utiltestingapi.MakeMultiKueueCluster(step.name).Obj(), e.Object); diff != "" {
					t.Fatalf("unexpected cluster event (-want/+got):\n%s", diff)
				}
			case <-time.After(backgroundTestTimeout):
				t.Fatalf("timed out waiting for %s's completion event", step.name)
			}
		}
		result, err := reconciler.Reconcile(ctx, req)
		if err != nil {
			t.Fatalf("reconcile %s: %v", req.Name, err)
		}
		if diff := cmp.Diff(reconcile.Result{}, result); diff != "" {
			t.Fatalf("unexpected result for %s (-want/+got):\n%s", req.Name, diff)
		}
		cluster := &kueue.MultiKueueCluster{}
		if err := local.Get(ctx, req.NamespacedName, cluster); err != nil {
			t.Fatal(err)
		}
		var wantStatus kueue.MultiKueueClusterStatus
		if step.wantActive {
			wantStatus = wantActive
		}
		if diff := cmp.Diff(wantStatus, cluster.Status, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); diff != "" {
			t.Fatalf("unexpected status for %s (-want/+got):\n%s", req.Name, diff)
		}
		if step.name == slow.Name && !step.wantActive {
			if !utiltesting.AwaitBranch(entered) {
				t.Fatal("slow builder did not start")
			}
			if diff := cmp.Diff(int32(1), slowCalls.Load()); diff != "" {
				t.Fatalf("unexpected slow builder calls (-want/+got):\n%s", diff)
			}
		}
	}
	if diff := cmp.Diff([]int32{1, 1}, []int32{slowCalls.Load(), fastCalls.Load()}); diff != "" {
		t.Errorf("unexpected builder calls (-want/+got):\n%s", diff)
	}
}

func TestBackgroundCompletionShutdown(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.MultiKueueConnectInBackground, true)
	ctx, cancel := context.WithCancel(t.Context())
	rc := &remoteClient{clusterName: "worker", watchEndedCh: make(chan event.GenericEvent)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		rc.queueConnectionAttemptEndedEvent(ctx)
	}()
	cancel()
	if !utiltesting.AwaitBranch(done) {
		t.Fatal("completion notification blocked after shutdown")
	}
}

func TestBackgroundBackoff(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.MultiKueueConnectInBackground, true)
	cases := map[string]struct {
		queueDelay time.Duration
		wantPause  time.Duration
	}{
		"consumed immediately":              {wantPause: 5 * time.Second},
		"consumed during backoff":           {queueDelay: 2 * time.Second, wantPause: 3 * time.Second},
		"consumed after the retry deadline": {queueDelay: 6 * time.Second, wantPause: time.Nanosecond},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cluster := utiltestingapi.MakeMultiKueueCluster("worker").KubeConfig(kueue.SecretLocationType, "worker").Generation(1).Obj()
			secret := makeTestSecret("worker", testKubeconfig("nowatch"))
			local := getClientBuilder(ctx).WithObjects(cluster, &secret).WithStatusSubresource(cluster).Build()
			reconciler := newClustersReconciler(local, TestNamespace)
			reconciler.rootContext = ctx
			reconciler.builderOverride = fakeClientBuilder(ctx)
			rc := reconciler.findOrCreateRemoteClient(cluster.Name, defaultOrigin)
			fc := testingclock.NewFakeClock(time.Now())
			rc.clock = fc
			t.Cleanup(rc.StopWatchers)

			req := reconcile.Request{Name: cluster.Name}
			result, err := reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(reconcile.Result{}, result); diff != "" {
				t.Fatalf("unexpected initial result (-want/+got):\n%s", diff)
			}
			select {
			case e := <-reconciler.watchEndedCh:
				req.NamespacedName = client.ObjectKeyFromObject(e.Object)
			case <-time.After(backgroundTestTimeout):
				t.Fatal("failed attempt did not queue a reconcile")
			}
			retryDeadline := fc.Now().Add(retryAfter(1))
			fc.Step(tc.queueDelay)
			result, err = reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(reconcile.Result{RequeueAfter: tc.wantPause}, result); diff != "" {
				t.Errorf("unexpected retry pause (-want/+got):\n%s", diff)
			}
			if err := local.Get(ctx, req.NamespacedName, cluster); err != nil {
				t.Fatal(err)
			}
			message := fmt.Sprintf("%s; connection attempts: 1, next connection attempt: %s", errCannotWatch, retryDeadline.UTC().Format(time.RFC3339))
			wantStatus := utiltestingapi.MakeMultiKueueCluster("worker").Active(metav1.ConditionFalse, "ClientConnectionFailed", message, 1).Obj().Status
			if diff := cmp.Diff(wantStatus, cluster.Status, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); diff != "" {
				t.Errorf("unexpected status (-want/+got):\n%s", diff)
			}

			if !fc.Now().Before(retryDeadline) {
				return
			}
			version := cluster.ResourceVersion
			fc.Step(time.Second)
			result, err = reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(reconcile.Result{RequeueAfter: tc.wantPause - time.Second}, result); diff != "" {
				t.Errorf("unexpected remaining pause (-want/+got):\n%s", diff)
			}
			if err := local.Get(ctx, req.NamespacedName, cluster); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(version, cluster.ResourceVersion); diff != "" {
				t.Errorf("cluster updated during backoff (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestBackgroundCancel(t *testing.T) {
	cases := map[string]struct {
		deleteCluster bool
		deleteSecret  bool
	}{
		"config changes":                 {},
		"cluster is deleted":             {deleteCluster: true},
		"config can no longer be loaded": {deleteSecret: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.MultiKueueConnectInBackground, true)
			ctx, _ := utiltesting.ContextWithLog(t)
			cluster := utiltestingapi.MakeMultiKueueCluster("worker").KubeConfig(kueue.SecretLocationType, "worker").Obj()
			oldConfig := testKubeconfig("old")
			newConfig := testKubeconfig("new")
			secret := makeTestSecret("worker", oldConfig)
			local := getClientBuilder(ctx).WithObjects(cluster, &secret).WithStatusSubresource(cluster).Build()
			reconciler := newClustersReconciler(local, TestNamespace)
			reconciler.rootContext = ctx
			oldEntered, oldCancelled, oldRelease := make(chan struct{}), make(chan struct{}), make(chan struct{})
			newEntered, newRelease := make(chan struct{}), make(chan struct{})
			var oldAttempt *connectionAttempt
			build := fakeClientBuilder(ctx)
			reconciler.builderOverride = func(builderCtx context.Context, config *clientConfig, opts client.Options) (SelectivelyCachingClient, error) {
				switch string(config.Kubeconfig) {
				case oldConfig:
					close(oldEntered)
					if !utiltesting.AwaitBranch(builderCtx.Done()) {
						return nil, errors.New("old attempt was not cancelled")
					}
					close(oldCancelled)
					// Return a working client even after cancellation.
					if !utiltesting.AwaitBranch(oldRelease) {
						return nil, errors.New("old builder timed out waiting for release")
					}
				case newConfig:
					select {
					case <-oldAttempt.done:
					default:
						return nil, errors.New("new builder started before the old attempt finished")
					}
					close(newEntered)
					if !utiltesting.AwaitBranch(newRelease) {
						return nil, errors.New("new builder timed out waiting for release")
					}
				default:
					return nil, errInvalidConfig
				}
				return build(builderCtx, config, opts)
			}
			req := reconcile.Request{Name: cluster.Name}
			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			if !utiltesting.AwaitBranch(oldEntered) {
				t.Fatal("old attempt did not start")
			}
			rc, _ := reconciler.controllerFor(cluster.Name)
			t.Cleanup(rc.StopWatchers)
			rc.attemptMu.Lock()
			oldAttempt = rc.attempt
			rc.attemptMu.Unlock()
			if oldAttempt == nil {
				t.Fatal("old attempt finished before release")
			}
			switch {
			case tc.deleteCluster:
				if err := local.Delete(ctx, cluster); err != nil {
					t.Fatal(err)
				}
			case tc.deleteSecret:
				if err := local.Delete(ctx, &secret); err != nil {
					t.Fatal(err)
				}
			default:
				secret.Data[kueue.MultiKueueConfigSecretKey] = []byte(newConfig)
				if err := local.Update(ctx, &secret); err != nil {
					t.Fatal(err)
				}
			}
			result, err := reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(reconcile.Result{}, result); diff != "" {
				t.Fatalf("unexpected cancellation result (-want/+got):\n%s", diff)
			}
			if !utiltesting.AwaitBranch(oldCancelled) {
				t.Fatal("old builder did not observe cancellation")
			}
			select {
			case <-oldAttempt.done:
				t.Fatal("old attempt finished before release")
			case <-newEntered:
				t.Fatal("new builder started before the old attempt returned")
			default:
			}
			close(oldRelease)
			if !utiltesting.AwaitBranch(oldAttempt.done) {
				t.Fatal("old attempt did not return")
			}
			rc.attemptMu.Lock()
			storedOutcome := rc.outcome != nil
			rc.attemptMu.Unlock()
			if storedOutcome {
				t.Fatal("cancelled attempt published an outcome")
			}
			if rc.connState.isConnected() {
				t.Fatal("cancelled attempt connected the worker")
			}
			if diff := cmp.Diff(uint(0), rc.getFailedConnAttempts()); diff != "" {
				t.Errorf("unexpected failures after cancellation (-want/+got):\n%s", diff)
			}
			select {
			case <-reconciler.watchEndedCh:
				t.Fatal("cancelled attempt queued a reconcile")
			default:
			}
			if tc.deleteCluster || tc.deleteSecret {
				if _, found := reconciler.controllerFor(cluster.Name); found == tc.deleteCluster {
					t.Errorf("unexpected remote client presence: %t", found)
				}
				return
			}
			if !utiltesting.AwaitBranch(newEntered) {
				t.Fatal("new attempt did not start")
			}
			close(newRelease)
			select {
			case e := <-reconciler.watchEndedCh:
				req.NamespacedName = client.ObjectKeyFromObject(e.Object)
			case <-time.After(backgroundTestTimeout):
				t.Fatal("new attempt did not queue a reconcile")
			}
			result, err = reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(reconcile.Result{}, result); diff != "" {
				t.Errorf("unexpected result after config change (-want/+got):\n%s", diff)
			}
			if err := local.Get(ctx, req.NamespacedName, cluster); err != nil {
				t.Fatal(err)
			}
			wantStatus := utiltestingapi.MakeMultiKueueCluster("worker").Active(metav1.ConditionTrue, "Active", "Connected", 0).Obj().Status
			if diff := cmp.Diff(wantStatus, cluster.Status, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); diff != "" {
				t.Errorf("unexpected status (-want/+got):\n%s", diff)
			}
			rc.updateConfigLock.Lock()
			defer rc.updateConfigLock.Unlock()
			if diff := cmp.Diff(newConfig, string(rc.config.Kubeconfig)); diff != "" {
				t.Errorf("unexpected applied config (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestBackgroundExec(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.MultiKueueConnectInBackground, true)
	features.SetFeatureGateDuringTest(t, features.MultiKueueClusterProfile, true)
	ctx, _ := utiltesting.ContextWithLog(t)
	cluster := utiltestingapi.MakeMultiKueueCluster("worker").KubeConfig(kueue.SecretLocationType, "worker").Obj()
	secret := makeTestSecret("worker", testKubeconfig("worker"))
	profile := makeTestClusterProfile("worker", "test")
	local := getClientBuilder(ctx).WithObjects(cluster, &secret, &profile).WithStatusSubresource(cluster).Build()
	reconciler := newClustersReconciler(local, TestNamespace, withClusterProfileCRDPresent(true),
		withClusterProfileAccessProvider(&testClusterProfileAccessProvider{supportedProviders: map[string]bool{"test": true}}))
	reconciler.rootContext = ctx
	entered := make(chan struct{})
	build := fakeClientBuilder(ctx)
	reconciler.builderOverride = func(builderCtx context.Context, cfg *clientConfig, opts client.Options) (SelectivelyCachingClient, error) {
		if cfg.RestConfig == nil {
			close(entered)
			if !utiltesting.AwaitBranch(builderCtx.Done()) {
				return nil, errors.New("old builder did not observe cancellation")
			}
			return nil, builderCtx.Err()
		}
		return build(builderCtx, cfg, opts)
	}
	req := reconcile.Request{Name: cluster.Name}
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if !utiltesting.AwaitBranch(entered) {
		t.Fatal("background attempt did not start")
	}
	cluster.Spec.ClusterSource = utiltestingapi.MakeMultiKueueCluster("worker").ClusterProfile(profile.Name).Obj().Spec.ClusterSource
	if err := local.Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	result, err := reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	rc, _ := reconciler.controllerFor(cluster.Name)
	t.Cleanup(rc.StopWatchers)
	if diff := cmp.Diff(reconcile.Result{}, result); diff != "" {
		t.Errorf("unexpected inline result (-want/+got):\n%s", diff)
	}
	if err := local.Get(ctx, req.NamespacedName, cluster); err != nil {
		t.Fatal(err)
	}
	wantStatus := utiltestingapi.MakeMultiKueueCluster("worker").Active(metav1.ConditionTrue, "Active", "Connected", 0).Obj().Status
	if diff := cmp.Diff(wantStatus, cluster.Status, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); diff != "" {
		t.Errorf("unexpected status after inline reconcile (-want/+got):\n%s", diff)
	}
	select {
	case <-reconciler.watchEndedCh:
		t.Fatal("inline attempt queued a reconcile")
	default:
	}
}

type gatedQueueCacheClient struct {
	client.WithWatch
	syncing, synced chan struct{}
}

func (c *gatedQueueCacheClient) AddCacheEventHandler(ctx context.Context, obj client.Object, _ toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	if _, ok := obj.(*kueue.LocalQueue); ok {
		close(c.syncing)
		select {
		case <-c.synced:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, nil
}

func TestBackgroundResync(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.MultiKueueConnectInBackground, true)
	features.SetFeatureGateDuringTest(t, features.DQOMultiKueueCapacityProvider, true)
	ctx, _ := utiltesting.ContextWithLog(t)
	cluster := utiltestingapi.MakeMultiKueueCluster("worker").KubeConfig(kueue.SecretLocationType, "worker").Obj()
	secret := makeTestSecret("worker", testKubeconfig("worker"))
	wl := utiltestingapi.MakeWorkload("admitted", TestNamespace).ClusterName("worker").Obj()
	var lists atomic.Int32
	local := getClientBuilder(ctx).WithObjects(cluster, &secret, wl).WithStatusSubresource(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*kueue.WorkloadList); ok && lists.Add(1) == 1 {
					return errors.New("workload list temporarily unavailable")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	reconciler := newClustersReconciler(local, TestNamespace)
	reconciler.rootContext = ctx
	remote := &gatedQueueCacheClient{WithWatch: getClientBuilder(ctx).Build(), syncing: make(chan struct{}), synced: make(chan struct{})}
	reconciler.builderOverride = func(context.Context, *clientConfig, client.Options) (SelectivelyCachingClient, error) {
		return remote, nil
	}
	rc := reconciler.findOrCreateRemoteClient(cluster.Name, defaultOrigin)
	rc.setClient(NewNeverCachingClient(getClientBuilder(ctx).Build()))
	t.Cleanup(rc.StopWatchers)
	req := reconcile.Request{Name: cluster.Name}
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if !utiltesting.AwaitBranch(remote.syncing) {
		t.Fatal("queue cache did not start syncing")
	}
	if _, connected := reconciler.ConnectedClient(ctx, cluster.Name); connected {
		t.Fatal("worker became connected before the LocalQueue cache synced")
	}
	close(remote.synced)
	select {
	case e := <-reconciler.watchEndedCh:
		req.NamespacedName = client.ObjectKeyFromObject(e.Object)
	case <-time.After(backgroundTestTimeout):
		t.Fatal("reconnect did not queue a reconcile")
	}
	for _, delay := range []time.Duration{resyncRetryInterval, 0} {
		result, err := reconciler.Reconcile(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(reconcile.Result{RequeueAfter: delay}, result); diff != "" {
			t.Fatalf("unexpected resync result (-want/+got):\n%s", diff)
		}
	}
	select {
	case e := <-reconciler.wlUpdateCh:
		if diff := cmp.Diff(client.ObjectKeyFromObject(wl), client.ObjectKeyFromObject(e.Object.workload)); diff != "" {
			t.Errorf("unexpected resynced workload (-want/+got):\n%s", diff)
		}
	case <-time.After(backgroundTestTimeout):
		t.Fatal("worker workload was not requeued")
	}
	if _, connected := reconciler.ConnectedClient(ctx, cluster.Name); !connected {
		t.Fatal("worker is disconnected after its caches synced")
	}
}
