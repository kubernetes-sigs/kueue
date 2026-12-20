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

package e2e

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestRefreshLWSWebhookConfigurationsIfNeeded(t *testing.T) {
	const mutating = "lws-mutating-webhook-configuration"
	const validating = "lws-validating-webhook-configuration"
	for name, tc := range map[string]struct {
		mode, enabled string
		ready         bool
		want          []string
	}{
		"CI with LWS":      {mode: "ci", enabled: "true", ready: true, want: []string{mutating, validating}},
		"development":      {mode: "dev", enabled: "true", ready: true},
		"unset mode":       {enabled: "true", ready: true},
		"other shard":      {mode: "ci", ready: true},
		"disabled":         {mode: "ci", enabled: "false", ready: true},
		"LWS not selected": {mode: "ci", enabled: "true"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("E2E_MODE", tc.mode)
			t.Setenv("E2E_REFRESH_LWS_WEBHOOKS", tc.enabled)
			var patched []string
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
					patched = append(patched, obj.GetName())
					return nil
				},
			}).Build()
			if err := RefreshLWSWebhookConfigurationsIfNeeded(t.Context(), c, tc.ready); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, patched); diff != "" {
				t.Errorf("patch targets (-want +got):\n%s", diff)
			}
		})
	}

	t.Setenv("E2E_MODE", "ci")
	t.Setenv("E2E_REFRESH_LWS_WEBHOOKS", "true")
	m := &admissionv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: mutating, Annotations: map[string]string{"existing": "keep"}},
		Webhooks:   []admissionv1.MutatingWebhook{{ClientConfig: admissionv1.WebhookClientConfig{CABundle: []byte("ca")}}},
	}
	v := &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: validating},
		Webhooks:   []admissionv1.ValidatingWebhook{{ClientConfig: admissionv1.WebhookClientConfig{CABundle: []byte("ca")}}},
	}

	t.Run("preserves webhook configuration on repeated refresh", func(t *testing.T) {
		c := fake.NewClientBuilder().WithObjects(m.DeepCopy(), v.DeepCopy()).Build()
		wantM, wantV := m.DeepCopy(), v.DeepCopy()
		const key = "kueue.x-k8s.io/e2e-refresh-webhook-cache"
		wantM.Annotations[key] = "true"
		wantV.Annotations = map[string]string{key: "true"}
		for range 2 {
			if err := RefreshLWSWebhookConfigurationsIfNeeded(t.Context(), c, true); err != nil {
				t.Fatal(err)
			}
			for _, pair := range []struct{ want, got client.Object }{
				{wantM, &admissionv1.MutatingWebhookConfiguration{}},
				{wantV, &admissionv1.ValidatingWebhookConfiguration{}},
			} {
				want, got := pair.want, pair.got
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(want), got); err != nil {
					t.Fatal(err)
				}
				got.SetResourceVersion("")
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("unexpected configuration (-want +got):\n%s", diff)
				}
			}
		}
	})

	t.Run("attempts both patches even when the first fails", func(t *testing.T) {
		first, second := errors.New("mutating failed"), errors.New("validating failed")
		c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
				return map[string]error{mutating: first, validating: second}[obj.GetName()]
			},
		}).Build()
		err := RefreshLWSWebhookConfigurationsIfNeeded(t.Context(), c, true)
		if !errors.Is(err, first) || !errors.Is(err, second) {
			t.Errorf("expected both patch errors, got %v", err)
		}
	})
}
