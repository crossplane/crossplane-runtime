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
	"reflect"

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
	errGetSchema                 = "cannot get the OpenAPI schema needed to resolve references of the managed resource"
	errObjectToTyped             = "cannot convert the existing object to a typed value"
	errResolvedToTyped           = "cannot convert the resolved object to a typed value"
	errGetGVK                    = "cannot get the GroupVersionKind of the managed resource"
	errFmtParseManagedFields     = "cannot parse the managed fields of manager %q"
	errNoManagedFields           = "the managed resource has no managed fields, so the fields the reference resolver owns are unknown; read it with an API reader that keeps managed fields"
	errGetManagedFields          = "cannot read the managed resource to get its managed fields"
	errFieldSet                  = "cannot get the fields of the reference resolution apply document"
	errApplyNotObject            = "the reference resolution apply document is not a JSON object"
	errMarshalApply              = "cannot marshal the reference resolution apply document into JSON"
	errCompareTyped              = "cannot compare the existing and resolved objects"
	errRestoreManaged            = "cannot restore the managed resource to its state before reference resolution"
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
// any, and applies the fields resolution changed with server-side apply.
//
// By default it applies only the fields that changed during resolution. With a
// TypeConverterProvider it is schema-aware: it re-applies the fields it alone
// owns along with the newly resolved ones, so server-side apply doesn't drop
// references resolved on earlier reconciles, and it applies only the changed
// items of a map list. A schema-aware apply carries the resourceVersion the
// ownership was read at, so it fails with a conflict rather than revert a newer
// write. It isn't sent if it would change nothing. Any failure to build it,
// for example a schema that can't be fetched, is returned as an error.
type APISimpleReferenceResolver struct {
	client client.Client
	reader client.Reader
	types  TypeConverterProvider
	log    logging.Logger
}

// A TypeConverterProvider returns the structured-merge-diff type converter for
// the supplied GroupVersionKind. It returns an error if it has no schema for
// the kind. A provider may also implement
//
//	RefreshTypeConverterFor(ctx context.Context, gvk schema.GroupVersionKind) (managedfields.TypeConverter, error)
//
// which is optional. If it does, the resolver calls it once to fetch the schema
// again when converting or comparing objects with the returned type converter
// fails, for example because the CRD changed, and uses its result instead.
type TypeConverterProvider interface {
	TypeConverterFor(ctx context.Context, gvk schema.GroupVersionKind) (managedfields.TypeConverter, error)
}

// A schemaRefresher is a TypeConverterProvider that can fetch a schema again,
// for example after a CRD changed. The resolver refreshes once before it
// returns an error converting or comparing objects with a cached schema.
type schemaRefresher interface {
	RefreshTypeConverterFor(ctx context.Context, gvk schema.GroupVersionKind) (managedfields.TypeConverter, error)
}

// An APISimpleReferenceResolverOption configures an
// APISimpleReferenceResolver.
type APISimpleReferenceResolverOption func(*APISimpleReferenceResolver)

// WithTypeConverterProvider makes the resolver schema-aware, using the supplied
// provider to get the schema of a managed resource. See
// APISimpleReferenceResolver for what that changes. Without a provider the
// resolver applies only the fields that changed during resolution.
func WithTypeConverterProvider(p TypeConverterProvider) APISimpleReferenceResolverOption {
	return func(a *APISimpleReferenceResolver) {
		a.types = p
	}
}

