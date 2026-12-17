/*
Copyright 2019 The Crossplane Authors.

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

package managed

import (
	"context"
	"fmt"
	"testing"
	"time"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/crossplane/crossplane-runtime/v2/apis/changelogs/proto/v1alpha1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
)

var _ reconcile.Reconciler = &Reconciler{}

// TestProviderConfigUsageProtectedByReconciler ensures the Reconciler protects a
// managed resource's usage itself, through the cleaner it was given, once it has
// connected. Track never writes the finalizer, so a provider that builds a fresh
// tracker per connection - the shape upjet generates - cannot silently end up
// creating usages that nothing protects.
func TestProviderConfigUsageProtectedByReconciler(t *testing.T) {
	cases := map[string]struct {
		reason string
		wire   bool
		want   bool
	}{
		"NotWired": {
			reason: "A Reconciler with no cleaner must not protect the usage.",
			wire:   false,
			want:   false,
		},
		"Wired": {
			reason: "A Reconciler given a cleaner must protect the usage once it has connected.",
			wire:   true,
			want:   true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var protected bool

			o := []ReconcilerOption{
				WithInitializers(),
				WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
				WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
					return &ExternalClientFns{
						ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
							return ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
						},
						DisconnectFn: func(_ context.Context) error { return nil },
					}, nil
				})),
			}

			if tc.wire {
				o = append(o, WithProviderConfigUsageCleaner(resource.ProviderConfigUsageCleanerFns{
					ProtectFn: func(_ context.Context, _ resource.Managed) error {
						protected = true
						return nil
					},
					UntrackFn: func(_ context.Context, _ resource.Managed) error { return nil },
				}))
			}

			m := &fake.Manager{
				Client: &test.MockClient{
					MockGet:          test.NewMockGetFn(nil),
					MockUpdate:       test.NewMockUpdateFn(nil),
					MockStatusUpdate: test.NewMockSubResourceUpdateFn(nil),
				},
				Scheme: fake.SchemeWith(&fake.ModernManaged{}),
			}

			r := NewReconciler(m, resource.ManagedKind(fake.GVK(&fake.ModernManaged{})), o...)
			if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
				t.Fatalf("%s\nr.Reconcile(...): unexpected error: %v", tc.reason, err)
			}

			if diff := cmp.Diff(tc.want, protected); diff != "" {
				t.Errorf("%s\nProviderConfigUsage protected: -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestModernReconciler(t *testing.T) {
	type args struct {
		m  manager.Manager
		mg resource.ManagedKind
		o  []ReconcilerOption
	}

	type want struct {
		result        reconcile.Result
		resultCmpOpts []cmp.Option
		err           error
	}

	errBoom := errors.New("boom")
	now := metav1.Now()
	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"GetManagedError": {
			reason: "Any error (except not found) encountered while getting the resource under reconciliation should be returned.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{MockGet: test.NewMockGetFn(errBoom)},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
			},
			want: want{err: errors.Wrap(errBoom, errGetManaged)},
		},
		"ManagedNotFound": {
			reason: "Not found errors encountered while getting the resource under reconciliation should be ignored.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{MockGet: test.NewMockGetFn(kerrors.NewNotFound(schema.GroupResource{}, ""))},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
			},
			want: want{result: reconcile.Result{}},
		},
		"UnpublishConnectionDetailsDeletionPolicyOrphan": {
			reason: "Errors unpublishing connection details should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate, xpv2.ManagementActionLateInitialize})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetDeletionTimestamp(&now)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate, xpv2.ManagementActionLateInitialize})
							want.SetConditions(xpv2.Deleting().WithObservedGeneration(42))
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors unpublishing connection details should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithManagementPolicies(),
					withLocalConnectionPublishers(LocalConnectionPublisherFns{
						UnpublishConnectionFn: func(_ context.Context, _ resource.LocalConnectionSecretOwner, _ ConnectionDetails) error {
							return errBoom
						},
					}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"RemoveFinalizerErrorDeletionPolicyOrphan": {
			reason: "Errors removing the managed resource finalizer should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate, xpv2.ManagementActionLateInitialize})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetDeletionTimestamp(&now)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate, xpv2.ManagementActionLateInitialize})
							want.SetConditions(xpv2.Deleting().WithObservedGeneration(42))
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors removing the managed resource finalizer should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithManagementPolicies(),
					WithFinalizer(resource.FinalizerFns{RemoveFinalizerFn: func(_ context.Context, _ resource.Object) error { return errBoom }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"DeleteSuccessfulDeletionPolicyOrphan": {
			reason: "Successful managed resource deletion with no-delete management policy should not trigger a requeue or status update.",
			args: func() args {
				finalizerRemoved := false
				return args{
					m: &fake.Manager{
						Client: &test.MockClient{
							MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
								mg := asModernManaged(obj, 42)
								mg.SetDeletionTimestamp(&now)
								mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve})

								return nil
							}),
						},
						Scheme: fake.SchemeWith(&fake.ModernManaged{}),
					},
					mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
					o: []ReconcilerOption{
						WithManagementPolicies(),
						WithProviderConfigUsageCleaner(resource.ProviderConfigUsageCleanerFns{
							ProtectFn: func(_ context.Context, _ resource.Managed) error { return nil },
							UntrackFn: func(_ context.Context, _ resource.Managed) error {
								if !finalizerRemoved {
									t.Error("ProviderConfigUsage released before managed resource finalizer was removed")
								}
								return nil
							},
						}),
						WithFinalizer(resource.FinalizerFns{RemoveFinalizerFn: func(_ context.Context, _ resource.Object) error {
							finalizerRemoved = true
							return nil
						}}),
					},
				}
			}(),
			want: want{result: reconcile.Result{}},
		},
		"UntrackErrorDeletionPolicyOrphan": {
			reason: "Errors releasing the ProviderConfigUsage after orphaning the external resource should be returned.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve})
							return nil
						}),
						MockStatusUpdate: test.NewMockSubResourceUpdateFn(nil),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithManagementPolicies(),
					WithFinalizer(resource.FinalizerFns{RemoveFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
					WithProviderConfigUsageCleaner(resource.ProviderConfigUsageCleanerFns{
						ProtectFn: func(_ context.Context, _ resource.Managed) error { return nil },
						UntrackFn: func(_ context.Context, _ resource.Managed) error {
							return errBoom
						},
					}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}, err: errors.Wrap(errBoom, errUntrackProviderConfig)}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"InitializeError": {
			reason: "Errors initializing the managed resource should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors initializing the managed resource should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(InitializerFn(func(_ context.Context, _ resource.Managed) error {
						return errBoom
					})),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ExtraFinalizersDelayDelete": {
			reason: "The existence of multiple finalizers should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)
							mg.SetFinalizers([]string{FinalizerName, "finalizer2"})

							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ExternalCreatePending": {
			reason: "We should return early if the managed resource appears to be pending creation. We might have leaked a resource and don't want to create another.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							asModernManaged(obj, 42)
							meta.SetExternalCreatePending(obj, now.Time)

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							meta.SetExternalCreatePending(want, now.Time)
							want.SetConditions(
								xpv2.Creating().WithObservedGeneration(42),
								xpv2.ReconcileError(errors.New(errCreateIncomplete)).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "We should update our status when we're asked to reconcile a managed resource that is pending creation."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(InitializerFn(func(_ context.Context, _ resource.Managed) error { return nil })),
				},
			},
			want: want{result: reconcile.Result{}},
		},
		"ResolveReferencesError": {
			reason: "Errors during reference resolution references should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors during reference resolution should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error {
						return errBoom
					})),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ExternalConnectError": {
			reason: "Errors connecting to the provider should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, got client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileError(errors.Wrap(errBoom, errReconcileConnect)).WithObservedGeneration(42))

							if diff := cmp.Diff(want, got, test.EquateConditions()); diff != "" {
								reason := "Errors connecting to the provider should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						return nil, errBoom
					})),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ExternalDisconnectError": {
			reason: "Error disconnecting from the provider should not trigger requeue.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "A successful no-op reconcile should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return errBoom
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"ExternalObserveError": {
			reason: "Errors observing the external resource should trigger a rate limited requeue, even when a poll interval is configured.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileError(errors.Wrap(errBoom, errReconcileObserve)).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors observing the managed resource should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithPollInterval(10 * time.Minute),
					WithInitializers(),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"CreationGracePeriod": {
			reason: "If our resource appears not to exist during the creation grace period we should return early.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							meta.SetExternalCreateSucceeded(obj, time.Now())
							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithCreationGracePeriod(1 * time.Minute),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ExternalDeleteError": {
			reason: "Errors deleting the external resource should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetDeletionTimestamp(&now)
							want.SetConditions(xpv2.ReconcileError(errors.Wrap(errBoom, errReconcileDelete)).WithObservedGeneration(42))
							want.SetConditions(xpv2.Deleting().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "An error deleting an external resource should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true}, nil
							},
							DeleteFn: func(_ context.Context, _ resource.Managed) (ExternalDelete, error) {
								return ExternalDelete{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ExternalDeleteSuccessful": {
			reason: "A deleted managed resource with the 'delete' reclaim policy should delete its external resource then requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetDeletionTimestamp(&now)
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))
							want.SetConditions(xpv2.Deleting().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "A deleted external resource should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true}, nil
							},
							DeleteFn: func(_ context.Context, _ resource.Managed) (ExternalDelete, error) {
								return ExternalDelete{}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"UnpublishConnectionDetailsDeletionPolicyDeleteError": {
			reason: "Errors unpublishing connection details should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetDeletionTimestamp(&now)
							want.SetConditions(xpv2.Deleting().WithObservedGeneration(42))
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors unpublishing connection details should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					withLocalConnectionPublishers(LocalConnectionPublisherFns{
						UnpublishConnectionFn: func(_ context.Context, _ resource.LocalConnectionSecretOwner, _ ConnectionDetails) error {
							return errBoom
						},
					}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"RemoveFinalizerErrorDeletionPolicyDelete": {
			reason: "Errors removing the managed resource finalizer should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetDeletionTimestamp(&now)
							want.SetConditions(xpv2.Deleting().WithObservedGeneration(42))
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors removing the managed resource finalizer should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{RemoveFinalizerFn: func(_ context.Context, _ resource.Object) error { return errBoom }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"DeleteSuccessfulDeletionPolicyDelete": {
			reason: "Successful managed resource deletion with deletion policy Delete should not trigger a requeue or status update.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{RemoveFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{}},
		},
		"UntrackErrorDeletionPolicyDelete": {
			reason: "Errors releasing the ProviderConfigUsage after deleting the external resource should be returned.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							asModernManaged(obj, 42).SetDeletionTimestamp(&now)
							return nil
						}),
						MockStatusUpdate: test.NewMockSubResourceUpdateFn(nil),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithProviderConfigUsageCleaner(resource.ProviderConfigUsageCleanerFns{
						ProtectFn: func(_ context.Context, _ resource.Managed) error { return nil },
						UntrackFn: func(_ context.Context, _ resource.Managed) error {
							return errBoom
						},
					}),
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						return &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							DisconnectFn: func(_ context.Context) error { return nil },
						}, nil
					})),
					WithFinalizer(resource.FinalizerFns{RemoveFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}, err: errors.Wrap(errBoom, errUntrackProviderConfig)}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"PublishObservationConnectionDetailsError": {
			reason: "Errors publishing connection details after observation should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors publishing connection details after observation should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(&NopConnector{}),
					withLocalConnectionPublishers(LocalConnectionPublisherFns{
						PublishConnectionFn: func(_ context.Context, _ resource.LocalConnectionSecretOwner, _ ConnectionDetails) (bool, error) {
							return false, errBoom
						},
					}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"AddFinalizerError": {
			reason: "Errors adding a finalizer should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors adding a finalizer should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(&NopConnector{}),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return errBoom }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"UpdateCreatePendingError": {
			reason: "Errors while updating our external-create-pending annotation should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:    modernManagedMockGetFn(nil, 42),
						MockUpdate: test.NewMockUpdateFn(errBoom),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							meta.SetExternalCreatePending(want, time.Now())
							want.SetConditions(
								xpv2.Creating().WithObservedGeneration(42),
								xpv2.ReconcileError(errors.Wrap(errBoom, errUpdateManaged)).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions(), cmpopts.EquateApproxTime(1*time.Second)); diff != "" {
								reason := "Errors while creating an external resource should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							CreateFn: func(_ context.Context, _ resource.Managed) (ExternalCreation, error) {
								return ExternalCreation{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"CreateExternalError": {
			reason: "Errors while creating an external resource should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:    modernManagedMockGetFn(nil, 42),
						MockUpdate: test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							meta.SetExternalCreatePending(want, time.Now())
							meta.SetExternalCreateFailed(want, time.Now())
							want.SetConditions(xpv2.ReconcileError(errors.Wrap(errBoom, errReconcileCreate)).WithObservedGeneration(42))
							want.SetConditions(xpv2.Creating().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions(), cmpopts.EquateApproxTime(1*time.Second)); diff != "" {
								reason := "Errors while creating an external resource should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							CreateFn: func(_ context.Context, _ resource.Managed) (ExternalCreation, error) {
								return ExternalCreation{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					// We simulate our critical annotation update failing too here.
					// This is mostly just to exercise the code, which just creates a log and an event.
					WithCriticalAnnotationUpdater(CriticalAnnotationUpdateFn(func(_ context.Context, _ client.Object) error { return errBoom })),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"CreateRetryNotAfterLastResult": {
			reason: "We should requeue, without updating the managed resource or calling Create, until the current second is later than the one in which the last create result was recorded.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)

							// A result from the current second is handled the
							// same way. One from the future makes this case
							// independent of the wall clock.
							meta.SetExternalCreatePending(mg, time.Now().Add(time.Minute))
							meta.SetExternalCreateFailed(mg, time.Now().Add(time.Minute))

							return nil
						}),
						// Neither should be called in this scenario.
						MockUpdate:       test.NewMockUpdateFn(errBoom),
						MockStatusUpdate: test.NewMockSubResourceUpdateFn(errBoom),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							CreateFn: func(_ context.Context, _ resource.Managed) (ExternalCreation, error) {
								// Create should not be called in this scenario.
								return ExternalCreation{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}},
		},
		"CreateRetryNotAfterLastResultDeterministicName": {
			reason: "We should not wait for the second of the last create result to pass when the external name is deterministic, because we can find what we created by name.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							meta.SetExternalCreatePending(mg, time.Now().Add(time.Minute))
							meta.SetExternalCreateFailed(mg, time.Now().Add(time.Minute))

							return nil
						}),
						// We get as far as updating our status after Create.
						MockUpdate:       test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.NewMockSubResourceUpdateFn(errBoom),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(&NopConnector{}),
					WithCriticalAnnotationUpdater(CriticalAnnotationUpdateFn(func(_ context.Context, _ client.Object) error { return nil })),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
					WithDeterministicExternalName(true),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}, err: errors.Wrap(errBoom, errUpdateManagedStatus)},
		},
		"UpdateCriticalAnnotationsError": {
			reason: "Errors updating critical annotations after creation should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:    modernManagedMockGetFn(nil, 42),
						MockUpdate: test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							meta.SetExternalCreatePending(want, time.Now())
							meta.SetExternalCreateSucceeded(want, time.Now())
							want.SetConditions(xpv2.ReconcileError(errors.Wrap(errBoom, errUpdateManagedAnnotations)).WithObservedGeneration(42))
							want.SetConditions(xpv2.Creating().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions(), cmpopts.EquateApproxTime(1*time.Second)); diff != "" {
								reason := "Errors updating critical annotations after creation should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							CreateFn: func(_ context.Context, _ resource.Managed) (ExternalCreation, error) {
								return ExternalCreation{}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
					WithCriticalAnnotationUpdater(CriticalAnnotationUpdateFn(func(_ context.Context, _ client.Object) error { return errBoom })),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"PublishCreationConnectionDetailsError": {
			reason: "Errors publishing connection details after creation should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:    modernManagedMockGetFn(nil, 42),
						MockUpdate: test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							meta.SetExternalCreatePending(want, time.Now())
							meta.SetExternalCreateSucceeded(want, time.Now())
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))
							want.SetConditions(xpv2.Creating().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions(), cmpopts.EquateApproxTime(1*time.Second)); diff != "" {
								reason := "Errors publishing connection details after creation should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							CreateFn: func(_ context.Context, _ resource.Managed) (ExternalCreation, error) {
								cd := ConnectionDetails{"create": []byte{}}
								return ExternalCreation{ConnectionDetails: cd}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithCriticalAnnotationUpdater(CriticalAnnotationUpdateFn(func(_ context.Context, _ client.Object) error { return nil })),
					withLocalConnectionPublishers(LocalConnectionPublisherFns{
						PublishConnectionFn: func(_ context.Context, _ resource.LocalConnectionSecretOwner, cd ConnectionDetails) (bool, error) {
							// We're called after observe, create, and update
							// but we only want to fail when publishing details
							// after a creation.
							if _, ok := cd["create"]; ok {
								return false, errBoom
							}

							return true, nil
						},
					}),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"CreateSuccessful": {
			reason: "Successful managed resource creation should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:    modernManagedMockGetFn(nil, 42),
						MockUpdate: test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							meta.SetExternalCreatePending(want, time.Now())
							meta.SetExternalCreateSucceeded(want, time.Now())
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))
							want.SetConditions(xpv2.Creating().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions(), cmpopts.EquateApproxTime(1*time.Second)); diff != "" {
								reason := "Successful managed resource creation should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(&NopConnector{}),
					WithCriticalAnnotationUpdater(CriticalAnnotationUpdateFn(func(_ context.Context, _ client.Object) error { return nil })),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"CreateSuccessfulAfterExternalCreatePendingAndDeterministicName": {
			reason: "Successful managed resource creation which was previously pending and has a deterministic external name should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							asModernManaged(obj, 42)
							meta.SetExternalCreatePending(obj, now.Time)

							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							meta.SetExternalCreatePending(want, time.Now())
							meta.SetExternalCreateSucceeded(want, time.Now())
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))
							want.SetConditions(xpv2.Creating().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions(), cmpopts.EquateApproxTime(1*time.Second)); diff != "" {
								reason := "Successful managed resource creation should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(&NopConnector{}),
					WithCriticalAnnotationUpdater(CriticalAnnotationUpdateFn(func(_ context.Context, _ client.Object) error { return nil })),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
					WithDeterministicExternalName(true),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"LateInitializeUpdateError": {
			reason: "Errors updating a managed resource to persist late initialized fields should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:    modernManagedMockGetFn(nil, 42),
						MockUpdate: test.NewMockUpdateFn(errBoom),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileError(errors.Wrap(errBoom, errUpdateManaged)).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors updating a managed resource should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: true, ResourceLateInitialized: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ExternalResourceUpToDate": {
			reason: "When the external resource exists and is up to date a requeue should be triggered after a long wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "A successful no-op reconcile should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"ExternalResourceUpToDateWithJitter": {
			reason: "When the external resource exists and is up to date a requeue should be triggered after a long wait with jitter added.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error {
							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
					WithPollJitterHook(time.Second),
				},
			},
			want: want{
				result: reconcile.Result{RequeueAfter: defaultPollInterval},
				resultCmpOpts: []cmp.Option{cmp.Comparer(func(l, r time.Duration) bool {
					diff := l - r
					if diff < 0 {
						diff = -diff
					}

					return diff < time.Second
				})},
			},
		},
		"ExternalResourceUpToDateWithPollIntervalHook": {
			reason: "When the external resource exists and is up to date a requeue should be triggered after a long wait processed by the interval hook.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error {
							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
					WithPollIntervalHook(func(_ resource.Managed, pollInterval time.Duration) time.Duration {
						return 2 * pollInterval
					}),
				},
			},
			want: want{
				result: reconcile.Result{RequeueAfter: 2 * defaultPollInterval},
			},
		},
		"ExternalResourceUpToDateWithMultiplePollIntervalHooks": {
			reason: "When the external resource exists and is up to date a requeue should be triggered after a long wait processed by the latest interval hook.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error {
							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
					WithPollJitterHook(time.Second),
					WithPollIntervalHook(func(_ resource.Managed, pollInterval time.Duration) time.Duration {
						return 2 * pollInterval
					}),
					WithPollIntervalHook(func(_ resource.Managed, pollInterval time.Duration) time.Duration {
						return 3 * pollInterval
					}),
				},
			},
			want: want{
				result: reconcile.Result{RequeueAfter: 3 * defaultPollInterval},
			},
		},
		"UpdateExternalError": {
			reason: "Errors while updating an external resource should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileError(errors.Wrap(errBoom, errReconcileUpdate)).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors while updating an external resource should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
							},
							UpdateFn: func(_ context.Context, _ resource.Managed) (ExternalUpdate, error) {
								return ExternalUpdate{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"PublishUpdateConnectionDetailsError": {
			reason: "Errors publishing connection details after an update should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors publishing connection details after an update should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
							},
							UpdateFn: func(_ context.Context, _ resource.Managed) (ExternalUpdate, error) {
								cd := ConnectionDetails{"update": []byte{}}
								return ExternalUpdate{ConnectionDetails: cd}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					withLocalConnectionPublishers(LocalConnectionPublisherFns{
						PublishConnectionFn: func(_ context.Context, _ resource.LocalConnectionSecretOwner, cd ConnectionDetails) (bool, error) {
							// We're called after observe, create, and update
							// but we only want to fail when publishing details
							// after an update.
							if _, ok := cd["update"]; ok {
								return false, errBoom
							}

							return false, nil
						},
					}),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"UpdateSuccessful": {
			reason: "A successful managed resource update should trigger a requeue after a long wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "A successful managed resource update should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
							},
							UpdateFn: func(_ context.Context, _ resource.Managed) (ExternalUpdate, error) {
								return ExternalUpdate{}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"TypedReconcilerUpdateSuccessful": {
			reason: "A successful managed resource update should trigger a requeue after a long wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: modernManagedMockGetFn(nil, 42),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "A successful managed resource update should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithTypedExternalConnector(TypedExternalConnectorFn[*fake.ModernManaged](func(_ context.Context, _ *fake.ModernManaged) (TypedExternalClient[*fake.ModernManaged], error) {
						c := &TypedExternalClientFns[*fake.ModernManaged]{
							ObserveFn: func(_ context.Context, _ *fake.ModernManaged) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
							},
							UpdateFn: func(_ context.Context, _ *fake.ModernManaged) (ExternalUpdate, error) {
								return ExternalUpdate{}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{
				result: reconcile.Result{RequeueAfter: defaultPollInterval},
			},
		},
		"ReconciliationPausedSuccessful": {
			reason: `If a managed resource has the pause annotation with value "true", there should be no further requeue requests.`,
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetAnnotations(map[string]string{meta.AnnotationKeyReconciliationPaused: "true"})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetAnnotations(map[string]string{meta.AnnotationKeyReconciliationPaused: "true"})
							want.SetConditions(xpv2.ReconcilePaused().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := `If managed resource has the pause annotation with value "true", it should acquire "Synced" status condition with the status "False" and the reason "ReconcilePaused".`
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
			},
			want: want{result: reconcile.Result{}},
		},
		"ManagementPolicyReconciliationPausedSuccessful": {
			reason: `If a managed resource has the pause annotation with value "true", there should be no further requeue requests.`,
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{})
							want.SetConditions(xpv2.ReconcilePaused().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := `If managed resource has the pause annotation with value "true", it should acquire "Synced" status condition with the status "False" and the reason "ReconcilePaused".`
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithManagementPolicies(),
					WithInitializers(),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{}},
		},
		"ReconciliationResumes": {
			reason: `If a managed resource has the pause annotation with some value other than "true" and the Synced=False/ReconcilePaused status condition, reconciliation should resume with requeueing.`,
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetAnnotations(map[string]string{meta.AnnotationKeyReconciliationPaused: "false"})
							mg.SetConditions(xpv2.ReconcilePaused())

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetAnnotations(map[string]string{meta.AnnotationKeyReconciliationPaused: "false"})
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := `Managed resource should acquire Synced=False/ReconcileSuccess status condition after a resume.`
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"ReconciliationPausedError": {
			reason: `If a managed resource has the pause annotation with value "true" and the status update due to reconciliation being paused fails, error should be reported causing an exponentially backed-off requeue.`,
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetAnnotations(map[string]string{meta.AnnotationKeyReconciliationPaused: "true"})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error {
							return errBoom
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
			},
			want: want{err: errors.Wrap(errBoom, errUpdateManagedStatus)},
		},
		"ManagementPoliciesUsedButNotEnabled": {
			reason: `If management policies tried to be used without enabling the feature, we should throw an error.`,
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionCreate})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionCreate})
							want.SetConditions(xpv2.ReconcileError(fmt.Errorf(errFmtManagementPolicyNonDefault, xpv2.ManagementPolicies{xpv2.ManagementActionCreate})).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := `If managed resource has a non default management policy but feature not enabled, it should return a proper error.`
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
			},
			want: want{result: reconcile.Result{}},
		},
		"ManagementPolicyNotSupported": {
			reason: `If an unsupported management policy is used, we should throw an error.`,
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionCreate})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionCreate})
							want.SetConditions(xpv2.ReconcileError(fmt.Errorf(errFmtManagementPolicyNotSupported, xpv2.ManagementPolicies{xpv2.ManagementActionCreate})).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := `If managed resource has non supported management policy, it should return a proper error.`
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithManagementPolicies(),
				},
			},
			want: want{result: reconcile.Result{}},
		},
		"CustomManagementPolicyNotSupported": {
			reason: `If a custom unsupported management policy is used, we should throw an error.`,
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})
							want.SetConditions(xpv2.ReconcileError(fmt.Errorf(errFmtManagementPolicyNotSupported, xpv2.ManagementPolicies{xpv2.ManagementActionAll})).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := `If managed resource has non supported management policy, it should return a proper error.`
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithManagementPolicies(),
					WithReconcilerSupportedManagementPolicies([]sets.Set[xpv2.ManagementAction]{sets.New(xpv2.ManagementActionObserve)}),
				},
			},
			want: want{result: reconcile.Result{}},
		},
		"ObserveOnlyResourceDoesNotExist": {
			reason: "With only Observe management action, observing a resource that does not exist should be reported as a conditioned status error and requeued after the poll interval, not via the error rate limiter.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve})
							want.SetConditions(xpv2.ReconcileError(errors.Wrap(errors.New(errExternalResourceNotExist), errReconcileObserve)).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Resource does not exist should be reported as a conditioned status when ObserveOnly."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithPollInterval(10 * time.Minute),
					WithInitializers(),
					WithManagementPolicies(),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: 10 * time.Minute}},
		},
		"ObserveOnlyPublishConnectionDetailsError": {
			reason: "With Observe, errors publishing connection details after observation should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve})
							want.SetConditions(xpv2.ReconcileError(errBoom).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors publishing connection details after observation should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithManagementPolicies(),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					withLocalConnectionPublishers(LocalConnectionPublisherFns{
						PublishConnectionFn: func(_ context.Context, _ resource.LocalConnectionSecretOwner, _ ConnectionDetails) (bool, error) {
							return false, errBoom
						},
					}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ObserveOnlySuccessfulObserve": {
			reason: "With Observe, a successful managed resource observe should trigger a requeue after a long wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve})
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "With ObserveOnly, a successful managed resource observation should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithManagementPolicies(),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					withLocalConnectionPublishers(LocalConnectionPublisherFns{
						PublishConnectionFn: func(_ context.Context, _ resource.LocalConnectionSecretOwner, _ ConnectionDetails) (bool, error) {
							return false, nil
						},
					}),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"ObserveUpdateResourceDoesNotExist": {
			reason: "With only Observe and Update management actions, observing a resource that does not exist should not call the Update external functions and should be reported as a conditioned status and requeued after the poll interval, not via the error rate limiter.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionUpdate})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionUpdate})
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Resource does not exist should be reported as a conditioned status when only Observe and Update actions are allowed."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithPollInterval(10 * time.Minute),
					WithInitializers(),
					WithManagementPolicies(),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: false}, nil
							},
							UpdateFn: func(_ context.Context, _ resource.Managed) (ExternalUpdate, error) {
								// Update should not be called in this scenario
								return ExternalUpdate{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: 10 * time.Minute}},
		},
		"ManagementPolicyAllCreateSuccessful": {
			reason: "Successful managed resource creation using management policy all should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})

							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})
							meta.SetExternalCreatePending(want, time.Now())
							meta.SetExternalCreateSucceeded(want, time.Now())
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))
							want.SetConditions(xpv2.Creating().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions(), cmpopts.EquateApproxTime(1*time.Second)); diff != "" {
								reason := "Successful managed resource creation should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithManagementPolicies(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(&NopConnector{}),
					WithCriticalAnnotationUpdater(CriticalAnnotationUpdateFn(func(_ context.Context, _ client.Object) error { return nil })),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ManagementPolicyCreateCreateSuccessful": {
			reason: "Successful managed resource creation using management policy Create should trigger a requeue after a short wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})

							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})
							meta.SetExternalCreatePending(want, time.Now())
							meta.SetExternalCreateSucceeded(want, time.Now())
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))
							want.SetConditions(xpv2.Creating().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions(), cmpopts.EquateApproxTime(1*time.Second)); diff != "" {
								reason := "Successful managed resource creation should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithManagementPolicies(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(&NopConnector{}),
					WithCriticalAnnotationUpdater(CriticalAnnotationUpdateFn(func(_ context.Context, _ client.Object) error { return nil })),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{Requeue: true}}, //nolint:staticcheck // TODO: Requeue is deprecated. Migrate to RequeueAfter once we've decided how to replace its rate limited backoff.
		},
		"ManagementPolicyImmutable": {
			reason: "Successful reconciliation skipping update should trigger a requeue after a long wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionLateInitialize, xpv2.ManagementActionCreate, xpv2.ManagementActionDelete})

							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(errBoom),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionLateInitialize, xpv2.ManagementActionCreate, xpv2.ManagementActionDelete})
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := `Managed resource should acquire Synced=False/ReconcileSuccess status condition.`
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithManagementPolicies(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
							},
							UpdateFn: func(_ context.Context, _ resource.Managed) (ExternalUpdate, error) {
								return ExternalUpdate{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"ManagementPolicyAllUpdateSuccessful": {
			reason: "A successful managed resource update using management policies should trigger a requeue after a long wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42).WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "A successful managed resource update should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithManagementPolicies(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
							},
							UpdateFn: func(_ context.Context, _ resource.Managed) (ExternalUpdate, error) {
								return ExternalUpdate{}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"ManagementPolicyUpdateUpdateSuccessful": {
			reason: "A successful managed resource update using management policies should trigger a requeue after a long wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})

							return nil
						}),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "A successful managed resource update should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithManagementPolicies(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
							},
							UpdateFn: func(_ context.Context, _ resource.Managed) (ExternalUpdate, error) {
								return ExternalUpdate{}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"ManagementPolicySkipLateInitialize": {
			reason: "Should skip updating a managed resource to persist late initialized fields and should trigger a requeue after a long wait.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionUpdate, xpv2.ManagementActionCreate, xpv2.ManagementActionDelete})

							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(errBoom),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
							want := newModernManaged(42)
							want.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionUpdate, xpv2.ManagementActionCreate, xpv2.ManagementActionDelete})
							want.SetConditions(xpv2.ReconcileSuccess().WithObservedGeneration(42))

							if diff := cmp.Diff(want, obj, test.EquateConditions()); diff != "" {
								reason := "Errors updating a managed resource should be reported as a conditioned status."
								t.Errorf("\nReason: %s\n-want, +got:\n%s", reason, diff)
							}

							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithInitializers(),
					WithManagementPolicies(),
					WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: true, ResourceLateInitialized: true}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
					WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"ObserveAndLateInitializePolicy": {
			reason: "If management policy is set to Observe and LateInitialize, reconciliation should proceed",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionLateInitialize})

							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error {
							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithManagementPolicies(),
					WithReconcilerSupportedManagementPolicies(defaultSupportedManagementPolicies()),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
		"ObserveUpdateAndLateInitializePolicy": {
			reason: "If management policy is set to Observe, Update and LateInitialize, reconciliation should proceed",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							mg := asModernManaged(obj, 42)
							mg.SetManagementPolicies(xpv2.ManagementPolicies{
								xpv2.ManagementActionObserve,
								xpv2.ManagementActionUpdate,
								xpv2.ManagementActionLateInitialize,
							})

							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error {
							return nil
						}),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithManagementPolicies(),
					WithReconcilerSupportedManagementPolicies(defaultSupportedManagementPolicies()),
				},
			},
			want: want{result: reconcile.Result{RequeueAfter: defaultPollInterval}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewReconciler(tc.args.m, tc.args.mg, tc.args.o...)

			got, err := r.Reconcile(context.Background(), reconcile.Request{})
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\nReason: %s\nr.Reconcile(...): -want error, +got error:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.result, got, tc.want.resultCmpOpts...); diff != "" {
				t.Errorf("\nReason: %s\nr.Reconcile(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestManagementPoliciesResolverIsPaused(t *testing.T) {
	type args struct {
		enabled bool
		policy  xpv2.ManagementPolicies
	}

	cases := map[string]struct {
		reason string
		args   args
		want   bool
	}{
		"Disabled": {
			reason: "Should return false if management policies are disabled",
			args: args{
				enabled: false,
				policy:  xpv2.ManagementPolicies{},
			},
			want: false,
		},
		"EnabledEmptyPolicies": {
			reason: "Should return true if the management policies are enabled and empty",
			args: args{
				enabled: true,
				policy:  xpv2.ManagementPolicies{},
			},
			want: true,
		},
		"EnabledNonEmptyPolicies": {
			reason: "Should return true if the management policies are enabled and non empty",
			args: args{
				enabled: true,
				policy:  xpv2.ManagementPolicies{xpv2.ManagementActionAll},
			},
			want: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewManagementPoliciesResolver(tc.args.enabled, tc.args.policy)
			if diff := cmp.Diff(tc.want, r.IsPaused()); diff != "" {
				t.Errorf("\nReason: %s\nIsPaused(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestManagementPoliciesResolverValidate(t *testing.T) {
	type args struct {
		enabled bool
		policy  xpv2.ManagementPolicies
	}

	cases := map[string]struct {
		reason string
		args   args
		want   error
	}{
		"Enabled": {
			reason: "Should return nil if the management policy is enabled.",
			args: args{
				enabled: true,
				policy:  xpv2.ManagementPolicies{},
			},
			want: nil,
		},
		"DisabledNonDefault": {
			reason: "Should return error if the management policy is non-default and disabled.",
			args: args{
				enabled: false,
				policy:  xpv2.ManagementPolicies{xpv2.ManagementActionCreate},
			},
			want: fmt.Errorf(errFmtManagementPolicyNonDefault, []xpv2.ManagementAction{xpv2.ManagementActionCreate}),
		},
		"DisabledDefault": {
			reason: "Should return nil if the management policy is default and disabled.",
			args: args{
				enabled: false,
				policy:  xpv2.ManagementPolicies{xpv2.ManagementActionAll},
			},
			want: nil,
		},
		"EnabledSupported": {
			reason: "Should return nil if the management policy is supported.",
			args: args{
				enabled: true,
				policy:  xpv2.ManagementPolicies{xpv2.ManagementActionAll},
			},
			want: nil,
		},
		"EnabledNotSupported": {
			reason: "Should return err if the management policy is not supported.",
			args: args{
				enabled: true,
				policy:  xpv2.ManagementPolicies{xpv2.ManagementActionDelete},
			},
			want: fmt.Errorf(errFmtManagementPolicyNotSupported, []xpv2.ManagementAction{xpv2.ManagementActionDelete}),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewManagementPoliciesResolver(tc.args.enabled, tc.args.policy)
			if diff := cmp.Diff(tc.want, r.Validate(), test.EquateErrors()); diff != "" {
				t.Errorf("\nReason: %s\nIsNonDefault(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestManagementPoliciesResolverShouldCreate(t *testing.T) {
	type args struct {
		managementPoliciesEnabled bool
		policy                    xpv2.ManagementPolicies
	}

	cases := map[string]struct {
		reason string
		args   args
		want   bool
	}{
		"ManagementPoliciesDisabled": {
			reason: "Should return true if management policies are disabled",
			args: args{
				managementPoliciesEnabled: false,
			},
			want: true,
		},
		"ManagementPoliciesEnabledHasCreate": {
			reason: "Should return true if management policies are enabled and managementPolicies has action Create",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionCreate},
			},
			want: true,
		},
		"ManagementPoliciesEnabledHasCreateAll": {
			reason: "Should return true if management policies are enabled and managementPolicies has action All",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionAll},
			},
			want: true,
		},
		"ManagementPoliciesEnabledActionNotAllowed": {
			reason: "Should return false if management policies are enabled and managementPolicies does not have Create",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionObserve},
			},
			want: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewManagementPoliciesResolver(tc.args.managementPoliciesEnabled, tc.args.policy)
			if diff := cmp.Diff(tc.want, r.ShouldCreate()); diff != "" {
				t.Errorf("\nReason: %s\nShouldCreate(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestManagementPoliciesResolverShouldUpdate(t *testing.T) {
	type args struct {
		managementPoliciesEnabled bool
		policy                    xpv2.ManagementPolicies
	}

	cases := map[string]struct {
		reason string
		args   args
		want   bool
	}{
		"ManagementPoliciesDisabled": {
			reason: "Should return true if management policies are disabled",
			args: args{
				managementPoliciesEnabled: false,
			},
			want: true,
		},
		"ManagementPoliciesEnabledHasUpdate": {
			reason: "Should return true if management policies are enabled and managementPolicies has action Update",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionUpdate},
			},
			want: true,
		},
		"ManagementPoliciesEnabledHasUpdateAll": {
			reason: "Should return true if management policies are enabled and managementPolicies has action All",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionAll},
			},
			want: true,
		},
		"ManagementPoliciesEnabledActionNotAllowed": {
			reason: "Should return false if management policies are enabled and managementPolicies does not have Update",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionObserve},
			},
			want: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewManagementPoliciesResolver(tc.args.managementPoliciesEnabled, tc.args.policy)
			if diff := cmp.Diff(tc.want, r.ShouldUpdate()); diff != "" {
				t.Errorf("\nReason: %s\nShouldUpdate(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestManagementPoliciesResolverShouldLateInitialize(t *testing.T) {
	type args struct {
		managementPoliciesEnabled bool
		policy                    xpv2.ManagementPolicies
	}

	cases := map[string]struct {
		reason string
		args   args
		want   bool
	}{
		"ManagementPoliciesDisabled": {
			reason: "Should return true if management policies are disabled",
			args: args{
				managementPoliciesEnabled: false,
			},
			want: true,
		},
		"ManagementPoliciesEnabledHasLateInitialize": {
			reason: "Should return true if management policies are enabled and managementPolicies has action LateInitialize",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionLateInitialize},
			},
			want: true,
		},
		"ManagementPoliciesEnabledHasLateInitializeAll": {
			reason: "Should return true if management policies are enabled and managementPolicies has action All",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionAll},
			},
			want: true,
		},
		"ManagementPoliciesEnabledActionNotAllowed": {
			reason: "Should return false if management policies are enabled and managementPolicies does not have LateInitialize",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionObserve},
			},
			want: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewManagementPoliciesResolver(tc.args.managementPoliciesEnabled, tc.args.policy)
			if diff := cmp.Diff(tc.want, r.ShouldLateInitialize()); diff != "" {
				t.Errorf("\nReason: %s\nShouldLateInitialize(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestManagementPoliciesResolverOnlyObserve(t *testing.T) {
	type args struct {
		managementPoliciesEnabled bool
		policy                    xpv2.ManagementPolicies
	}

	cases := map[string]struct {
		reason string
		args   args
		want   bool
	}{
		"ManagementPoliciesDisabled": {
			reason: "Should return false if management policies are disabled",
			args: args{
				managementPoliciesEnabled: false,
			},
			want: false,
		},
		"ManagementPoliciesEnabledHasOnlyObserve": {
			reason: "Should return true if management policies are enabled and managementPolicies has action LateInitialize",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionObserve},
			},
			want: true,
		},
		"ManagementPoliciesEnabledHasMultipleActions": {
			reason: "Should return false if management policies are enabled and managementPolicies has multiple actions",
			args: args{
				managementPoliciesEnabled: true,
				policy:                    xpv2.ManagementPolicies{xpv2.ManagementActionLateInitialize, xpv2.ManagementActionObserve},
			},
			want: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewManagementPoliciesResolver(tc.args.managementPoliciesEnabled, tc.args.policy)
			if diff := cmp.Diff(tc.want, r.ShouldOnlyObserve()); diff != "" {
				t.Errorf("\nReason: %s\nShouldOnlyObserve(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestShouldDelete(t *testing.T) {
	type args struct {
		managementPoliciesEnabled bool
		managed                   resource.Managed
	}

	type want struct {
		delete bool
	}

	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"ManagementPoliciesDisabled": {
			reason: "Should delete if management policies are disabled",
			args: args{
				managementPoliciesEnabled: false,
				managed:                   &fake.ModernManaged{},
			},
			want: want{delete: true},
		},
		"DeleteManagementActionAll": {
			reason: "Should delete if management policies are enabled and management policy is set to All.",
			args: args{
				managementPoliciesEnabled: true,
				managed: &fake.ModernManaged{
					Manageable: fake.Manageable{
						Policy: xpv2.ManagementPolicies{xpv2.ManagementActionAll},
					},
				},
			},
			want: want{delete: true},
		},
		"ManagementActionDelete": {
			reason: "Should delete if management policies are enabled and management policy has action Delete.",
			args: args{
				managementPoliciesEnabled: true,
				managed: &fake.ModernManaged{
					Manageable: fake.Manageable{
						Policy: xpv2.ManagementPolicies{xpv2.ManagementActionDelete},
					},
				},
			},
			want: want{delete: true},
		},
		"ManagementActionNoDelete": {
			reason: "Should orphan if management policies are enabled and management policy does not have action Delete.",
			args: args{
				managementPoliciesEnabled: true,
				managed: &fake.ModernManaged{
					Manageable: fake.Manageable{
						Policy: xpv2.ManagementPolicies{xpv2.ManagementActionObserve},
					},
				},
			},
			want: want{delete: false},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewManagementPoliciesResolver(tc.args.managementPoliciesEnabled, tc.args.managed.GetManagementPolicies())
			if diff := cmp.Diff(tc.want.delete, r.ShouldDelete()); diff != "" {
				t.Errorf("\nReason: %s\nShouldDelete(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestReconcilerChangeLogs(t *testing.T) {
	type args struct {
		m  manager.Manager
		mg resource.ManagedKind
		o  []ReconcilerOption
		c  *changeLogServiceClient
	}

	type want struct {
		callCount  int
		opType     v1alpha1.OperationType
		errMessage string
	}

	now := metav1.Now()
	errBoom := errors.New("boom")

	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"CreateSuccessfulWithChangeLogs": {
			reason: "Successful managed resource creation should send a create change log entry when change logs are enabled.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:          modernManagedMockGetFn(nil, 42),
						MockUpdate:       test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error { return nil }),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								// resource doesn't exist, which should trigger a create operation
								return ExternalObservation{ResourceExists: false, ResourceUpToDate: false}, nil
							},
							CreateFn: func(_ context.Context, _ resource.Managed) (ExternalCreation, error) {
								return ExternalCreation{}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
				c: &changeLogServiceClient{},
			},
			want: want{
				callCount:  1,
				opType:     v1alpha1.OperationType_OPERATION_TYPE_CREATE,
				errMessage: "",
			},
		},
		"CreateFailureWithChangeLogs": {
			reason: "Failed managed resource creation should send a create change log entry with the error when change logs are enabled.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:          modernManagedMockGetFn(nil, 42),
						MockUpdate:       test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error { return nil }),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								// resource doesn't exist, which should trigger a create operation
								return ExternalObservation{ResourceExists: false, ResourceUpToDate: false}, nil
							},
							CreateFn: func(_ context.Context, _ resource.Managed) (ExternalCreation, error) {
								// return an error from Create to simulate a failed creation
								return ExternalCreation{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
				c: &changeLogServiceClient{},
			},
			want: want{
				callCount:  1,
				opType:     v1alpha1.OperationType_OPERATION_TYPE_CREATE,
				errMessage: errBoom.Error(),
			},
		},
		"UpdateSuccessfulWithChangeLogs": {
			reason: "Successful managed resource update should send an update change log entry when change logs are enabled.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:          modernManagedMockGetFn(nil, 42),
						MockUpdate:       test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error { return nil }),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								// resource exists but isn't up to date, which should trigger an update operation
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
							},
							UpdateFn: func(_ context.Context, _ resource.Managed) (ExternalUpdate, error) {
								return ExternalUpdate{}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
				c: &changeLogServiceClient{},
			},
			want: want{
				callCount:  1,
				opType:     v1alpha1.OperationType_OPERATION_TYPE_UPDATE,
				errMessage: "",
			},
		},
		"UpdateFailureWithChangeLogs": {
			reason: "Failed managed resource update should send an update change log entry with the error when change logs are enabled.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet:          modernManagedMockGetFn(nil, 42),
						MockUpdate:       test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error { return nil }),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								// resource exists but isn't up to date, which should trigger an update operation
								return ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
							},
							UpdateFn: func(_ context.Context, _ resource.Managed) (ExternalUpdate, error) {
								// return an error from Update to simulate a failed update
								return ExternalUpdate{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
				c: &changeLogServiceClient{},
			},
			want: want{
				callCount:  1,
				opType:     v1alpha1.OperationType_OPERATION_TYPE_UPDATE,
				errMessage: errBoom.Error(),
			},
		},
		"DeleteSuccessfulWithChangeLogs": {
			reason: "Successful managed resource delete should send a delete change log entry when change logs are enabled.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							// set a deletion timestamp, which should trigger a delete operation
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)

							return nil
						}),
						MockUpdate:       test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error { return nil }),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								// resource exists but we set a deletion timestamp above, which should trigger a delete operation
								return ExternalObservation{ResourceExists: true}, nil
							},
							DeleteFn: func(_ context.Context, _ resource.Managed) (ExternalDelete, error) {
								return ExternalDelete{}, nil
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
				c: &changeLogServiceClient{},
			},
			want: want{
				callCount:  1,
				opType:     v1alpha1.OperationType_OPERATION_TYPE_DELETE,
				errMessage: "",
			},
		},
		"DeleteFailureWithChangeLogs": {
			reason: "Failed managed resource delete should send a delete change log entry with the error when change logs are enabled.",
			args: args{
				m: &fake.Manager{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							// set a deletion timestamp, which should trigger a delete operation
							mg := asModernManaged(obj, 42)
							mg.SetDeletionTimestamp(&now)

							return nil
						}),
						MockUpdate:       test.NewMockUpdateFn(nil),
						MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error { return nil }),
					},
					Scheme: fake.SchemeWith(&fake.ModernManaged{}),
				},
				mg: resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				o: []ReconcilerOption{
					WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
						c := &ExternalClientFns{
							ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
								// resource exists but we set a deletion timestamp above, which should trigger a delete operation
								return ExternalObservation{ResourceExists: true}, nil
							},
							DeleteFn: func(_ context.Context, _ resource.Managed) (ExternalDelete, error) {
								// return an error from Delete to simulate a failed delete
								return ExternalDelete{}, errBoom
							},
							DisconnectFn: func(_ context.Context) error {
								return nil
							},
						}

						return c, nil
					})),
				},
				c: &changeLogServiceClient{},
			},
			want: want{
				callCount:  1,
				opType:     v1alpha1.OperationType_OPERATION_TYPE_DELETE,
				errMessage: errBoom.Error(),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.args.o = append(tc.args.o, WithChangeLogger(NewGRPCChangeLogger(tc.args.c, WithProviderVersion("provider-cool:v9.99.999"))))
			r := NewReconciler(tc.args.m, tc.args.mg, tc.args.o...)
			r.Reconcile(context.Background(), reconcile.Request{})

			if diff := cmp.Diff(tc.want.callCount, len(tc.args.c.requests)); diff != "" {
				t.Errorf("\nReason: %s\nr.Reconcile(...): -want callCount, +got callCount:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.opType, tc.args.c.requests[0].GetEntry().GetOperation()); diff != "" {
				t.Errorf("\nReason: %s\nr.Reconcile(...): -want opType, +got opType:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.errMessage, tc.args.c.requests[0].GetEntry().GetErrorMessage()); diff != "" {
				t.Errorf("\nReason: %s\nr.Reconcile(...): -want errMessage, +got errMessage:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestEffectivePollInterval(t *testing.T) {
	cases := map[string]struct {
		reason          string
		pollInterval    time.Duration
		minPollInterval time.Duration
		annotation      string
		want            time.Duration
	}{
		"NoAnnotationReturnsDefault": {
			reason:          "When no annotation is set, the default poll interval is returned.",
			pollInterval:    10 * time.Minute,
			minPollInterval: 1 * time.Second,
			want:            10 * time.Minute,
		},
		"ValidAnnotationAboveMinimumReturnsAnnotation": {
			reason:          "When the annotation is at or above the minimum, it overrides the default.",
			pollInterval:    10 * time.Minute,
			minPollInterval: 1 * time.Second,
			annotation:      "24h",
			want:            24 * time.Hour,
		},
		"ValidAnnotationAtMinimumReturnsAnnotation": {
			reason:          "When the annotation equals the minimum exactly, it is returned as-is.",
			pollInterval:    10 * time.Minute,
			minPollInterval: 30 * time.Second,
			annotation:      "30s",
			want:            30 * time.Second,
		},
		"ValidAnnotationBelowMinimumReturnsMinimum": {
			reason:          "When the annotation is below the minimum, the minimum is returned.",
			pollInterval:    10 * time.Minute,
			minPollInterval: 30 * time.Second,
			annotation:      "1s",
			want:            30 * time.Second,
		},
		"InvalidAnnotationReturnsDefault": {
			reason:          "When the annotation cannot be parsed, the default poll interval is returned.",
			pollInterval:    5 * time.Minute,
			minPollInterval: 1 * time.Second,
			annotation:      "not-a-duration",
			want:            5 * time.Minute,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := &Reconciler{
				pollInterval:    tc.pollInterval,
				minPollInterval: tc.minPollInterval,
			}

			mg := &fake.ModernManaged{}
			if tc.annotation != "" {
				mg.SetAnnotations(map[string]string{
					meta.AnnotationKeyPollInterval: tc.annotation,
				})
			}

			got := r.effectivePollInterval(mg)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\neffectivePollInterval(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestAfterLastCreateResult(t *testing.T) {
	second := time.Date(2026, time.November, 16, 12, 0, 30, 0, time.UTC)

	cases := map[string]struct {
		reason    string
		failed    time.Time
		succeeded time.Time
		now       time.Time
		want      bool
	}{
		"NoCreateResult": {
			reason: "A resource that has never recorded a create result can record a pending create at any time.",
			now:    second.Add(400 * time.Millisecond),
			want:   true,
		},
		"FailedDuringCurrentSecond": {
			reason: "A pending create recorded in the second of a failed create would not be newer than it.",
			failed: second.Add(200 * time.Millisecond),
			now:    second.Add(400 * time.Millisecond),
			want:   false,
		},
		"SucceededDuringCurrentSecond": {
			reason:    "The most recent result counts, here a success after an older failure.",
			failed:    second.Add(-time.Minute),
			succeeded: second,
			now:       second.Add(900 * time.Millisecond),
			want:      false,
		},
		"FailedDuringPreviousSecond": {
			reason: "A pending create recorded in a later second than the last result is newer than it.",
			failed: second.Add(-time.Millisecond),
			now:    second,
			want:   true,
		},
		"FailedInTheFuture": {
			reason: "A result recorded by a clock that is ahead of ours is not yet in the past.",
			failed: second.Add(time.Hour),
			now:    second,
			want:   false,
		},
		"SucceededInTheFuture": {
			reason:    "A success recorded in the future counts, even when the failure before it is in an earlier second.",
			failed:    second,
			succeeded: second.Add(2 * time.Second),
			now:       second.Add(1500 * time.Millisecond),
			want:      false,
		},
		"OtherTimeZone": {
			reason: "Results are compared as instants, whatever time zone they were recorded in.",
			failed: second.In(time.FixedZone("UTC+0530", 5*60*60+30*60)),
			now:    second.Add(500 * time.Millisecond),
			want:   false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			mg := &fake.ModernManaged{}
			if !tc.failed.IsZero() {
				meta.SetExternalCreateFailed(mg, tc.failed)
			}

			if !tc.succeeded.IsZero() {
				meta.SetExternalCreateSucceeded(mg, tc.succeeded)
			}

			got := afterLastCreateResult(mg, tc.now)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nafterLastCreateResult(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestReconcilePollIntervalAnnotation(t *testing.T) {
	cases := map[string]struct {
		reason          string
		pollInterval    time.Duration
		minPollInterval time.Duration
		annotation      string
		wantApprox      time.Duration
		wantTolerance   time.Duration
	}{
		"AnnotationOverridesPollInterval": {
			reason:          "When a valid poll interval annotation is set, it should override the controller-level poll interval.",
			pollInterval:    1 * time.Minute,
			minPollInterval: 1 * time.Second,
			annotation:      "24h",
			wantApprox:      24 * time.Hour,
			wantTolerance:   1 * time.Second,
		},
		"InvalidAnnotationFallsBack": {
			reason:          "When an invalid poll interval annotation is set, the controller-level poll interval should be used.",
			pollInterval:    5 * time.Minute,
			minPollInterval: 1 * time.Second,
			annotation:      "not-a-duration",
			wantApprox:      5 * time.Minute,
			wantTolerance:   1 * time.Second,
		},
		"AnnotationBelowMinimumClampsToMin": {
			reason:          "When a poll interval annotation is below the configured minimum, the minimum should be used.",
			pollInterval:    10 * time.Minute,
			minPollInterval: 30 * time.Second,
			annotation:      "1s",
			wantApprox:      30 * time.Second,
			wantTolerance:   1 * time.Second,
		},
		"NoAnnotationUsesDefault": {
			reason:          "When no poll interval annotation is set, the controller-level poll interval should be used.",
			pollInterval:    10 * time.Minute,
			minPollInterval: 1 * time.Second,
			wantApprox:      10 * time.Minute,
			wantTolerance:   1 * time.Second,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewReconciler(&fake.Manager{
				Client: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						mg := asModernManaged(obj, 42)
						if tc.annotation != "" {
							mg.SetAnnotations(map[string]string{
								meta.AnnotationKeyPollInterval: tc.annotation,
							})
						}
						return nil
					}),
					MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error {
						return nil
					}),
				},
				Scheme: fake.SchemeWith(&fake.ModernManaged{}),
			}, resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				WithPollInterval(tc.pollInterval),
				WithMinPollInterval(tc.minPollInterval),
				WithInitializers(),
				WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
				WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
					return &ExternalClientFns{
						ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
							return ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
						},
						DisconnectFn: func(_ context.Context) error { return nil },
					}, nil
				})),
				WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
			)

			got, err := r.Reconcile(context.Background(), reconcile.Request{})
			if diff := cmp.Diff(nil, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("\n%s\nr.Reconcile(...): -want error, +got error:\n%s", tc.reason, diff)
			}

			diff := got.RequeueAfter - tc.wantApprox
			if diff < 0 {
				diff = -diff
			}
			if diff > tc.wantTolerance {
				t.Errorf("\n%s\nr.Reconcile(...): want RequeueAfter ~%v (±%v), got %v",
					tc.reason, tc.wantApprox, tc.wantTolerance, got.RequeueAfter)
			}
		})
	}
}

func TestReconcileRequestAnnotation(t *testing.T) {
	type want struct {
		result reconcile.Result
		err    error
		token  string
	}

	cases := map[string]struct {
		reason     string
		annotation string
		handled    string
		want       want
	}{
		"NewReconcileRequestRecordsToken": {
			reason:     "A new reconcile-requested-at token should be recorded in status.lastHandledReconcileAt.",
			annotation: "1705312200",
			want: want{
				result: reconcile.Result{RequeueAfter: defaultPollInterval},
				token:  "1705312200",
			},
		},
		"AlreadyHandledReconcileRequestIsNoOp": {
			reason:     "When the token matches lastHandledReconcileAt, status should remain unchanged.",
			annotation: "already-handled",
			handled:    "already-handled",
			want: want{
				result: reconcile.Result{RequeueAfter: defaultPollInterval},
				token:  "already-handled",
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewReconciler(&fake.Manager{
				Client: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						mg := asModernManaged(obj, 42)
						mg.SetAnnotations(map[string]string{
							meta.AnnotationKeyReconcileRequestedAt: tc.annotation,
						})
						if tc.handled != "" {
							mg.SetLastHandledReconcileAt(tc.handled)
						}
						return nil
					}),
					MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
						mg := obj.(*fake.ModernManaged)
						got := mg.GetLastHandledReconcileAt()
						if diff := cmp.Diff(tc.want.token, got); diff != "" {
							t.Errorf("\n%s\nstatus.lastHandledReconcileAt: -want, +got:\n%s", tc.reason, diff)
						}
						return nil
					}),
				},
				Scheme: fake.SchemeWith(&fake.ModernManaged{}),
			}, resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				WithInitializers(),
				WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
				WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
					return &ExternalClientFns{
						ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
							return ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
						},
						DisconnectFn: func(_ context.Context) error { return nil },
					}, nil
				})),
				WithFinalizer(resource.FinalizerFns{AddFinalizerFn: func(_ context.Context, _ resource.Object) error { return nil }}),
			)

			got, err := r.Reconcile(context.Background(), reconcile.Request{})
			if diff := cmp.Diff(tc.want.err, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nr.Reconcile(...): -want error, +got error:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.result, got); diff != "" {
				t.Errorf("\n%s\nr.Reconcile(...): -want result, +got result:\n%s", tc.reason, diff)
			}
		})
	}
}

func asModernManaged(obj client.Object, generation int64) *fake.ModernManaged {
	mg := obj.(*fake.ModernManaged)
	mg.Generation = generation

	return mg
}

func newModernManaged(generation int64) *fake.ModernManaged {
	mg := &fake.ModernManaged{}
	mg.Generation = generation

	return mg
}

func modernManagedMockGetFn(err error, generation int64) test.MockGetFn {
	return test.NewMockGetFn(err, func(obj client.Object) error {
		asModernManaged(obj, generation)
		return nil
	})
}

// TestReconcilePropagationFinalizersDoNotDelayDelete ensures Kubernetes
// propagation finalizers do not prevent external deletion.
func TestReconcilePropagationFinalizersDoNotDelayDelete(t *testing.T) {
	errBoom := errors.New("boom")
	now := metav1.Now()

	cases := map[string]struct {
		reason           string
		finalizers       []string
		wantDeleteCalled bool
	}{
		"ForegroundDeletion": {
			reason:           "Kubernetes' foregroundDeletion finalizer must not delay the external delete.",
			finalizers:       []string{FinalizerName, metav1.FinalizerDeleteDependents},
			wantDeleteCalled: true,
		},
		"OrphanDependents": {
			reason:           "Kubernetes' orphan finalizer must not delay the external delete.",
			finalizers:       []string{FinalizerName, metav1.FinalizerOrphanDependents},
			wantDeleteCalled: true,
		},
		"BothPropagationFinalizers": {
			reason:           "Neither propagation finalizer must delay the external delete.",
			finalizers:       []string{FinalizerName, metav1.FinalizerDeleteDependents, metav1.FinalizerOrphanDependents},
			wantDeleteCalled: true,
		},
		"ForeignFinalizer": {
			reason:           "A finalizer belonging to another controller must still delay the external delete.",
			finalizers:       []string{FinalizerName, "example.org/another-controller"},
			wantDeleteCalled: false,
		},
		"ForeignFinalizerAlongsidePropagation": {
			reason:           "A foreign finalizer must delay the external delete even when a propagation finalizer is also present.",
			finalizers:       []string{FinalizerName, metav1.FinalizerDeleteDependents, "example.org/another-controller"},
			wantDeleteCalled: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			deleteCalled := false

			m := &fake.Manager{
				Client: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						mg := asModernManaged(obj, 42)
						mg.SetDeletionTimestamp(&now)
						mg.SetFinalizers(tc.finalizers)

						return nil
					}),
					MockUpdate:       test.NewMockUpdateFn(nil),
					MockStatusUpdate: test.NewMockSubResourceUpdateFn(nil),
				},
				Scheme: fake.SchemeWith(&fake.ModernManaged{}),
			}

			r := NewReconciler(m, resource.ManagedKind(fake.GVK(&fake.ModernManaged{})),
				WithInitializers(),
				WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
				WithExternalConnector(ExternalConnectorFn(func(_ context.Context, _ resource.Managed) (ExternalClient, error) {
					return &ExternalClientFns{
						ObserveFn: func(_ context.Context, _ resource.Managed) (ExternalObservation, error) {
							return ExternalObservation{ResourceExists: true}, nil
						},
						// Stop after recording whether Delete was called.
						DeleteFn: func(_ context.Context, _ resource.Managed) (ExternalDelete, error) {
							deleteCalled = true
							return ExternalDelete{}, errBoom
						},
						DisconnectFn: func(_ context.Context) error { return nil },
					}, nil
				})),
			)

			if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
				t.Errorf("%s\nr.Reconcile(...): unexpected error: %v", tc.reason, err)
			}

			if diff := cmp.Diff(tc.wantDeleteCalled, deleteCalled); diff != "" {
				t.Errorf("%s\nr.Reconcile(...): -want external Delete called, +got:\n%s", tc.reason, diff)
			}
		})
	}
}
