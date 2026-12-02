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

	jsonpatch "github.com/evanphx/json-patch"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/typed"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
)

const (
	// fieldOwnerAPISimpleRefResolver owns the reference fields
	// the managed reconciler resolves.
	fieldOwnerAPISimpleRefResolver = "managed.crossplane.io/api-simple-reference-resolver"
)

// Error strings.
const (
	errCreateOrUpdateSecret      = "cannot create or update connection secret"
	errUpdateManaged             = "cannot update managed resource"
	errPatchManaged              = "cannot patch the managed resource via server-side apply"
	errMarshalExisting           = "cannot marshal the existing object into JSON"
	errMarshalResolved           = "cannot marshal the object with the resolved references into JSON"
	errPreparePatch              = "cannot prepare the JSON merge patch for the resolved object"
	errUpdateManagedStatus       = "cannot update managed resource status"
	errResolveReferences         = "cannot resolve references"
	errUpdateCriticalAnnotations = "cannot update critical annotations"
	errGetSchema                 = "cannot get the OpenAPI schema of the managed resource needed to resolve references; this is expected briefly after its CRD is installed and will be retried"
	errObjectToTyped             = "cannot convert the existing object to a typed value"
	errResolvedToTyped           = "cannot convert the resolved object to a typed value"
	errGetGVK                    = "cannot get the GroupVersionKind of the managed resource"
	errParseManagedFields        = "cannot parse the managed fields of the reference resolver"
	errApplyNotObject            = "the reference resolution apply document is not a JSON object"
	errMarshalApply              = "cannot marshal the reference resolution apply document into JSON"
	errCompareTyped              = "cannot compare the existing and resolved objects"
	errNotObject                 = "managed resource is not a Kubernetes object"
)

// NameAsExternalName writes the name of the managed resource to
// the external name annotation field in order to be used as name of
// the external resource in provider.
type NameAsExternalName struct{ client client.Client }

// NewNameAsExternalName returns a new NameAsExternalName.
func NewNameAsExternalName(c client.Client) *NameAsExternalName {
	return &NameAsExternalName{client: c}
}

// Initialize the given managed resource.
func (a *NameAsExternalName) Initialize(ctx context.Context, mg resource.Managed) error {
	if meta.GetExternalName(mg) != "" {
		return nil
	}

	meta.SetExternalName(mg, mg.GetName())

	return errors.Wrap(a.client.Update(ctx, mg), errUpdateManaged)
}

// An APISecretPublisher publishes ConnectionDetails by submitting a Secret to a
// Kubernetes API server.
type APISecretPublisher struct {
	secret resource.Applicator
	typer  runtime.ObjectTyper
}

// NewAPISecretPublisher returns a new APISecretPublisher.
func NewAPISecretPublisher(c client.Client, ot runtime.ObjectTyper) *APISecretPublisher {
	// NOTE(negz): We transparently inject an APIPatchingApplicator in order to maintain
	// backward compatibility with the original API of this function.
	return &APISecretPublisher{
		secret: resource.NewApplicatorWithRetry(resource.NewAPIPatchingApplicator(c),
			resource.IsAPIErrorWrapped, nil),
		typer: ot,
	}
}

// PublishConnection publishes the supplied ConnectionDetails to a Secret in the
// same namespace as the supplied Managed resource. It is a no-op if the secret
// already exists with the supplied ConnectionDetails.
func (a *APISecretPublisher) PublishConnection(ctx context.Context, o resource.ConnectionSecretOwner, c ConnectionDetails) (bool, error) {
	// This resource does not want to expose a connection secret.
	if o.GetWriteConnectionSecretToReference() == nil {
		return false, nil
	}

	s := resource.ConnectionSecretFor(o, resource.MustGetKind(o, a.typer))
	s.Data = c

	err := a.secret.Apply(ctx, s,
		resource.ConnectionSecretMustBeControllableBy(o.GetUID()),
		resource.AllowUpdateIf(func(current, desired runtime.Object) bool {
			// We consider the update to be a no-op and don't allow it if the
			// current and existing secret data are identical.
			//nolint:forcetypeassert // Will always be a secret.
			return !cmp.Equal(current.(*corev1.Secret).Data, desired.(*corev1.Secret).Data, cmpopts.EquateEmpty())
		}),
	)
	if resource.IsNotAllowed(err) {
		// The update was not allowed because it was a no-op.
		return false, nil
	}

	if err != nil {
		return false, errors.Wrap(err, errCreateOrUpdateSecret)
	}

	return true, nil
}

// UnpublishConnection is no-op since PublishConnection only creates resources
// that will be garbage collected by Kubernetes when the managed resource is
// deleted.
func (a *APISecretPublisher) UnpublishConnection(_ context.Context, _ resource.ConnectionSecretOwner, _ ConnectionDetails) error {
	return nil
}

