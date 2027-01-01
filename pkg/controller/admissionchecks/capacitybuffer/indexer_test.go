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

package capacitybuffer

import (
	"net/http"
	"testing"

	"github.com/google/go-cmp/cmp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1beta1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlmgr "sigs.k8s.io/controller-runtime/pkg/manager"
)

// failingRESTMapper fails every RESTMapping call with err when err is set.
type failingRESTMapper struct {
	apimeta.RESTMapper
	err error
}

func (m *failingRESTMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*apimeta.RESTMapping, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.RESTMapper.RESTMapping(gk, versions...)
}

func TestServerSupportsCapacityBuffer(t *testing.T) {
	bufferGVK := autoscaling.SchemeGroupVersion.WithKind("CapacityBuffer")
	discoveryUnavailable := &apiutil.ErrResourceDiscoveryFailed{
		autoscaling.SchemeGroupVersion: apierrors.NewServiceUnavailable("the server is currently unable to handle the request"),
	}
	cases := map[string]struct {
		servedGVKs []schema.GroupVersionKind
		mappingErr error
		wantErr    error
	}{
		"both APIs are served": {
			servedGVKs: []schema.GroupVersionKind{bufferGVK, configGVK},
		},
		"the CapacityBuffer API is not served": {
			servedGVKs: []schema.GroupVersionKind{configGVK},
			wantErr:    &apimeta.NoKindMatchError{GroupKind: bufferGVK.GroupKind(), SearchedVersions: []string{bufferGVK.Version}},
		},
		"the CapacityBufferConfig API is not served": {
			servedGVKs: []schema.GroupVersionKind{bufferGVK},
			wantErr:    &apimeta.NoKindMatchError{GroupKind: configGVK.GroupKind(), SearchedVersions: []string{configGVK.Version}},
		},
		"API discovery fails": {
			servedGVKs: []schema.GroupVersionKind{bufferGVK, configGVK},
			mappingErr: discoveryUnavailable,
			wantErr:    discoveryUnavailable,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			mapper := apimeta.NewDefaultRESTMapper(nil)
			for _, gvk := range tc.servedGVKs {
				mapper.Add(gvk, apimeta.RESTScopeNamespace)
			}
			scheme := newScheme()
			mgr, err := ctrlmgr.New(&rest.Config{}, ctrlmgr.Options{
				Scheme: scheme,
				NewClient: func(*rest.Config, client.Options) (client.Client, error) {
					return fake.NewClientBuilder().WithScheme(scheme).Build(), nil
				},
				MapperProvider: func(*rest.Config, *http.Client) (apimeta.RESTMapper, error) {
					return &failingRESTMapper{RESTMapper: mapper, err: tc.mappingErr}, nil
				},
			})
			if err != nil {
				t.Fatalf("Creating the manager: %v", err)
			}
			if diff := cmp.Diff(tc.wantErr, ServerSupportsCapacityBuffer(mgr)); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}
