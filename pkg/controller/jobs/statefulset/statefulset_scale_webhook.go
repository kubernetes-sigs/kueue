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

package statefulset

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const scaleValidationPath = "/validate-apps-v1-statefulset-scale"

type scaleWebhook struct {
	webhook   *Webhook
	apiReader client.Reader
	noop      bool
}

var _ admission.Validator[*autoscalingv1.Scale] = &scaleWebhook{}

func (wh *scaleWebhook) ValidateCreate(_ context.Context, _ *autoscalingv1.Scale) (admission.Warnings, error) {
	return nil, nil
}

// +kubebuilder:webhook:path=/validate-apps-v1-statefulset-scale,mutating=false,failurePolicy=fail,sideEffects=None,groups="apps",resources=statefulsets/scale,verbs=update,versions=v1,name=vstatefulsetscale.kb.io,admissionReviewVersions=v1

func (wh *scaleWebhook) ValidateUpdate(ctx context.Context, oldScale, newScale *autoscalingv1.Scale) (admission.Warnings, error) {
	if wh.noop {
		return nil, nil
	}

	sts := &appsv1.StatefulSet{}
	key := types.NamespacedName{Namespace: newScale.Namespace, Name: newScale.Name}
	err := wh.webhook.client.Get(ctx, key, sts)
	if apierrors.IsNotFound(err) {
		err = wh.apiReader.Get(ctx, key, sts)
	}
	if err != nil {
		return nil, err
	}

	oldSTS := sts.DeepCopy()
	oldSTS.Spec.Replicas = new(oldScale.Spec.Replicas)
	newSTS := sts.DeepCopy()
	newSTS.Spec.Replicas = new(newScale.Spec.Replicas)
	newSTS.Status.Replicas = newScale.Status.Replicas
	return wh.webhook.ValidateUpdate(ctx, oldSTS, newSTS)
}

func (wh *scaleWebhook) ValidateDelete(_ context.Context, _ *autoscalingv1.Scale) (admission.Warnings, error) {
	return nil, nil
}