// An APILocalSecretPublisher publishes ConnectionDetails by submitting a Secret to a
// Kubernetes API server.
type APILocalSecretPublisher struct {
	secret resource.Applicator
	typer  runtime.ObjectTyper
}

// NewAPILocalSecretPublisher returns a new APILocalSecretPublisher.
func NewAPILocalSecretPublisher(c client.Client, ot runtime.ObjectTyper) *APILocalSecretPublisher {
	// NOTE(negz): We transparently inject an APIPatchingApplicator in order to maintain
	// backward compatibility with the original API of this function.
	return &APILocalSecretPublisher{
		secret: resource.NewApplicatorWithRetry(resource.NewAPIPatchingApplicator(c),
			resource.IsAPIErrorWrapped, nil),
		typer: ot,
	}
}

// PublishConnection publishes the supplied ConnectionDetails to a Secret in the
// same namespace as the supplied Managed resource. It is a no-op if the secret
// already exists with the supplied ConnectionDetails.
func (a *APILocalSecretPublisher) PublishConnection(ctx context.Context, o resource.LocalConnectionSecretOwner, c ConnectionDetails) (bool, error) {
	// This resource does not want to expose a connection secret.
	if o.GetWriteConnectionSecretToReference() == nil {
		return false, nil
	}

	s := resource.LocalConnectionSecretFor(o, resource.MustGetKind(o, a.typer))
	s.Data = c

	err := a.secret.Apply(ctx, s,
		resource.ConnectionSecretMustBeControllableBy(o.GetUID()),
		resource.AllowUpdateIf(func(current, desired runtime.Object) bool {
			// We consider the update to be a no-op and don't allow it if the
			// current and existing secret data are identical.
			//nolint:forcetypeassert // Will always be a secret.
			// NOTE(erhancagirici): cmp package is not recommended for production use
			return !cmp.Equal(current.(*corev1.Secret).Data, desired.(*corev1.Secret).Data, cmpopts.EquateEmpty())
		}),
	)
	if resource.IsNotAllowed(err) {
		// The update was not allowed because it was a no-op.
		return false, nil
	}

	if err != nil {
		return false, errors.Wrap(err, errCreateOrUpdateSecret)
	}

	return true, nil
}

// UnpublishConnection is no-op since PublishConnection only creates resources
// that will be garbage collected by Kubernetes when the managed resource is
// deleted.
func (a *APILocalSecretPublisher) UnpublishConnection(_ context.Context, _ resource.LocalConnectionSecretOwner, _ ConnectionDetails) error {
	return nil
}

// An APISimpleReferenceResolver resolves references from one managed resource
// to others by calling the referencing resource's ResolveReferences method, if
// any.
type APISimpleReferenceResolver struct {
	client client.Client
	types  TypeConverterProvider
	log    logging.Logger
}

// A TypeConverterProvider returns the structured-merge-diff type converter for
// the supplied GroupVersionKind. It returns an error if it has no schema for
// the kind.
type TypeConverterProvider interface {
	TypeConverterFor(ctx context.Context, gvk schema.GroupVersionKind) (managedfields.TypeConverter, error)
}

// An APISimpleReferenceResolverOption configures an
// APISimpleReferenceResolver.
type APISimpleReferenceResolverOption func(*APISimpleReferenceResolver)

// WithTypeConverterProvider specifies how the resolver gets the schema of a
// managed resource. With a provider the resolver re-applies the fields it
// already owns along with newly resolved ones, so server-side apply does not
// drop references resolved on earlier reconciles. Without one the resolver
// applies only the fields that changed during resolution.
func WithTypeConverterProvider(p TypeConverterProvider) APISimpleReferenceResolverOption {
	return func(a *APISimpleReferenceResolver) {
		a.types = p
	}
}

// WithResolverLogger specifies how the resolver should log messages.
func WithResolverLogger(l logging.Logger) APISimpleReferenceResolverOption {
	return func(a *APISimpleReferenceResolver) {
		a.log = l
	}
}

// NewAPISimpleReferenceResolver returns a ReferenceResolver that resolves
// references from one managed resource to others by calling the referencing
// resource's ResolveReferences method, if any.
func NewAPISimpleReferenceResolver(c client.Client, o ...APISimpleReferenceResolverOption) *APISimpleReferenceResolver {
	a := &APISimpleReferenceResolver{client: c, log: logging.NewNopLogger()}
	for _, fn := range o {
		fn(a)
	}

	return a
}

