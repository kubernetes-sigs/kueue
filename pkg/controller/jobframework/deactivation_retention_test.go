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

package jobframework

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
)

func TestDeleteOwnerAfterDeactivationPreconditions(t *testing.T) {
	owner := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name:            "sts",
		Namespace:       "ns",
		UID:             "sts-uid",
		ResourceVersion: "123",
	}}
	var gotPreconditions *metav1.Preconditions
	kClient := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deleteOptions := &client.DeleteOptions{}
			for _, opt := range opts {
				opt.ApplyToDelete(deleteOptions)
			}
			gotPreconditions = deleteOptions.Preconditions
			return nil
		},
	}).Build()

	if err := DeleteOwnerAfterDeactivation(t.Context(), kClient, owner, &utiltesting.EventRecorder{}); err != nil {
		t.Fatalf("DeleteOwnerAfterDeactivation() error = %v", err)
	}
	if gotPreconditions == nil || gotPreconditions.UID == nil || *gotPreconditions.UID != owner.UID {
		t.Errorf("UID precondition = %v, want %q", gotPreconditions, owner.UID)
	}
	if gotPreconditions == nil || gotPreconditions.ResourceVersion == nil || *gotPreconditions.ResourceVersion != owner.ResourceVersion {
		t.Errorf("ResourceVersion precondition = %v, want %q", gotPreconditions, owner.ResourceVersion)
	}
}