// WithAPIReader specifies how a schema-aware resolver reads a managed resource
// that has no managed fields, for example because the cache strips them. It
// should read from the API server, e.g. a manager's GetAPIReader. Without one
// such a resource fails to resolve.
func WithAPIReader(r client.Reader) APISimpleReferenceResolverOption {
	return func(a *APISimpleReferenceResolver) {
		a.reader = r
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

	//nolint:forcetypeassert // A deep copy has the type of its original.
	existing := mg.DeepCopyObject().(client.Object)

	if err := rr.ResolveReferences(ctx, a.client); err != nil {
		return errors.Wrap(err, errResolveReferences)
	}

	if cmp.Equal(existing, mg, cmpopts.EquateEmpty()) {
		// The resource didn't change during reference resolution. Apply only
		// to release fields the resolver co-owns with another manager, e.g.
		// claimed by an older, diff-only resolver.
		overlap, err := a.coOwns(existing)
		if err != nil || !overlap {
			return err
		}
	}

	var (
		patch []byte
		err   error
	)

	if a.types == nil {
		patch, err = prepareJSONMerge(existing, mg)
	} else {
		patch, err = a.schemaAwareApply(ctx, existing, mg)
	}

	if err != nil {
		return err
	}

	if patch == nil {
		// Nothing to apply. Reset mg to the state the API server has, as a
		// Patch response would, so the rest of the reconcile doesn't act on
		// values resolution changed but didn't persist.
		return errors.Wrap(restore(mg, existing), errRestoreManaged)
	}

	return errors.Wrap(a.client.Patch(ctx, mg, client.RawPatch(types.ApplyPatchType, patch), client.FieldOwner(fieldOwnerAPISimpleRefResolver), client.ForceOwnership), errPatchManaged)
}

// coOwns reports whether the schema-aware resolver owns a field another
// managed fields entry of o also owns. Without a schema or managed fields it
// reports false.
func (a *APISimpleReferenceResolver) coOwns(o client.Object) (bool, error) {
	if a.types == nil || len(o.GetManagedFields()) == 0 {
		return false, nil
	}

	owned, others, err := ownership(o.GetManagedFields())
	if err != nil {
		return false, err
	}

	return !owned.Intersection(others).Empty(), nil
}

// schemaAwareApply returns an apply document holding the fields the resolver
// alone owns in existing that resolution kept, plus the fields resolution added
// or changed in resolved, taken from resolved using its schema. Unlike a JSON
// merge diff, this keeps only the changed items of a map list, not the whole
// list. It returns nil if the apply would change nothing.
func (a *APISimpleReferenceResolver) schemaAwareApply(ctx context.Context, existing, resolved client.Object) ([]byte, error) {
	// A typed object read without the cache may have no GVK. Look it up and
	// set it on copies of both objects, so neither caller object is mutated.
	gvk := existing.GetObjectKind().GroupVersionKind()
	if gvk.Empty() {
		var err error
		if gvk, err = a.client.GroupVersionKindFor(existing); err != nil {
			return nil, errors.Wrap(err, errGetGVK)
		}
	}

	//nolint:forcetypeassert // A deep copy has the type of its original.
	existing = existing.DeepCopyObject().(client.Object)
	existing.GetObjectKind().SetGroupVersionKind(gvk)
	//nolint:forcetypeassert // A deep copy has the type of its original.
	resolved = resolved.DeepCopyObject().(client.Object)
	resolved.GetObjectKind().SetGroupVersionKind(gvk)

	src, err := a.ownershipSource(ctx, existing)
	if err != nil {
		return nil, err
	}

	owned, others, err := ownership(src.GetManagedFields())
	if err != nil {
		return nil, err
	}

	tvNew, c, err := a.compare(ctx, gvk, existing, resolved)
	if err != nil {
		return nil, err
	}

	if left := c.Removed.Leaves().Difference(owned); !left.Empty() {
		a.log.Info("Reference resolution cleared fields the reference resolver doesn't own; leaving them in place", "fields", left.String())
	}

	// Send the resourceVersion of the object the values were read from, not of
	// a re-read ownership source, so a stale cache fails with a conflict.
	return typedApply(gvk, existing.GetResourceVersion(), owned, others, tvNew, c)
}

// ownershipSource returns the object to read the resolver's ownership from:
// existing, or if it has no managed fields at all, a copy read with the API
// reader.
func (a *APISimpleReferenceResolver) ownershipSource(ctx context.Context, o client.Object) (metav1.Object, error) {
	if len(o.GetManagedFields()) > 0 {
		return o, nil
	}

	if a.reader == nil {
		return nil, errors.New(errNoManagedFields)
	}

	//nolint:forcetypeassert // A deep copy has the type of its original.
	live := o.DeepCopyObject().(client.Object)
	if err := a.reader.Get(ctx, client.ObjectKeyFromObject(o), live); err != nil {
		return nil, errors.Wrap(err, errGetManagedFields)
	}

	return live, nil
}

// compare converts existing and resolved to typed values and compares them. If
// that fails and the provider can refresh, it refreshes the schema and tries
// once more, since a CRD may have changed since the schema was cached.
func (a *APISimpleReferenceResolver) compare(ctx context.Context, gvk schema.GroupVersionKind, existing, resolved runtime.Object) (*typed.TypedValue, *typed.Comparison, error) {
	tc, err := a.types.TypeConverterFor(ctx, gvk)
	if err != nil {
		return nil, nil, errors.Wrap(err, errGetSchema)
	}

	tvNew, c, err := compareTyped(tc, existing, resolved)

	r, ok := a.types.(schemaRefresher)
	if err == nil || !ok {
		return tvNew, c, err
	}

	if tc, err = r.RefreshTypeConverterFor(ctx, gvk); err != nil {
		return nil, nil, errors.Wrap(err, errGetSchema)
	}

	return compareTyped(tc, existing, resolved)
}

func compareTyped(tc managedfields.TypeConverter, existing, resolved runtime.Object) (*typed.TypedValue, *typed.Comparison, error) {
	tvOld, err := tc.ObjectToTyped(existing, typed.AllowDuplicates)
	if err != nil {
		return nil, nil, errors.Wrap(err, errObjectToTyped)
	}

	tvNew, err := tc.ObjectToTyped(resolved, typed.AllowDuplicates)
	if err != nil {
		return nil, nil, errors.Wrap(err, errResolvedToTyped)
	}

	c, err := tvOld.Compare(tvNew)
	if err != nil {
		return nil, nil, errors.Wrap(err, errCompareTyped)
	}

	return tvNew, c, nil
}

// ownership returns the leaf fields the resolver owns through its apply, and
// the fields any other managed fields entry of the main resource owns.
func ownership(mf []metav1.ManagedFieldsEntry) (owned, others *fieldpath.Set, err error) {
	owned, others = &fieldpath.Set{}, &fieldpath.Set{}

	for _, e := range mf {
		if e.Subresource != "" || e.FieldsV1 == nil {
			continue
		}

		s := &fieldpath.Set{}
		if err := s.FromJSON(e.FieldsV1.GetRawReader()); err != nil {
			return nil, nil, errors.Wrapf(err, errFmtParseManagedFields, e.Manager)
		}

		if e.Manager == fieldOwnerAPISimpleRefResolver && e.Operation == metav1.ManagedFieldsOperationApply {
			owned = s.Leaves()
			continue
		}

		others = others.Union(s)
	}

	return owned, others, nil
}

// typedApply returns the apply document for the supplied ownership and
// comparison of the existing and resolved objects, or nil if applying it
// would change nothing.
func typedApply(gvk schema.GroupVersionKind, resourceVersion string, owned, others *fieldpath.Set, tvNew *typed.TypedValue, c *typed.Comparison) ([]byte, error) {
	// The resolver keeps only the owned fields no other manager owns.
	// Releasing a co-owned field doesn't remove it, since its other owner
	// keeps it, and it lets that owner remove it later. This also releases
	// fields an older resolver claimed by applying a whole merge diff.
	//
	// Fields resolution removed that the resolver doesn't own (e.g. written by
	// an Update) are left in place: the merge diff set them to null, which an
	// API server rejects for a non-nullable field.
	sole := owned.Difference(others)

	// Owned fields resolution removed. Leaving them out lets server-side
	// apply release them. Extracting them would emit their missing parents
	// as null, and the resolver would then own those parents.
	released := owned.Intersection(c.Removed)
	kept := sole.RecursiveDifference(c.Removed)

	// A map list item that lost an owned field also loses its key fields, so
	// the item is released once nothing else of it is owned.
	// WithAppendKeyFields adds the keys back for items that still have a field
	// in the document. Items that lost nothing keep their keys, so an item the
	// resolver owns only through its keys stays owned.
	kept = withoutKeyFields(kept, itemsContaining(released))

	changed := c.Added.Union(c.Modified)
	tv := tvNew.ExtractItems(kept.Union(changed).Leaves(), typed.WithAppendKeyFields())

	fields, err := tv.ToFieldSet()
	if err != nil {
		return nil, errors.Wrap(err, errFieldSet)
	}

	if changed.Empty() && fields.Leaves().Equals(owned) {
		// The apply would set the values the resolver already owns.
		return nil, nil
	}

	// An empty extraction is nil: apply only apiVersion and kind, which
	// releases every field the resolver owned.
	doc := map[string]any{}

	if u := tv.AsValue().Unstructured(); u != nil {
		m, ok := u.(map[string]any)
		if !ok {
			return nil, errors.New(errApplyNotObject)
		}

		doc = m
	}

	doc["apiVersion"] = gvk.GroupVersion().String()
	doc["kind"] = gvk.Kind

	// Make the apply fail with a conflict if the object changed since the
	// ownership was read, rather than re-apply values read before the change.
	if resourceVersion != "" {
		md, _ := doc["metadata"].(map[string]any)
		if md == nil {
			md = map[string]any{}
		}

		md["resourceVersion"] = resourceVersion
		doc["metadata"] = md
	}

	out, err := json.Marshal(doc)

	return out, errors.Wrap(err, errMarshalApply)
}

// restore sets mg to a copy of from, which has mg's type.
func restore(mg, from runtime.Object) error {
	if u, ok := mg.(runtime.Unstructured); ok {
		//nolint:forcetypeassert // from has mg's type.
		u.SetUnstructuredContent(runtime.DeepCopyJSON(from.(runtime.Unstructured).UnstructuredContent()))
		return nil
	}

	b, err := json.Marshal(from)
	if err != nil {
		return err
	}

	v := reflect.ValueOf(mg).Elem()
	v.Set(reflect.Zero(v.Type()))

	return json.Unmarshal(b, mg)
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
