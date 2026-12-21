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

package client

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
)

var (
	errTestNotFound = apierrors.NewNotFound(
		schema.GroupResource{Group: "batch", Resource: "jobs"},
		"test",
	)
	errTestConflict = apierrors.NewConflict(
		schema.GroupResource{Group: "batch", Resource: "jobs"},
		"test",
		errors.New("object was modified"),
	)
	errTestUpdateConflict = apierrors.NewConflict(
		schema.GroupResource{Group: "batch", Resource: "jobs"},
		"test",
		errors.New("update conflict"),
	)
)

func TestPatch(t *testing.T) {
	// clientObject is used to initialize test Client in t.Run().
	baseJob := testingjob.MakeJob("test", "default").Suspend(false)
	// The fake client drops empty maps. The expected Job matches that stored object.
	baseJob.Annotations = nil
	baseJob.Spec.Template.Spec.NodeSelector = nil
	baseJob.Spec.Template.Spec.Containers[0].Resources.Requests = nil
	baseJob.Spec.Template.Spec.Containers[0].Resources.Limits = nil
	clientObject := baseJob.Clone().ResourceVersion("2").Obj()

	tests := map[string]struct {
		obj     *batchv1.Job
		update  func(job *batchv1.Job) UpdateFunc
		options []PatchOption

		wantFetched bool
		wantErr     error
		wantObj     client.Object // To assert patched object.
	}{
		"Strict_OutdatedLocalObject": {
			obj: baseJob.Clone().ResourceVersion("1").Obj(), // outdated local object.
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Spec.Suspend = new(true)
					return true, nil
				}
			},
			wantFetched: false,
			wantErr:     errTestConflict,
			wantObj:     baseJob.Clone().ResourceVersion("2").Obj(),
		},
		"Strict_OutdatedLocalObject_RetryOnConflict": {
			obj: baseJob.Clone().ResourceVersion("1").Obj(), // outdated local object.
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Spec.Suspend = new(true)
					return true, nil
				}
			},
			options:     []PatchOption{WithRetryOnConflict()},
			wantFetched: true,
			wantObj:     baseJob.Clone().ResourceVersion("3").Suspend(true).Obj(),
		},
		"Strict_CurrentLocalObject": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Spec.Suspend = new(true)
					job.Status.Active = 1
					return true, nil
				}
			},
			// Change to Spec is applied; Status change is ignored because Patch updates meta and spec only.
			wantObj: baseJob.Clone().ResourceVersion("3").Suspend(true).Obj(),
		},
		"Strict_ConflictError": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					return false, errTestUpdateConflict
				}
			},
			wantFetched: false,
			wantErr:     errTestUpdateConflict,
			wantObj:     baseJob.Clone().ResourceVersion("2").Obj(),
		},
		"Strict_ConflictError_RetryOnConflict": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					return false, errTestUpdateConflict
				}
			},
			options:     []PatchOption{WithRetryOnConflict()},
			wantFetched: true,
			wantErr:     errTestUpdateConflict,
			wantObj:     baseJob.Clone().ResourceVersion("2").Obj(),
		},
		"NotStrict_OutdatedLocalObject": {
			obj: baseJob.Clone().ResourceVersion("1").Obj(), // outdated local object.
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Spec.Suspend = new(true)
					return true, nil
				}
			},
			options: []PatchOption{WithLoose()},
			wantObj: baseJob.Clone().ResourceVersion("3").Suspend(true).Obj(),
		},
		"NotStrict_CurrentLocalObject": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Spec.Suspend = new(true)
					return true, nil
				}
			},
			options: []PatchOption{WithLoose()},
			wantObj: baseJob.Clone().ResourceVersion("3").Suspend(true).Obj(),
		},
		"NoChanges": {
			obj: baseJob.Clone().ResourceVersion("1").Obj(), // outdated local object.
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					return false, nil
				}
			},
			wantObj: baseJob.Clone().ResourceVersion("2").Obj(),
		},
		"Error": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					return false, errTestNotFound
				}
			},
			wantErr: errTestNotFound,
			wantObj: baseJob.Clone().ResourceVersion("2").Obj(),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			fetched := false
			clnt := utiltesting.NewClientBuilder().WithObjects(clientObject).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						fetched = true
						return c.Get(ctx, key, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						return c.Update(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						err := c.Patch(ctx, obj, patch, opts...)
						if apierrors.IsConflict(err) {
							return errTestConflict
						}
						return err
					},
				}).
				Build()
			err := Patch(ctx, clnt, tt.obj, tt.update(tt.obj), tt.options...)
			if diff := cmp.Diff(tt.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantFetched, fetched); diff != "" {
				t.Errorf("unexpected fetched (-want/+got):\n%s", diff)
			}
			if err := clnt.Get(ctx, client.ObjectKeyFromObject(tt.obj), tt.obj); err != nil {
				t.Fatalf("Patch() unexpected error getting object: %v", err)
			}
			if diff := cmp.Diff(tt.wantObj, tt.obj); diff != "" {
				t.Errorf("Patch() object (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPatchStatus(t *testing.T) {
	// clientObject is used to initialize test Client in t.Run().
	baseJob := testingjob.MakeJob("test", "default").Suspend(false)
	// The fake client drops empty maps. The expected Job matches that stored object.
	baseJob.Annotations = nil
	baseJob.Spec.Template.Spec.NodeSelector = nil
	baseJob.Spec.Template.Spec.Containers[0].Resources.Requests = nil
	baseJob.Spec.Template.Spec.Containers[0].Resources.Limits = nil
	clientObject := baseJob.Clone().ResourceVersion("2").Obj()

	tests := map[string]struct {
		obj     *batchv1.Job
		update  func(job *batchv1.Job) UpdateFunc
		options []PatchOption

		wantFetched bool
		wantErr     error
		wantObj     client.Object // To assert patched object.
	}{
		"Strict_OutdatedLocalObject": {
			obj: baseJob.Clone().ResourceVersion("1").Obj(), // outdated local object results in patch error.
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Status.Active = 1
					return true, nil
				}
			},
			wantFetched: false,
			wantErr:     errTestConflict,
			wantObj:     baseJob.Clone().ResourceVersion("2").Obj(),
		},
		"Strict_OutdatedLocalObject_RetryOnConflict": {
			obj: baseJob.Clone().ResourceVersion("1").Obj(), // outdated local object results in patch error.
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Status.Active = 1
					return true, nil
				}
			},
			options:     []PatchOption{WithRetryOnConflict()},
			wantFetched: true,
			wantObj:     baseJob.Clone().ResourceVersion("3").Active(1).Obj(),
		},
		"Strict_CurrentLocalObject": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Status.Active = 1
					job.Spec.Suspend = new(true)
					return true, nil
				}
			},
			// Change to Status is applied; Spec change is ignored because Patch updates status only.
			wantObj: baseJob.Clone().ResourceVersion("3").Active(1).Obj(),
		},
		"Strict_ConflictError": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					return false, errTestUpdateConflict
				}
			},
			wantFetched: false,
			wantErr:     errTestUpdateConflict,
			wantObj:     baseJob.Clone().ResourceVersion("2").Obj(),
		},
		"Strict_ConflictError_RetryOnConflict": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					return false, errTestUpdateConflict
				}
			},
			options:     []PatchOption{WithRetryOnConflict()},
			wantFetched: true,
			wantErr:     errTestUpdateConflict,
			wantObj:     baseJob.Clone().ResourceVersion("2").Obj(),
		},
		"NotStrict_OutdatedLocalObject": {
			obj: baseJob.Clone().ResourceVersion("1").Obj(), // outdated local object.
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Status.Active = 1
					return true, nil
				}
			},
			options: []PatchOption{WithLoose()},
			wantObj: baseJob.Clone().ResourceVersion("3").Active(1).Obj(),
		},
		"NotStrict_CurrentLocalObject": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Status.Active = 1
					return true, nil
				}
			},
			options: []PatchOption{WithLoose()},
			wantObj: baseJob.Clone().ResourceVersion("3").Active(1).Obj(),
		},
		"NoChanges": {
			obj: baseJob.Clone().ResourceVersion("1").Obj(), // outdated local object.
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					return false, nil
				}
			},
			wantObj: baseJob.Clone().ResourceVersion("2").Obj(),
		},
		"Error": {
			obj: baseJob.Clone().ResourceVersion("2").Obj(),
			update: func(job *batchv1.Job) UpdateFunc {
				return func() (bool, error) {
					job.Status.Active = 1
					return true, errTestNotFound
				}
			},
			wantErr: errTestNotFound,
			wantObj: baseJob.Clone().ResourceVersion("2").Obj(),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			fetched := false
			clnt := utiltesting.NewClientBuilder().WithObjects(clientObject).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						fetched = true
						return c.Get(ctx, key, obj, opts...)
					},
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						err := c.Status().Patch(ctx, obj, patch, opts...)
						if apierrors.IsConflict(err) {
							return errTestConflict
						}
						return err
					},
				}).
				Build()
			err := PatchStatus(ctx, clnt, tt.obj, tt.update(tt.obj), tt.options...)
			if diff := cmp.Diff(tt.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantFetched, fetched); diff != "" {
				t.Errorf("unexpected fetched (-want/+got):\n%s", diff)
			}
			if err := clnt.Get(ctx, client.ObjectKeyFromObject(tt.obj), tt.obj); err != nil {
				t.Fatalf("Patch() unexpected error getting object: %v", err)
			}
			if diff := cmp.Diff(tt.wantObj, tt.obj); diff != "" {
				t.Errorf("Patch() object (-want +got):\n%s", diff)
			}
		})
	}
}