func prepareJSONMerge(existing, resolved runtime.Object) ([]byte, error) {
	// restore the to be replaced GVK so that the existing object is
	// not modified by this function.
	defer existing.GetObjectKind().SetGroupVersionKind(existing.GetObjectKind().GroupVersionKind())
	// we need the apiVersion and kind in the patch document so we set them
	// to their zero values and make them available in the calculated patch
	// in the first place, instead of an unmarshal/marshal from the prepared
	// patch []byte later.
	existing.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{})

	eBuff, err := json.Marshal(existing)
	if err != nil {
		return nil, errors.Wrap(err, errMarshalExisting)
	}

	rBuff, err := json.Marshal(resolved)
	if err != nil {
		return nil, errors.Wrap(err, errMarshalResolved)
	}

	patch, err := jsonpatch.CreateMergePatch(eBuff, rBuff)

	return patch, errors.Wrap(err, errPreparePatch)
}

// ResolveReferences of the supplied managed resource by calling its
// ResolveReferences method, if any.
func (a *APISimpleReferenceResolver) ResolveReferences(ctx context.Context, mg resource.Managed) error {
	rr, ok := mg.(interface {
		ResolveReferences(ctx context.Context, r client.Reader) error
	})
	if !ok {
		// This managed resource doesn't have any references to resolve.
		return nil
	}

	existing := mg.DeepCopyObject()

	if err := rr.ResolveReferences(ctx, a.client); err != nil {
		return errors.Wrap(err, errResolveReferences)
	}

	if cmp.Equal(existing, mg, cmpopts.EquateEmpty()) {
		// The resource didn't change during reference resolution.
		return nil
	}

	patch, err := prepareJSONMerge(existing, mg)
	if err != nil {
		return err
	}

	if patch, err = a.withOwnedFields(ctx, existing, mg, patch); err != nil {
		return err
	}

	return errors.Wrap(a.client.Patch(ctx, mg, client.RawPatch(types.ApplyPatchType, patch), client.FieldOwner(fieldOwnerAPISimpleRefResolver), client.ForceOwnership), errPatchManaged)
}

// withOwnedFields returns an apply document holding the fields the resolver
// already owns in existing plus the fields resolution added or changed in
// resolved, taken from resolved using its schema. Unlike a JSON merge diff,
// this keeps only the changed items of a map list, not the whole list.
//
// It returns the supplied diff-only patch if there is no type converter
// provider, or if the objects can't be converted to or compared as typed
// values. It returns an error if the provider can't get the schema, for
// example because a just-installed CRD isn't published yet; falling back
// then would make the resolver own the fields of the whole diff for good.
func (a *APISimpleReferenceResolver) withOwnedFields(ctx context.Context, existing, resolved runtime.Object, patch []byte) ([]byte, error) {
	if a.types == nil {
		return patch, nil
	}

	// A typed object read without the cache may have no GVK. Look it up and
	// set it on copies of both objects, so neither caller object is mutated.
	gvk := existing.GetObjectKind().GroupVersionKind()
	if gvk.Empty() {
		var err error
		if gvk, err = a.client.GroupVersionKindFor(existing); err != nil {
			a.log.Debug("Cannot build a schema-aware reference resolution apply; applying only the changed fields", "error", errors.Wrap(err, errGetGVK))
			return patch, nil
		}
	}

	tc, err := a.types.TypeConverterFor(ctx, gvk)
	if err != nil {
		return nil, errors.Wrap(err, errGetSchema)
	}

	existing = existing.DeepCopyObject()
	existing.GetObjectKind().SetGroupVersionKind(gvk)
	resolved = resolved.DeepCopyObject()
	resolved.GetObjectKind().SetGroupVersionKind(gvk)

	out, err := typedApply(tc, gvk, existing, resolved)
	if err != nil {
		a.log.Debug("Cannot build a schema-aware reference resolution apply; applying only the changed fields", "error", err, "gvk", gvk.String())
		return patch, nil
	}

	return out, nil
}

