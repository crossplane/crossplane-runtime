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
	"encoding/json"
	"slices"
	"testing"
	"time"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/managedfields/managedfieldstest"
	"k8s.io/client-go/openapi/openapitest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/typed"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
)

var (
	_ Initializer              = &NameAsExternalName{}
	_ ConnectionPublisher      = &APISecretPublisher{}
	_ LocalConnectionPublisher = &APILocalSecretPublisher{}
)

func TestNameAsExternalName(t *testing.T) {
	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	type want struct {
		err error
		mg  resource.Managed
	}

	errBoom := errors.New("boom")
	testExternalName := "my-" +
		"external-name"

	cases := map[string]struct {
		client client.Client
		args   args
		want   want
	}{
		"UpdateManagedError": {
			client: &test.MockClient{MockUpdate: test.NewMockUpdateFn(errBoom)},
			args: args{
				ctx: context.Background(),
				mg:  &fake.LegacyManaged{ObjectMeta: metav1.ObjectMeta{Name: testExternalName}},
			},
			want: want{
				err: errors.Wrap(errBoom, errUpdateManaged),
				mg: &fake.LegacyManaged{ObjectMeta: metav1.ObjectMeta{
					Name:        testExternalName,
					Annotations: map[string]string{meta.AnnotationKeyExternalName: testExternalName},
				}},
			},
		},
		"UpdateSuccessful": {
			client: &test.MockClient{MockUpdate: test.NewMockUpdateFn(nil)},
			args: args{
				ctx: context.Background(),
				mg:  &fake.LegacyManaged{ObjectMeta: metav1.ObjectMeta{Name: testExternalName}},
			},
			want: want{
				err: nil,
				mg: &fake.LegacyManaged{ObjectMeta: metav1.ObjectMeta{
					Name:        testExternalName,
					Annotations: map[string]string{meta.AnnotationKeyExternalName: testExternalName},
				}},
			},
		},
		"UpdateNotNeeded": {
			args: args{
				ctx: context.Background(),
				mg: &fake.LegacyManaged{ObjectMeta: metav1.ObjectMeta{
					Name:        testExternalName,
					Annotations: map[string]string{meta.AnnotationKeyExternalName: "some-name"},
				}},
			},
			want: want{
				err: nil,
				mg: &fake.LegacyManaged{ObjectMeta: metav1.ObjectMeta{
					Name:        testExternalName,
					Annotations: map[string]string{meta.AnnotationKeyExternalName: "some-name"},
				}},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			api := NewNameAsExternalName(tc.client)

			err := api.Initialize(tc.args.ctx, tc.args.mg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("api.Initialize(...): -want error, +got error:\n%s", diff)
			}

			if diff := cmp.Diff(tc.want.mg, tc.args.mg, test.EquateConditions()); diff != "" {
				t.Errorf("api.Initialize(...) Managed: -want, +got:\n%s", diff)
			}
		})
	}
}

func TestAPISecretPublisher(t *testing.T) {
	errBoom := errors.New("boom")

	mg := &fake.LegacyManaged{
		ConnectionSecretWriterTo: fake.ConnectionSecretWriterTo{Ref: &xpv2.SecretReference{
			Namespace: "coolnamespace",
			Name:      "coolsecret",
		}},
	}

	cd := ConnectionDetails{"cool": {42}}

	type fields struct {
		secret resource.Applicator
		typer  runtime.ObjectTyper
	}

	type args struct {
		ctx context.Context
		mg  resource.LegacyManaged
		c   ConnectionDetails
	}

	type want struct {
		err       error
		published bool
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   want
	}{
		"ResourceDoesNotPublishSecret": {
			reason: "A managed resource with a nil GetWriteConnectionSecretToReference should not publish a secret",
			args: args{
				ctx: context.Background(),
				mg:  &fake.LegacyManaged{},
			},
		},
		"ApplyError": {
			reason: "An error applying the connection secret should be returned",
			fields: fields{
				secret: resource.ApplyFn(func(_ context.Context, _ client.Object, _ ...resource.ApplyOption) error { return errBoom }),
				typer:  fake.SchemeWith(&fake.LegacyManaged{}),
			},
			args: args{
				ctx: context.Background(),
				mg:  mg,
			},
			want: want{
				err: errors.Wrap(errBoom, errCreateOrUpdateSecret),
			},
		},
		"AlreadyPublished": {
			reason: "An up to date connection secret should result in no error and not being published",
			fields: fields{
				secret: resource.ApplyFn(func(ctx context.Context, o client.Object, ao ...resource.ApplyOption) error {
					want := resource.ConnectionSecretFor(mg, fake.GVK(mg))

					want.Data = cd
					for _, fn := range ao {
						if err := fn(ctx, o, want); err != nil {
							return err
						}
					}

					return nil
				}),
				typer: fake.SchemeWith(&fake.LegacyManaged{}),
			},
			args: args{
				ctx: context.Background(),
				mg:  mg,
				c:   cd,
			},
			want: want{
				published: false,
				err:       nil,
			},
		},
		"Success": {
			reason: "A successful application of the connection secret should result in no error",
			fields: fields{
				secret: resource.ApplyFn(func(_ context.Context, o client.Object, _ ...resource.ApplyOption) error {
					want := resource.ConnectionSecretFor(mg, fake.GVK(mg))

					want.Data = cd
					if diff := cmp.Diff(want, o); diff != "" {
						t.Errorf("-want, +got:\n%s", diff)
					}

					return nil
				}),
				typer: fake.SchemeWith(&fake.LegacyManaged{}),
			},
			args: args{
				ctx: context.Background(),
				mg:  mg,
				c:   cd,
			},
			want: want{
				published: true,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := &APISecretPublisher{tc.fields.secret, tc.fields.typer}

			got, gotErr := a.PublishConnection(tc.args.ctx, tc.args.mg, tc.args.c)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nPublish(...): -wantErr, +gotErr:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.published, got); diff != "" {
				t.Errorf("\n%s\nPublish(...): -wantPublished, +gotPublished:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestAPILocalSecretPublisher(t *testing.T) {
	errBoom := errors.New("boom")

	mg := &fake.ModernManaged{
		LocalConnectionSecretWriterTo: fake.LocalConnectionSecretWriterTo{Ref: &xpv2.LocalSecretReference{
			Name: "coolsecret",
		}},
	}

	cd := ConnectionDetails{"cool": {42}}

	type fields struct {
		secret resource.Applicator
		typer  runtime.ObjectTyper
	}

	type args struct {
		ctx context.Context
		mg  resource.ModernManaged
		c   ConnectionDetails
	}

	type want struct {
		err       error
		published bool
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   want
	}{
		"ResourceDoesNotPublishSecret": {
			reason: "A managed resource with a nil GetWriteConnectionSecretToReference should not publish a secret",
			args: args{
				ctx: context.Background(),
				mg:  &fake.ModernManaged{},
			},
		},
		"ApplyError": {
			reason: "An error applying the connection secret should be returned",
			fields: fields{
				secret: resource.ApplyFn(func(_ context.Context, _ client.Object, _ ...resource.ApplyOption) error { return errBoom }),
				typer:  fake.SchemeWith(&fake.ModernManaged{}),
			},
			args: args{
				ctx: context.Background(),
				mg:  mg,
			},
			want: want{
				err: errors.Wrap(errBoom, errCreateOrUpdateSecret),
			},
		},
		"AlreadyPublished": {
			reason: "An up to date connection secret should result in no error and not being published",
			fields: fields{
				secret: resource.ApplyFn(func(ctx context.Context, o client.Object, ao ...resource.ApplyOption) error {
					want := resource.LocalConnectionSecretFor(mg, fake.GVK(mg))

					want.Data = cd
					for _, fn := range ao {
						if err := fn(ctx, o, want); err != nil {
							return err
						}
					}

					return nil
				}),
				typer: fake.SchemeWith(&fake.ModernManaged{}),
			},
			args: args{
				ctx: context.Background(),
				mg:  mg,
				c:   cd,
			},
			want: want{
				published: false,
				err:       nil,
			},
		},
		"Success": {
			reason: "A successful application of the connection secret should result in no error",
			fields: fields{
				secret: resource.ApplyFn(func(_ context.Context, o client.Object, _ ...resource.ApplyOption) error {
					want := resource.LocalConnectionSecretFor(mg, fake.GVK(mg))

					want.Data = cd
					if diff := cmp.Diff(want, o); diff != "" {
						t.Errorf("-want, +got:\n%s", diff)
					}

					return nil
				}),
				typer: fake.SchemeWith(&fake.ModernManaged{}),
			},
			args: args{
				ctx: context.Background(),
				mg:  mg,
				c:   cd,
			},
			want: want{
				published: true,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := &APILocalSecretPublisher{tc.fields.secret, tc.fields.typer}

			got, gotErr := a.PublishConnection(tc.args.ctx, tc.args.mg, tc.args.c)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nPublish(...): -wantErr, +gotErr:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.published, got); diff != "" {
				t.Errorf("\n%s\nPublish(...): -wantPublished, +gotPublished:\n%s", tc.reason, diff)
			}
		})
	}
}

type mockSimpleReferencer struct {
	resource.Managed

	MockResolveReferences func(context.Context, client.Reader) error `json:"-"`
}

func (r *mockSimpleReferencer) ResolveReferences(ctx context.Context, c client.Reader) error {
	return r.MockResolveReferences(ctx, c)
}

func (r *mockSimpleReferencer) DeepCopyObject() runtime.Object {
	return &mockSimpleReferencer{Managed: r.Managed.DeepCopyObject().(resource.Managed)}
}

func (r *mockSimpleReferencer) Equal(s *mockSimpleReferencer) bool {
	return cmp.Equal(r.Managed, s.Managed)
}

func TestResolveReferences(t *testing.T) {
	errBoom := errors.New("boom")

	different := &fake.LegacyManaged{}

	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	cases := map[string]struct {
		reason string
		c      client.Client
		args   args
		want   error
	}{
		"NoReferencersFound": {
			reason: "Should return early without error when the managed resource has no references.",
			args: args{
				ctx: context.Background(),
				mg:  &fake.LegacyManaged{},
			},
			want: nil,
		},
		"ResolveReferencesError": {
			reason: "Should return errors encountered while resolving references.",
			c: &test.MockClient{
				MockUpdate: test.NewMockUpdateFn(nil),
			},
			args: args{
				ctx: context.Background(),
				mg: &mockSimpleReferencer{
					Managed: &fake.LegacyManaged{},
					MockResolveReferences: func(context.Context, client.Reader) error {
						return errBoom
					},
				},
			},
			want: errors.Wrap(errBoom, errResolveReferences),
		},
		"SuccessfulNoop": {
			reason: "Should return without error when resolution does not change the managed resource.",
			c: &test.MockClient{
				MockUpdate: test.NewMockUpdateFn(nil),
			},
			args: args{
				ctx: context.Background(),
				mg: &mockSimpleReferencer{
					Managed: &fake.LegacyManaged{},
					MockResolveReferences: func(context.Context, client.Reader) error {
						return nil
					},
				},
			},
			want: nil,
		},
		"SuccessfulUpdate": {
			reason: "Should return without error when a value is successfully resolved.",
			c: &test.MockClient{
				MockPatch: test.NewMockPatchFn(nil),
			},
			args: args{
				ctx: context.Background(),
				mg: &mockSimpleReferencer{
					Managed: different,
					MockResolveReferences: func(context.Context, client.Reader) error {
						different.SetName("I'm different!")
						return nil
					},
				},
			},
			want: nil,
		},
		"PatchError": {
			reason: "Should return an error when the managed resource cannot be updated.",
			c: &test.MockClient{
				MockPatch: test.NewMockPatchFn(errBoom),
			},
			args: args{
				ctx: context.Background(),
				mg: &mockSimpleReferencer{
					Managed: different,
					MockResolveReferences: func(context.Context, client.Reader) error {
						different.SetName("I'm different-er!")
						return nil
					},
				},
			},
			want: errors.Wrap(errBoom, errPatchManaged),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewAPISimpleReferenceResolver(tc.c)

			got := r.ResolveReferences(tc.args.ctx, tc.args.mg)
			if diff := cmp.Diff(tc.want, got, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nr.ResolveReferences(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestPrepareJSONMerge(t *testing.T) {
	type args struct {
		existing runtime.Object
		resolved runtime.Object
	}

	type want struct {
		patch string
		err   error
	}

	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"SuccessfulPatch": {
			reason: "Should successfully compute the JSON merge patch document.",
			args: args{
				existing: &fake.LegacyManaged{},
				resolved: &fake.LegacyManaged{
					ObjectMeta: metav1.ObjectMeta{
						Name: "resolved",
					},
				},
			},
			want: want{
				patch: `{"name":"resolved"}`,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			patch, err := prepareJSONMerge(tc.args.existing, tc.args.resolved)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nprepareJSONMerge(...): -wantErr, +gotErr:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.patch, string(patch)); diff != "" {
				t.Errorf("\n%s\nprepareJSONMerge(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestRetryingCriticalAnnotationUpdater(t *testing.T) {
	errBoom := errors.New("boom")

	type args struct {
		ctx context.Context
		o   client.Object
	}

	type want struct {
		err error
		o   client.Object
	}

	setLabels := func(obj client.Object) error {
		obj.SetLabels(map[string]string{"getcalled": "true"})
		return nil
	}
	objectReturnedByGet := &fake.LegacyManaged{}
	setLabels(objectReturnedByGet)

	cases := map[string]struct {
		reason string
		c      *test.MockClient
		args   args
		want   want
	}{
		"UpdateConflictGetError": {
			reason: "We should return any error we encounter getting the supplied object",
			c: &test.MockClient{
				MockGet: test.NewMockGetFn(errBoom, setLabels),
				MockUpdate: test.NewMockUpdateFn(kerrors.NewConflict(schema.GroupResource{
					Group:    "foo.com",
					Resource: "bars",
				}, "abc", errBoom)),
			},
			args: args{
				o: &fake.LegacyManaged{},
			},
			want: want{
				err: errors.Wrap(errBoom, errUpdateCriticalAnnotations),
				o:   objectReturnedByGet,
			},
		},
		"UpdateError": {
			reason: "We should return any error we encounter updating the supplied object",
			c: &test.MockClient{
				MockGet:    test.NewMockGetFn(nil, setLabels),
				MockUpdate: test.NewMockUpdateFn(errBoom),
			},
			args: args{
				o: &fake.LegacyManaged{},
			},
			want: want{
				err: errors.Wrap(errBoom, errUpdateCriticalAnnotations),
				o:   &fake.LegacyManaged{},
			},
		},
		"SuccessfulGetAfterAConflict": {
			reason: "A successful get after a conflict should not hide the conflict error and prevent retries",
			c: &test.MockClient{
				MockGet: test.NewMockGetFn(nil, setLabels),
				MockUpdate: test.NewMockUpdateFn(kerrors.NewConflict(schema.GroupResource{
					Group:    "foo.com",
					Resource: "bars",
				}, "abc", errBoom)),
			},
			args: args{
				o: &fake.LegacyManaged{},
			},
			want: want{
				err: errors.Wrap(kerrors.NewConflict(schema.GroupResource{
					Group:    "foo.com",
					Resource: "bars",
				}, "abc", errBoom), errUpdateCriticalAnnotations),
				o: objectReturnedByGet,
			},
		},
		"Success": {
			reason: "We should return without error if we successfully update our annotations",
			c: &test.MockClient{
				MockGet:    test.NewMockGetFn(nil, setLabels),
				MockUpdate: test.NewMockUpdateFn(errBoom),
			},
			args: args{
				o: &fake.LegacyManaged{},
			},
			want: want{
				err: errors.Wrap(errBoom, errUpdateCriticalAnnotations),
				o:   &fake.LegacyManaged{},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			u := NewRetryingCriticalAnnotationUpdater(tc.c)

			got := u.UpdateCriticalAnnotations(tc.args.ctx, tc.args.o)
			if diff := cmp.Diff(tc.want.err, got, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nu.UpdateCriticalAnnotations(...): -want, +got:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.o, tc.args.o); diff != "" {
				t.Errorf("\n%s\nu.UpdateCriticalAnnotations(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

// staticTypeConverterProvider returns the converter built from testOpenAPISpec,
// or err.
type staticTypeConverterProvider struct{ err error }

func (s staticTypeConverterProvider) TypeConverterFor(ctx context.Context, gvk schema.GroupVersionKind) (managedfields.TypeConverter, error) {
	if s.err != nil {
		return nil, s.err
	}

	return NewOpenAPITypeConverterProvider(fakeOpenAPI(testOpenAPISpec, nil)).TypeConverterFor(ctx, gvk)
}

// unstructuredReferencer is an unstructured managed resource that resolves
// references by calling resolve.
type unstructuredReferencer struct {
	*unstructured.Unstructured
	fake.Manageable
	xpv2.ConditionedStatus

	resolve func(u *unstructured.Unstructured)
}

func (r *unstructuredReferencer) ResolveReferences(_ context.Context, _ client.Reader) error {
	r.resolve(r.Unstructured)
	return nil
}

func (r *unstructuredReferencer) DeepCopyObject() runtime.Object {
	return &unstructuredReferencer{Unstructured: r.Unstructured.DeepCopy()}
}

func (r *unstructuredReferencer) Equal(s *unstructuredReferencer) bool {
	return cmp.Equal(r.Unstructured, s.Unstructured)
}

func thing(forProvider string, ownedFieldsV1 string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	if err := json.Unmarshal([]byte(`{"apiVersion":"example.org/v1","kind":"Thing","metadata":{"name":"t"},"spec":{"forProvider":`+forProvider+`}}`), &u.Object); err != nil {
		panic(err)
	}

	mf := []metav1.ManagedFieldsEntry{{Manager: "composition", Operation: metav1.ManagedFieldsOperationApply, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{}}`)}}}
	if ownedFieldsV1 != "" {
		mf = append(mf, metav1.ManagedFieldsEntry{Manager: fieldOwnerAPISimpleRefResolver, Operation: metav1.ManagedFieldsOperationApply, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(ownedFieldsV1)}})
	}

	u.SetManagedFields(mf)

	return u
}

// with returns u after applying fns to it.
func with(u *unstructured.Unstructured, fns ...func(u *unstructured.Unstructured)) *unstructured.Unstructured {
	for _, fn := range fns {
		fn(u)
	}

	return u
}

// objectToTypedErr returns the error converting u with testOpenAPISpec.
func objectToTypedErr(u *unstructured.Unstructured) error {
	tc, err := staticTypeConverterProvider{}.TypeConverterFor(context.Background(), testGVK)
	if err != nil {
		panic(err)
	}

	_, err = tc.ObjectToTyped(u, typed.AllowDuplicates)

	return err
}

// changedSchemaProvider returns a provider that has cached testOpenAPISpec,
// while the API server now serves testOpenAPISpecWithCID.
func changedSchemaProvider() *OpenAPITypeConverterProvider {
	c := fakeOpenAPI(testOpenAPISpec, nil)
	p := NewOpenAPITypeConverterProvider(c, WithSchemaTTL(time.Hour), WithMinSchemaRefreshInterval(0))

	if _, err := p.TypeConverterFor(context.Background(), testGVK); err != nil {
		panic(err)
	}

	c.serve(testGVPath, testOpenAPISpecWithCID, "2", nil)

	return p
}

func setField(v any, path ...string) func(u *unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		if err := unstructured.SetNestedField(u.Object, v, path...); err != nil {
			panic(err)
		}
	}
}

func TestResolveReferencesOwnedFields(t *testing.T) {
	errBoom := errors.New("boom")

	type want struct {
		apply string
		err   error
	}

	errConflict := kerrors.NewConflict(schema.GroupResource{Group: "example.org", Resource: "things"}, "t", errBoom)

	cases := map[string]struct {
		reason   string
		provider TypeConverterProvider
		reader   client.Reader
		patchErr error
		existing *unstructured.Unstructured
		resolve  func(u *unstructured.Unstructured)
		skipped  bool // no apply is sent, so mg should be restored to existing
		check    func(u *unstructured.Unstructured) error
		want     want
	}{
		"PreviouslyResolvedRefKept": {
			reason:   "A reference resolved on an earlier reconcile should stay in the apply document (#694).",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"aId":"a"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"aId":"a","bId":"b"}}}`},
		},
		"MapListOnlyOwnedSubfields": {
			reason:   "Only the owned sub-field and key of a map list item should be applied, not fields owned by others (crossplane-contrib/provider-upjet-aws#975).",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"vpcConfig":[{"index":"0","subnetIds":["s1"],"endpointPublicAccess":true}]}`,
				`{"f:spec":{"f:forProvider":{"f:vpcConfig":{"k:{\"index\":\"0\"}":{".":{},"f:index":{},"f:subnetIds":{".":{},"v:\"s1\"":{}}}}}}}`),
			resolve: setField("b", "spec", "forProvider", "bId"),
			want:    want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"bId":"b","vpcConfig":[{"index":"0","subnetIds":["s1"]}]}}}`},
		},
		"MapListResolvedInsideItem": {
			reason:   "A reference resolved inside a map list item should not apply sibling fields owned by others (crossplane-contrib/provider-upjet-aws#975).",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"aId":"a","vpcConfig":[{"index":"0","endpointPublicAccess":true}]}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve: func(u *unstructured.Unstructured) {
				l, _, _ := unstructured.NestedSlice(u.Object, "spec", "forProvider", "vpcConfig")
				l[0].(map[string]any)["subnetIds"] = []any{"s1"}
				setField(l, "spec", "forProvider", "vpcConfig")(u)
			},
			want: want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"aId":"a","vpcConfig":[{"index":"0","subnetIds":["s1"]}]}}}`},
		},
		"AtomicListWhole": {
			reason:   "An owned atomic list should be applied whole.",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"tags":["x","y"]}`, `{"f:spec":{"f:forProvider":{"f:tags":{}}}}`),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"bId":"b","tags":["x","y"]}}}`},
		},
		"ProviderErrorRetries": {
			reason:   "If the schema cannot be fetched, resolution should return an error so the reconcile retries.",
			provider: staticTypeConverterProvider{err: errBoom},
			existing: thing(`{"aId":"a"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{err: errors.Wrap(errBoom, errGetSchema)},
		},
		"NoOpenAPIPathRetries": {
			reason:   "If the GroupVersion has no OpenAPI path yet, e.g. a just-installed CRD, resolution should return an error so the reconcile retries.",
			provider: NewOpenAPITypeConverterProvider(openapitest.NewFakeClient()),
			existing: thing(`{"aId":"a"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{err: errors.Wrap(errors.Errorf(errFmtNoOpenAPIPath, testGV.String()), errGetSchema)},
		},
		"ConversionErrorErrors": {
			reason:   "If the object does not match its schema, resolution should return an error rather than apply only the diff.",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"aId":"a","cId":"c"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{err: errors.Wrap(objectToTypedErr(thing(`{"aId":"a","cId":"c"}`, "")), errObjectToTyped)},
		},
		"ConversionErrorRefreshesSchema": {
			reason:   "If the object does not match its cached schema, e.g. because its CRD gained a field, the schema should be refreshed and the apply built from the new one.",
			provider: changedSchemaProvider(),
			existing: thing(`{"aId":"a","cId":"c"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"aId":"a","bId":"b"}}}`},
		},
		"InitProviderRefKept": {
			reason:   "A reference resolved under spec.initProvider on an earlier reconcile should stay in the apply document.",
			provider: staticTypeConverterProvider{},
			existing: with(thing(`{}`, `{"f:spec":{"f:initProvider":{"f:aId":{}}}}`), setField("a", "spec", "initProvider", "aId")),
			resolve:  setField("b", "spec", "initProvider", "bId"),
			want:     want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"initProvider":{"aId":"a","bId":"b"}}}`},
		},
		"ResourceVersionSet": {
			reason:   "The apply document should carry the resourceVersion ownership was read at, so a stale read fails with a conflict instead of reverting another writer.",
			provider: staticTypeConverterProvider{},
			existing: with(thing(`{"aId":"a"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`), func(u *unstructured.Unstructured) { u.SetResourceVersion("3") }),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","metadata":{"resourceVersion":"3"},"spec":{"forProvider":{"aId":"a","bId":"b"}}}`},
		},
		"ConflictKept": {
			reason:   "A conflict from the apply should stay recognisable as one, so the reconciler requeues.",
			provider: staticTypeConverterProvider{},
			patchErr: errConflict,
			existing: with(thing(`{"aId":"a"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`), func(u *unstructured.Unstructured) { u.SetResourceVersion("3") }),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want: want{
				apply: `{"apiVersion":"example.org/v1","kind":"Thing","metadata":{"resourceVersion":"3"},"spec":{"forProvider":{"aId":"a","bId":"b"}}}`,
				err:   errors.Wrap(errConflict, errPatchManaged),
			},
		},
		"StrippedManagedFieldsReadsAPI": {
			reason:   "If the cached object has no managed fields, ownership and resourceVersion should be read with the API reader, and values taken from the resolved object.",
			provider: staticTypeConverterProvider{},
			reader: &test.MockClient{MockGet: test.NewMockGetFn(nil, func(o client.Object) error {
				o.SetResourceVersion("7")
				o.SetManagedFields(thing(`{}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`).GetManagedFields())
				return nil
			})},
			existing: with(thing(`{"aId":"a"}`, ""), func(u *unstructured.Unstructured) { u.SetManagedFields(nil); u.SetResourceVersion("5") }),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","metadata":{"resourceVersion":"5"},"spec":{"forProvider":{"aId":"a","bId":"b"}}}`},
		},
		"StrippedManagedFieldsStaleCacheConflicts": {
			reason:   "If the cached object without managed fields is stale, the apply should carry the cached resourceVersion so it fails with a conflict rather than force cached values over newer ones.",
			provider: staticTypeConverterProvider{},
			patchErr: errConflict,
			reader: &test.MockClient{MockGet: test.NewMockGetFn(nil, func(o client.Object) error {
				o.SetResourceVersion("7")
				o.SetManagedFields(thing(`{}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`).GetManagedFields())
				return nil
			})},
			existing: with(thing(`{"aId":"a"}`, ""), func(u *unstructured.Unstructured) { u.SetManagedFields(nil); u.SetResourceVersion("5") }),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want: want{
				apply: `{"apiVersion":"example.org/v1","kind":"Thing","metadata":{"resourceVersion":"5"},"spec":{"forProvider":{"aId":"a","bId":"b"}}}`,
				err:   errors.Wrap(errConflict, errPatchManaged),
			},
		},
		"UnchangedNoOverlapSkipped": {
			reason:   "If resolution changed nothing and the resolver shares no field with another manager, no apply should be sent and the API reader not called.",
			provider: staticTypeConverterProvider{},
			reader:   &test.MockClient{MockGet: test.NewMockGetFn(errBoom)},
			existing: thing(`{"aId":"a"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  func(*unstructured.Unstructured) {},
			want:     want{},
		},
		"UnchangedStrippedManagedFieldsSkipped": {
			reason:   "If resolution changed nothing and the cached object has no managed fields, no apply should be sent and the API reader not called.",
			provider: staticTypeConverterProvider{},
			reader:   &test.MockClient{MockGet: test.NewMockGetFn(errBoom)},
			existing: with(thing(`{"aId":"a"}`, ""), func(u *unstructured.Unstructured) { u.SetManagedFields(nil) }),
			resolve:  func(*unstructured.Unstructured) {},
			want:     want{},
		},
		"UnchangedOverlapReleased": {
			reason:   "If resolution changed nothing but the resolver co-owns a field with another manager, the apply should be sent to release it.",
			provider: staticTypeConverterProvider{},
			existing: with(thing(`{"aId":"a","bId":"b"}`, `{"f:spec":{"f:forProvider":{"f:aId":{},"f:bId":{}}}}`), func(u *unstructured.Unstructured) {
				u.SetManagedFields(append(u.GetManagedFields(), metav1.ManagedFieldsEntry{Manager: "composition", Operation: metav1.ManagedFieldsOperationApply, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:forProvider":{"f:aId":{}}}}`)}}))
			}),
			resolve: func(*unstructured.Unstructured) {},
			want:    want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"bId":"b"}}}`},
		},
		"StrippedManagedFieldsReadError": {
			reason:   "If the object can't be read with the API reader, resolution should return an error.",
			provider: staticTypeConverterProvider{},
			reader:   &test.MockClient{MockGet: test.NewMockGetFn(errBoom)},
			existing: with(thing(`{"aId":"a"}`, ""), func(u *unstructured.Unstructured) { u.SetManagedFields(nil) }),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{err: errors.Wrap(errBoom, errGetManagedFields)},
		},
		"StrippedManagedFieldsNoReaderErrors": {
			reason:   "If the object has no managed fields and there is no API reader, resolution should return an error rather than treat the resolver as owning nothing (#694).",
			provider: staticTypeConverterProvider{},
			existing: with(thing(`{"aId":"a"}`, ""), func(u *unstructured.Unstructured) { u.SetManagedFields(nil) }),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{err: errors.New(errNoManagedFields)},
		},
		"NoOpSkipped": {
			reason:   "If resolution only cleared a field the resolver doesn't own, the apply would change nothing and should not be sent.",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"aId":"a","bId":"stale"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  removeField("spec", "forProvider", "bId"),
			want:     want{},
			skipped:  true,
		},
		"SetListReorderSkipped": {
			reason:   "If resolution only reordered a set list another manager wrote, the apply would change nothing and should not be sent.",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"aId":"a","ids":["c1","c2"]}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  setField([]any{"c2", "c1"}, "spec", "forProvider", "ids"),
			want:     want{},
			skipped:  true,
		},
		"NoOpRestoresClearedField": {
			reason:   "If the apply is skipped, a later read of the managed resource should see the field resolution cleared, as the API server still has it.",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"aId":"a","bId":"stale"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  removeField("spec", "forProvider", "bId"),
			want:     want{},
			skipped:  true,
			check: func(u *unstructured.Unstructured) error {
				if v, _, _ := unstructured.NestedString(u.Object, "spec", "forProvider", "bId"); v != "stale" {
					return errors.Errorf("spec.forProvider.bId: want stale, got %q", v)
				}
				return nil
			},
		},
		"CoOwnedReleased": {
			reason:   "A field the resolver owns along with another manager should be released, so that manager can remove it later.",
			provider: staticTypeConverterProvider{},
			existing: with(thing(`{"aId":"a"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`), func(u *unstructured.Unstructured) {
				u.SetManagedFields(append(u.GetManagedFields(), metav1.ManagedFieldsEntry{Manager: "composition", Operation: metav1.ManagedFieldsOperationApply, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:forProvider":{"f:aId":{}}}}`)}}))
			}),
			resolve: setField("b", "spec", "forProvider", "bId"),
			want:    want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"bId":"b"}}}`},
		},
		"NoProviderDiffOnly": {
			reason:   "Without a provider only the diff should be applied, as before.",
			existing: thing(`{"aId":"a"}`, `{"f:spec":{"f:forProvider":{"f:aId":{}}}}`),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"bId":"b"}}}`},
		},
		"NoManagedFieldsEntryChangedOnly": {
			reason:   "If the resolver owns no fields yet, only the fields resolution changed should be applied.",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"aId":"a"}`, ""),
			resolve:  setField("b", "spec", "forProvider", "bId"),
			want:     want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"bId":"b"}}}`},
		},
		"ChangedOwnedValueWins": {
			reason:   "A new value for a previously owned field should be applied.",
			provider: staticTypeConverterProvider{},
			existing: thing(`{"aId":"a","bId":"b"}`, `{"f:spec":{"f:forProvider":{"f:aId":{},"f:bId":{}}}}`),
			resolve:  setField("a2", "spec", "forProvider", "aId"),
			want:     want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"aId":"a2","bId":"b"}}}`},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var got []byte

			c := &test.MockClient{MockPatch: func(_ context.Context, _ client.Object, p client.Patch, _ ...client.PatchOption) error {
				got, _ = p.Data(nil)
				return tc.patchErr
			}}

			var o []APISimpleReferenceResolverOption
			if tc.provider != nil {
				o = append(o, WithTypeConverterProvider(tc.provider))
			}

			if tc.reader != nil {
				o = append(o, WithAPIReader(tc.reader))
			}

			existing := tc.existing.DeepCopy()
			mg := &unstructuredReferencer{Unstructured: tc.existing, resolve: tc.resolve}

			err := NewAPISimpleReferenceResolver(c, o...).ResolveReferences(context.Background(), mg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nResolveReferences(...): -want error, +got error:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.apply, string(got)); diff != "" {
				t.Errorf("\n%s\nResolveReferences(...): -want apply, +got apply:\n%s", tc.reason, diff)
			}

			if tc.patchErr != nil && !kerrors.IsConflict(err) {
				t.Errorf("\n%s\nResolveReferences(...): want a conflict error, got %v", tc.reason, err)
			}

			if tc.check != nil {
				if err := tc.check(mg.Unstructured); err != nil {
					t.Errorf("\n%s\nResolveReferences(...): %v", tc.reason, err)
				}
			}

			if !tc.skipped {
				tc.resolve(existing)
			}

			if diff := cmp.Diff(existing, mg.Unstructured); diff != "" {
				t.Errorf("\n%s\nResolveReferences(...): managed resource mutated: -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

// A reconcileStep is one reconcile in an SSA simulation: another manager
// applies or updates, then the resolver resolves and applies.
type reconcileStep struct {
	compose string // forProvider applied by "composition"; empty to skip
	legacy  string // forProvider applied by the resolver as an older, diff-only resolver did; empty to skip
	update  string // forProvider written with an Update by "kubectl"; empty to skip
	resolve func(u *unstructured.Unstructured)
}

func removeField(path ...string) func(u *unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) { unstructured.RemoveNestedField(u.Object, path...) }
}

func steps(fns ...func(u *unstructured.Unstructured)) func(u *unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		for _, fn := range fns {
			fn(u)
		}
	}
}

// setIDs sets spec.forProvider.ids to the live values not in drop, plus add.
func setIDs(add, drop []string) func(u *unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		cur, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "forProvider", "ids")
		out := []any{}
		for _, v := range cur {
			if !slices.Contains(drop, v) && !slices.Contains(add, v) {
				out = append(out, v)
			}
		}
		for _, v := range add {
			out = append(out, v)
		}
		if len(out) == 0 {
			unstructured.RemoveNestedField(u.Object, "spec", "forProvider", "ids")
			return
		}
		setField(out, "spec", "forProvider", "ids")(u)
	}
}

func setSubnets(v []any) func(u *unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		l, _, _ := unstructured.NestedSlice(u.Object, "spec", "forProvider", "vpcConfig")
		if v == nil {
			delete(l[0].(map[string]any), "subnetIds")
		} else {
			l[0].(map[string]any)["subnetIds"] = v
		}
		setField(l, "spec", "forProvider", "vpcConfig")(u)
	}
}

func thingDoc(forProvider string) *unstructured.Unstructured {
	u := thing(forProvider, "")
	u.SetManagedFields(nil)

	return u
}

func TestResolveReferencesServerSideApply(t *testing.T) {
	gvk := testGV.WithKind("Thing")

	type want struct {
		forProvider string
		owned       string
	}

	cases := map[string]struct {
		reason string
		steps  []reconcileStep
		want   want
	}{
		"KeepsEarlierRefs": {
			reason: "A reference resolved earlier should survive resolving another (#694).",
			steps: []reconcileStep{
				{compose: `{}`, resolve: setField("a", "spec", "forProvider", "aId")},
				{resolve: setField("b", "spec", "forProvider", "bId")},
			},
			want: want{forProvider: `{"aId":"a","bId":"b"}`, owned: ".spec.forProvider.aId\n.spec.forProvider.bId"},
		},
		"OwnedFieldRemovedAlone": {
			reason: "Clearing the resolver's only owned field should remove it without the resolver claiming its parent.",
			steps: []reconcileStep{
				{compose: `{}`, resolve: setField("a", "spec", "forProvider", "aId")},
				{resolve: removeField("spec", "forProvider", "aId")},
			},
			want: want{forProvider: `{}`, owned: ""},
		},
		"OwnedFieldRemovedWithOtherChange": {
			reason: "Clearing an owned field alongside another change should remove it.",
			steps: []reconcileStep{
				{compose: `{}`, resolve: steps(setField("a", "spec", "forProvider", "aId"), setField("b", "spec", "forProvider", "bId"))},
				{resolve: steps(setField("a2", "spec", "forProvider", "aId"), removeField("spec", "forProvider", "bId"))},
			},
			want: want{forProvider: `{"aId":"a2"}`, owned: ".spec.forProvider.aId"},
		},
		"NestedOwnedRemovedSiblingOther": {
			reason: "Clearing a nested owned field whose sibling another manager owns should not claim the parent.",
			steps: []reconcileStep{
				{compose: `{"nested":{"y":"c"}}`, resolve: steps(setField("a", "spec", "forProvider", "aId"), setField("r", "spec", "forProvider", "nested", "x"))},
				{compose: `{"nested":{"y":"c"}}`, resolve: steps(setField("a2", "spec", "forProvider", "aId"), removeField("spec", "forProvider", "nested", "x"))},
				{compose: `{}`, resolve: setField("a2", "spec", "forProvider", "aId")},
			},
			want: want{forProvider: `{"aId":"a2"}`, owned: ".spec.forProvider.aId"},
		},
		"SetListSharedAdd": {
			reason: "Adding to a set list shared with another manager should own only the added value.",
			steps: []reconcileStep{
				{compose: `{"ids":["c1"]}`, resolve: setIDs([]string{"r1"}, nil)},
				{compose: `{"ids":["c1","c2"]}`, resolve: setIDs([]string{"r1"}, nil)},
			},
			want: want{forProvider: `{"ids":["c1","r1","c2"]}`, owned: `.spec.forProvider.ids[="r1"]`},
		},
		"SetListSharedRemove": {
			reason: "Removing from a set list shared with another manager should not claim the list.",
			steps: []reconcileStep{
				{compose: `{"ids":["c1"]}`, resolve: setIDs([]string{"r1"}, nil)},
				{compose: `{"ids":["c1"]}`, resolve: setIDs(nil, []string{"r1"})},
				{compose: `{}`, resolve: setIDs(nil, nil)},
			},
			want: want{forProvider: `{}`, owned: ""},
		},
		"MapItemOnlyOwnedSubfieldRemoved": {
			reason: "Clearing the resolver's only sub-field of a map list item should release the item.",
			steps: []reconcileStep{
				{compose: `{"vpcConfig":[{"index":"0","endpointPublicAccess":true}]}`, resolve: setSubnets([]any{"s1"})},
				{compose: `{"vpcConfig":[{"index":"0","endpointPublicAccess":true}]}`, resolve: setSubnets(nil)},
				{compose: `{}`, resolve: func(*unstructured.Unstructured) {}},
			},
			want: want{forProvider: `{}`, owned: ""},
		},
		"MapItemResolvedInside": {
			reason: "Resolving inside a map list item should own only that sub-field (crossplane-contrib/provider-upjet-aws#975).",
			steps: []reconcileStep{
				{compose: `{"vpcConfig":[{"index":"0","endpointPublicAccess":true}]}`, resolve: setSubnets([]any{"s1"})},
				{compose: `{"vpcConfig":[{"index":"0"}]}`, resolve: setSubnets([]any{"s1"})},
			},
			want: want{forProvider: `{"vpcConfig":[{"index":"0","subnetIds":["s1"]}]}`, owned: `.spec.forProvider.vpcConfig[index="0"].index` + "\n" + `.spec.forProvider.vpcConfig[index="0"].subnetIds[="s1"]`},
		},
		"UnownedFieldRemovedLeftInPlace": {
			reason: "Clearing a field another manager wrote with an Update should leave it in place, not apply null: an API server rejects null for a non-nullable field.",
			steps: []reconcileStep{
				{compose: `{}`, resolve: setField("b", "spec", "forProvider", "bId")},
				{update: `{"aId":"stale","bId":"b"}`, resolve: steps(setField("b", "spec", "forProvider", "bId"), removeField("spec", "forProvider", "aId"))},
			},
			want: want{forProvider: `{"aId":"stale","bId":"b"}`, owned: ".spec.forProvider.bId"},
		},
		"LegacyOverClaimReleased": {
			reason: "A field an older resolver claimed alongside the composition should be released on the next apply, so the composition can then remove it.",
			steps: []reconcileStep{
				{compose: `{"aId":"c"}`, legacy: `{"aId":"c","bId":"b"}`, resolve: func(*unstructured.Unstructured) {}},
				{compose: `{"aId":"c"}`, resolve: setField("r", "spec", "forProvider", "nested", "x")},
				{compose: `{}`, resolve: func(*unstructured.Unstructured) {}},
			},
			want: want{forProvider: `{"bId":"b","nested":{"x":"r"}}`, owned: ".spec.forProvider.bId\n.spec.forProvider.nested.x"},
		},
		"LegacyOverClaimReleasedWithoutChange": {
			reason: "A field an older resolver claimed alongside the composition should be released even if no reference changes, so the composition can remove it.",
			steps: []reconcileStep{
				{compose: `{"aId":"c"}`, legacy: `{"aId":"c","bId":"b"}`, resolve: func(*unstructured.Unstructured) {}},
				{compose: `{}`, resolve: func(*unstructured.Unstructured) {}},
			},
			want: want{forProvider: `{"bId":"b"}`, owned: ".spec.forProvider.bId"},
		},
		"InitProviderKeepsEarlierRefs": {
			reason: "A reference resolved under spec.initProvider should survive resolving another.",
			steps: []reconcileStep{
				{compose: `{}`, resolve: setField("a", "spec", "initProvider", "aId")},
				{resolve: setField("b", "spec", "initProvider", "bId")},
			},
			want: want{forProvider: `{}`, owned: ".spec.initProvider.aId\n.spec.initProvider.bId"},
		},
		"KeyOnlyItemCoOwnedKeyReleased": {
			reason: "A map list item the resolver owns only through a key another manager also owns should be released, and kept by that manager.",
			steps: []reconcileStep{
				{compose: `{"sgs":[{"id":"sg-1","name":"n"}]}`, legacy: `{"sgs":[{"id":"sg-1"}]}`, resolve: func(*unstructured.Unstructured) {}},
				{compose: `{"sgs":[{"id":"sg-1","name":"n"}]}`, resolve: setField("b", "spec", "forProvider", "bId")},
			},
			want: want{forProvider: `{"bId":"b","sgs":[{"id":"sg-1","name":"n"}]}`, owned: ".spec.forProvider.bId"},
		},
		"KeyOnlyItemKept": {
			reason: "A map list item the resolver owns only through its key should be kept when resolution changes something else.",
			steps: []reconcileStep{
				{compose: `{"aId":"c"}`, resolve: setField([]any{map[string]any{"id": "sg-1"}}, "spec", "forProvider", "sgs")},
				{compose: `{"aId":"c"}`, resolve: setField("b", "spec", "forProvider", "bId")},
				{compose: `{"aId":"c"}`, resolve: setField("b2", "spec", "forProvider", "bId")},
			},
			want: want{forProvider: `{"aId":"c","bId":"b2","sgs":[{"id":"sg-1"}]}`, owned: ".spec.forProvider.bId\n" + `.spec.forProvider.sgs[id="sg-1"].id`},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tconv, err := staticTypeConverterProvider{}.TypeConverterFor(context.Background(), gvk)
			if err != nil {
				t.Fatal(err)
			}

			fm := managedfieldstest.NewTestFieldManager(tconv, gvk)

			c := &test.MockClient{MockPatch: func(_ context.Context, _ client.Object, p client.Patch, _ ...client.PatchOption) error {
				b, _ := p.Data(nil)
				u := &unstructured.Unstructured{}
				if err := json.Unmarshal(b, &u.Object); err != nil {
					return err
				}
				u.SetName("t")
				return fm.Apply(u, fieldOwnerAPISimpleRefResolver, true)
			}}
			r := NewAPISimpleReferenceResolver(c, WithTypeConverterProvider(staticTypeConverterProvider{}))

			for i, s := range tc.steps {
				if s.compose != "" {
					if err := fm.Apply(thingDoc(s.compose), "composition", true); err != nil {
						t.Fatalf("step %d: composition apply: %v", i, err)
					}
				}

				if s.legacy != "" {
					if err := fm.Apply(thingDoc(s.legacy), fieldOwnerAPISimpleRefResolver, true); err != nil {
						t.Fatalf("step %d: legacy resolver apply: %v", i, err)
					}
				}

				if s.update != "" {
					u := fm.Live().(*unstructured.Unstructured).DeepCopy()
					fp := map[string]any{}
					_ = json.Unmarshal([]byte(s.update), &fp)
					_ = unstructured.SetNestedMap(u.Object, fp, "spec", "forProvider")
					if err := fm.Update(u, "kubectl"); err != nil {
						t.Fatalf("step %d: update: %v", i, err)
					}
				}

				mg := &unstructuredReferencer{Unstructured: fm.Live().(*unstructured.Unstructured).DeepCopy(), resolve: s.resolve}
				if err := r.ResolveReferences(context.Background(), mg); err != nil {
					t.Fatalf("step %d: ResolveReferences: %v", i, err)
				}
			}

			live := fm.Live().(*unstructured.Unstructured)
			fp, _, _ := unstructured.NestedMap(live.Object, "spec", "forProvider")
			if fp == nil {
				fp = map[string]any{}
			}
			gotFP, _ := json.Marshal(fp)

			if diff := cmp.Diff(tc.want.forProvider, string(gotFP)); diff != "" {
				t.Errorf("\n%s\nlive spec.forProvider: -want, +got:\n%s", tc.reason, diff)
			}

			owned := ""
			for _, e := range live.GetManagedFields() {
				if e.Manager == fieldOwnerAPISimpleRefResolver {
					s := &fieldpath.Set{}
					if err := s.FromJSON(e.FieldsV1.GetRawReader()); err != nil {
						t.Fatal(err)
					}
					owned = s.Leaves().String()
				}
			}

			if diff := cmp.Diff(tc.want.owned, owned); diff != "" {
				t.Errorf("\n%s\nresolver owned leaves: -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

// typedThing is a typed managed resource matching testOpenAPISpec. The
// resource/fake types serialize fields (e.g. Policy) the schema lacks.
type typedThing struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	fake.Manageable        `json:"-"`
	xpv2.ConditionedStatus `json:"-"`

	Spec struct {
		ForProvider struct {
			AID string `json:"aId,omitempty"` //nolint:tagliatelle // Matches testOpenAPISpec.
			BID string `json:"bId,omitempty"` //nolint:tagliatelle // Matches testOpenAPISpec.
		} `json:"forProvider"`
	} `json:"spec"`
}

func (t *typedThing) DeepCopyObject() runtime.Object {
	c := *t
	c.ObjectMeta = *t.ObjectMeta.DeepCopy()

	return &c
}

func (t *typedThing) ResolveReferences(_ context.Context, _ client.Reader) error {
	t.Spec.ForProvider.BID = "b"
	return nil
}

func TestResolveReferencesTypedEmptyGVK(t *testing.T) {
	errBoom := errors.New("boom")

	type args struct {
		gvkErr error
	}

	type want struct {
		apply string
		err   error
	}

	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"TypedApply": {
			reason: "A typed resource with an empty GVK should get the typed apply.",
			want:   want{apply: `{"apiVersion":"example.org/v1","kind":"Thing","spec":{"forProvider":{"aId":"a","bId":"b"}}}`},
		},
		"GVKLookupErrorErrors": {
			reason: "If the GVK of a typed resource cannot be looked up, resolution should return an error rather than apply only the diff.",
			args:   args{gvkErr: errBoom},
			want:   want{err: errors.Wrap(errBoom, errGetGVK)},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			mg := &typedThing{}
			mg.SetName("t")
			mg.Spec.ForProvider.AID = "a"
			mg.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: fieldOwnerAPISimpleRefResolver, Operation: metav1.ManagedFieldsOperationApply, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:forProvider":{"f:aId":{}}}}`)}}})

			var got []byte

			c := &test.MockClient{
				MockGroupVersionKindFor: test.NewMockGroupVersionKindForFn(tc.args.gvkErr, testGV.WithKind("Thing")),
				MockPatch: func(_ context.Context, _ client.Object, p client.Patch, _ ...client.PatchOption) error {
					got, _ = p.Data(nil)
					return nil
				},
			}

			err := NewAPISimpleReferenceResolver(c, WithTypeConverterProvider(staticTypeConverterProvider{})).ResolveReferences(context.Background(), mg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nResolveReferences(...): -want error, +got error:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.apply, string(got)); diff != "" {
				t.Errorf("\n%s\nResolveReferences(...): -want apply, +got apply:\n%s", tc.reason, diff)
			}

			if !mg.GroupVersionKind().Empty() {
				t.Errorf("\n%s\nResolveReferences(...): mutated the managed resource's GVK to %s", tc.reason, mg.GroupVersionKind())
			}
		})
	}
}

func TestRestoreTyped(t *testing.T) {
	from := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", ResourceVersion: "3"}, Data: map[string]string{"a": "1"}}
	mg := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Labels: map[string]string{"added": "true"}}, Data: map[string]string{"b": "2"}}

	if err := restore(mg, from); err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff(from, mg); diff != "" {
		t.Errorf("restore(...): -want, +got:\n%s", diff)
	}
}