func typedApply(tc managedfields.TypeConverter, gvk schema.GroupVersionKind, existing, resolved runtime.Object) ([]byte, error) {
	acc, isObj := existing.(metav1.Object)
	if !isObj {
		return nil, errors.New(errNotObject)
	}

	ownedFields := &fieldpath.Set{}

	for _, e := range acc.GetManagedFields() {
		if e.Manager == fieldOwnerAPISimpleRefResolver && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == "" && e.FieldsV1 != nil {
			if err := ownedFields.FromJSON(e.FieldsV1.GetRawReader()); err != nil {
				return nil, errors.Wrap(err, errParseManagedFields)
			}

			break
		}
	}

	tvOld, err := tc.ObjectToTyped(existing, typed.AllowDuplicates)
	if err != nil {
		return nil, errors.Wrap(err, errObjectToTyped)
	}

	tvNew, err := tc.ObjectToTyped(resolved, typed.AllowDuplicates)
	if err != nil {
		return nil, errors.Wrap(err, errResolvedToTyped)
	}

	c, err := tvOld.Compare(tvNew)
	if err != nil {
		return nil, errors.Wrap(err, errCompareTyped)
	}

	// The apply document is the owned fields resolution kept, plus the fields
	// it added or changed. Fields it removed that the resolver doesn't own
	// (e.g. written by an Update) are left in place: the merge diff set them
	// to null, which an API server rejects for a non-nullable field.
	owned := ownedFields.Leaves()

	// Owned fields resolution removed. Leaving them out lets server-side
	// apply release them. Extracting them would emit their missing parents
	// as null, and the resolver would then own those parents.
	released := owned.Intersection(c.Removed)
	kept := owned.RecursiveDifference(c.Removed)

	// A map list item that lost an owned field also loses its key fields, so
	// the item is released once nothing else of it is owned.
	// WithAppendKeyFields adds the keys back for items that still have a field
	// in the document. Items that lost nothing keep their keys, so an item the
	// resolver owns only through its keys stays owned.
	kept = withoutKeyFields(kept, itemsContaining(released))

	fields := kept.Union(c.Added).Union(c.Modified)

	// An empty extraction is nil: apply only apiVersion and kind, which
	// releases every field the resolver owned.
	doc := map[string]any{}

	if u := tvNew.ExtractItems(fields.Leaves(), typed.WithAppendKeyFields()).AsValue().Unstructured(); u != nil {
		m, ok := u.(map[string]any)
		if !ok {
			return nil, errors.New(errApplyNotObject)
		}

		doc = m
	}

	doc["apiVersion"] = gvk.GroupVersion().String()
	doc["kind"] = gvk.Kind

	out, err := json.Marshal(doc)

	return out, errors.Wrap(err, errMarshalApply)
}

// itemsContaining returns the map list items, as paths ending in a key
// element, that contain a path in s.
func itemsContaining(s *fieldpath.Set) *fieldpath.Set {
	items := &fieldpath.Set{}

	s.Iterate(func(p fieldpath.Path) {
		for i, pe := range p {
			if pe.Key != nil {
				items.Insert(append(fieldpath.Path(nil), p[:i+1]...))
			}
		}
	})

	return items
}

// withoutKeyFields returns s without the key fields of the supplied map list
// items.
func withoutKeyFields(s, items *fieldpath.Set) *fieldpath.Set {
	out := &fieldpath.Set{}

	s.Iterate(func(p fieldpath.Path) {
		if !isKeyField(p, items) {
			out.Insert(append(fieldpath.Path(nil), p...))
		}
	})

	return out
}

// isKeyField reports whether p is a key field of one of the supplied map list
// items, e.g. .vpcConfig[index="0"].index.
func isKeyField(p fieldpath.Path, items *fieldpath.Set) bool {
	n := len(p)
	if n < 2 || p[n-1].FieldName == nil || p[n-2].Key == nil || !items.Has(p[:n-1]) {
		return false
	}

	for _, k := range *p[n-2].Key {
		if k.Name == *p[n-1].FieldName {
			return true
		}
	}

	return false
}

// A RetryingCriticalAnnotationUpdater is a CriticalAnnotationUpdater that
// retries annotation updates in the face of API server errors.
type RetryingCriticalAnnotationUpdater struct {
	client client.Client
}

// NewRetryingCriticalAnnotationUpdater returns a CriticalAnnotationUpdater that
// retries annotation updates in the face of API server errors.
func NewRetryingCriticalAnnotationUpdater(c client.Client) *RetryingCriticalAnnotationUpdater {
	return &RetryingCriticalAnnotationUpdater{client: c}
}

// UpdateCriticalAnnotations updates (i.e. persists) the annotations of the
// supplied Object. It retries in the face of any API server error several times
// in order to ensure annotations that contain critical state are persisted.
// Pending changes to the supplied Object's spec, status, or other metadata
// might get reset to their current state according to the API server, e.g. in
// case of a conflict error.
func (u *RetryingCriticalAnnotationUpdater) UpdateCriticalAnnotations(ctx context.Context, o client.Object) error {
	a := o.GetAnnotations()
	err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		return !errors.Is(err, context.Canceled)
	}, func() error {
		err := u.client.Update(ctx, o)
		if kerrors.IsConflict(err) {
			if getErr := u.client.Get(ctx, client.ObjectKeyFromObject(o), o); getErr != nil {
				return getErr
			}

			meta.AddAnnotations(o, a)
		}

		return err
	})

	return errors.Wrap(err, errUpdateCriticalAnnotations)
}
