/*
Copyright 2020 The Crossplane Authors.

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

package composite

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	v1 "github.com/crossplane/crossplane/apis/v2/apiextensions/v1"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/crossplane-runtime/v2/pkg/resource/unstructured/reference"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
)

var _ client.Object = &Unstructured{}

func TestWithGroupVersionKind(t *testing.T) {
	gvk := schema.GroupVersionKind{
		Group:   "g",
		Version: "v1",
		Kind:    "k",
	}
	cases := map[string]struct {
		gvk  schema.GroupVersionKind
		want *Unstructured
	}{
		"New": {
			gvk: gvk,
			want: &Unstructured{
				Unstructured: unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": "g/v1",
						"kind":       "k",
					},
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := New(WithGroupVersionKind(tc.gvk))
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("New(WithGroupVersionKind(...): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestConditions(t *testing.T) {
	cases := map[string]struct {
		reason  string
		u       *Unstructured
		set     []xpv2.Condition
		get     xpv2.ConditionType
		want    xpv2.Condition
		wantAll []xpv2.Condition
	}{
		"NewCondition": {
			reason:  "It should be possible to set a condition of an empty Unstructured.",
			u:       New(),
			set:     []xpv2.Condition{xpv2.Available(), xpv2.ReconcileSuccess()},
			get:     xpv2.TypeReady,
			want:    xpv2.Available(),
			wantAll: []xpv2.Condition{xpv2.Available(), xpv2.ReconcileSuccess()},
		},
		"ExistingCondition": {
			reason:  "It should be possible to overwrite a condition that is already set.",
			u:       New(WithConditions(xpv2.Creating())),
			set:     []xpv2.Condition{xpv2.Available()},
			get:     xpv2.TypeReady,
			want:    xpv2.Available(),
			wantAll: []xpv2.Condition{xpv2.Available()},
		},
		"WeirdStatus": {
			reason: "It should not be possible to set a condition when status is not an object.",
			u: &Unstructured{Unstructured: unstructured.Unstructured{Object: map[string]any{
				"status": "wat",
			}}},
			set:     []xpv2.Condition{xpv2.Available()},
			get:     xpv2.TypeReady,
			want:    xpv2.Condition{},
			wantAll: nil,
		},
		"WeirdStatusConditions": {
			reason: "Conditions should be overwritten if they are not an object.",
			u: &Unstructured{Unstructured: unstructured.Unstructured{Object: map[string]any{
				"status": map[string]any{
					"conditions": "wat",
				},
			}}},
			set:     []xpv2.Condition{xpv2.Available()},
			get:     xpv2.TypeReady,
			want:    xpv2.Available(),
			wantAll: []xpv2.Condition{xpv2.Available()},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetConditions(tc.set...)

			got := tc.u.GetCondition(tc.get)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nu.GetCondition(%s): -want, +got:\n%s", tc.reason, tc.get, diff)
			}

			gotAll := tc.u.GetConditions()
			if diff := cmp.Diff(tc.wantAll, gotAll); diff != "" {
				t.Errorf("\n%s\nu.GetConditions(): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestClaimConditionTypes(t *testing.T) {
	cases := map[string]struct {
		reason  string
		u       *Unstructured
		set     []xpv2.ConditionType
		want    []xpv2.ConditionType
		wantErr error
	}{
		"CannotSetSystemConditionTypes": {
			reason: "Claim conditions API should fail to set conditions if a system condition is detected.",
			u:      New(WithSchema(SchemaLegacy)),
			set: []xpv2.ConditionType{
				xpv2.ConditionType("DatabaseReady"),
				xpv2.ConditionType("NetworkReady"),
				// system condition
				xpv2.ConditionType("Ready"),
			},
			want:    []xpv2.ConditionType{},
			wantErr: errors.New("cannot set system condition Ready as a claim condition"),
		},
		"SetSingleCustomConditionType": {
			reason: "Claim condition API should work with a single custom condition type.",
			u:      New(WithSchema(SchemaLegacy)),
			set:    []xpv2.ConditionType{xpv2.ConditionType("DatabaseReady")},
			want:   []xpv2.ConditionType{xpv2.ConditionType("DatabaseReady")},
		},
		"SetMultipleCustomConditionTypes": {
			reason: "Claim condition API should work with multiple custom condition types.",
			u:      New(WithSchema(SchemaLegacy)),
			set:    []xpv2.ConditionType{xpv2.ConditionType("DatabaseReady"), xpv2.ConditionType("NetworkReady")},
			want:   []xpv2.ConditionType{xpv2.ConditionType("DatabaseReady"), xpv2.ConditionType("NetworkReady")},
		},
		"SetMultipleOfTheSameCustomConditionTypes": {
			reason: "Claim condition API not add more than one of the same condition.",
			u:      New(WithSchema(SchemaLegacy)),
			set:    []xpv2.ConditionType{xpv2.ConditionType("DatabaseReady"), xpv2.ConditionType("DatabaseReady")},
			want:   []xpv2.ConditionType{xpv2.ConditionType("DatabaseReady")},
		},
		"WeirdStatus": {
			reason: "It should not be possible to set a condition when status is not an object.",
			u: &Unstructured{
				Unstructured: unstructured.Unstructured{Object: map[string]any{
					"status": "wat",
				}},
				Schema: SchemaLegacy,
			},
			set:  []xpv2.ConditionType{xpv2.ConditionType("DatabaseReady")},
			want: []xpv2.ConditionType{},
		},
		"WeirdStatusClaimConditionTypes": {
			reason: "Claim conditions should be overwritten if they are not an object.",
			u: &Unstructured{
				Unstructured: unstructured.Unstructured{Object: map[string]any{
					"status": map[string]any{
						"claimConditionTypes": "wat",
					},
				}},
				Schema: SchemaLegacy,
			},
			set:  []xpv2.ConditionType{xpv2.ConditionType("DatabaseReady")},
			want: []xpv2.ConditionType{xpv2.ConditionType("DatabaseReady")},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotErr := tc.u.SetClaimConditionTypes(tc.set...)
			if diff := cmp.Diff(tc.wantErr, gotErr, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nu.SetClaimConditionTypes(): -want, +got:\n%s", tc.reason, diff)
			}

			got := tc.u.GetClaimConditionTypes()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nu.GetClaimConditionTypes(): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestCompositionSelector(t *testing.T) {
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"cool": "very"}}
	cases := map[string]struct {
		u    *Unstructured
		set  *metav1.LabelSelector
		want *metav1.LabelSelector
	}{
		"NewSel": {
			u:    New(),
			set:  sel,
			want: sel,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetCompositionSelector(tc.set)

			got := tc.u.GetCompositionSelector()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetCompositionSelector(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestCompositionReference(t *testing.T) {
	ref := &corev1.ObjectReference{Namespace: "ns", Name: "cool"}
	cases := map[string]struct {
		u    *Unstructured
		set  *corev1.ObjectReference
		want *corev1.ObjectReference
	}{
		"NewRef": {
			u:    New(),
			set:  ref,
			want: ref,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetCompositionReference(tc.set)

			got := tc.u.GetCompositionReference()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetCompositionReference(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestCompositionRevisionReference(t *testing.T) {
	ref := &corev1.LocalObjectReference{Name: "cool"}
	cases := map[string]struct {
		u    *Unstructured
		set  *corev1.LocalObjectReference
		want *corev1.LocalObjectReference
	}{
		"NewRef": {
			u:    New(),
			set:  ref,
			want: ref,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetCompositionRevisionReference(tc.set)

			got := tc.u.GetCompositionRevisionReference()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetCompositionRevisionReference(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestCompositionRevisionSelector(t *testing.T) {
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"cool": "very"}}
	cases := map[string]struct {
		u    *Unstructured
		set  *metav1.LabelSelector
		want *metav1.LabelSelector
	}{
		"NewRef": {
			u:    New(),
			set:  sel,
			want: sel,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetCompositionRevisionSelector(tc.set)

			got := tc.u.GetCompositionRevisionSelector()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetCompositionRevisionSelector(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestCompositionUpdatePolicy(t *testing.T) {
	p := xpv2.UpdateManual
	cases := map[string]struct {
		u    *Unstructured
		set  *xpv2.UpdatePolicy
		want *xpv2.UpdatePolicy
	}{
		"NewRef": {
			u:    New(),
			set:  &p,
			want: &p,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetCompositionUpdatePolicy(tc.set)

			got := tc.u.GetCompositionUpdatePolicy()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetCompositionUpdatePolicy(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestClaimReference(t *testing.T) {
	ref := &reference.Claim{Namespace: "ns", Name: "cool", APIVersion: "acme.com/v1", Kind: "Foo"}
	cases := map[string]struct {
		u    *Unstructured
		set  *reference.Claim
		want *reference.Claim
	}{
		"NewRef": {
			u:    New(WithSchema(SchemaLegacy)),
			set:  ref,
			want: ref,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetClaimReference(tc.set)

			got := tc.u.GetClaimReference()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetClaimReference(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestResourceReferences(t *testing.T) {
	ref := corev1.ObjectReference{Namespace: "ns", Name: "cool"}
	cases := map[string]struct {
		u    *Unstructured
		set  []corev1.ObjectReference
		want []corev1.ObjectReference
	}{
		"NewRef": {
			u:    New(),
			set:  []corev1.ObjectReference{ref},
			want: []corev1.ObjectReference{ref},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetResourceReferences(tc.set)

			got := tc.u.GetResourceReferences()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetResourceReferences(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestComposedResourceReferences(t *testing.T) {
	full := reference.Composed{
		APIVersion:   "example.org/v1",
		Kind:         "Thing",
		Name:         "cool",
		Namespace:    "ns",
		ResourceName: "subnet",
		DependsOn:    []string{"vpc"},
	}

	cases := map[string]struct {
		reason string
		u      *Unstructured
		set    []reference.Composed
		want   []reference.Composed
	}{
		"RoundTrip": {
			reason: "A reference should survive a set and get unchanged.",
			u:      New(),
			set:    []reference.Composed{full},
			want:   []reference.Composed{full},
		},
		"DropsEmpty": {
			reason: "A reference with nothing in it at all is dropped.",
			u:      New(),
			set:    []reference.Composed{{}, full},
			want:   []reference.Composed{full},
		},
		"KeepsOrderingOnlyRef": {
			reason: "A reference carrying only ordering fields is not empty, and must not be dropped.",
			u:      New(),
			set:    []reference.Composed{{ResourceName: "vpc"}, {DependsOn: []string{"vpc"}}},
			want:   []reference.Composed{{ResourceName: "vpc"}, {DependsOn: []string{"vpc"}}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetComposedResourceReferences(tc.set)

			got := tc.u.GetComposedResourceReferences()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nu.GetComposedResourceReferences(): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestSetResourceReferencesPreservesOrdering(t *testing.T) {
	type args struct {
		recorded []reference.Composed
		set      []corev1.ObjectReference
	}

	cases := map[string]struct {
		reason string
		args   args
		want   []reference.Composed
	}{
		"PreserveOrderingOfIdentifiedReference": {
			reason: "A caller that only knows about ObjectReferences should not erase the ordering fields recorded for a resource it is re-setting.",
			args: args{
				recorded: []reference.Composed{{
					APIVersion:   "example.org/v1",
					Kind:         "Thing",
					Name:         "cool",
					ResourceName: "subnet",
					DependsOn:    []string{"vpc"},
				}},
				set: []corev1.ObjectReference{{
					APIVersion: "example.org/v1",
					Kind:       "Thing",
					Name:       "cool",
				}},
			},
			want: []reference.Composed{{
				APIVersion:   "example.org/v1",
				Kind:         "Thing",
				Name:         "cool",
				ResourceName: "subnet",
				DependsOn:    []string{"vpc"},
			}},
		},
		"PreserveOrderingWithoutObjectIdentity": {
			reason: "A recorded reference that carries only ordering has no ObjectReference to arrive on, so it should be carried over rather than replaced away.",
			args: args{
				recorded: []reference.Composed{{
					ResourceName: "subnet",
					DependsOn:    []string{"vpc"},
				}},
				set: []corev1.ObjectReference{{
					APIVersion: "example.org/v1",
					Kind:       "Thing",
					Name:       "cool",
				}},
			},
			want: []reference.Composed{
				{
					APIVersion: "example.org/v1",
					Kind:       "Thing",
					Name:       "cool",
				},
				{
					ResourceName: "subnet",
					DependsOn:    []string{"vpc"},
				},
			},
		},
		"DropOrderingOfUnreferencedResource": {
			reason: "Ordering recorded for a resource the caller no longer references should go with it.",
			args: args{
				recorded: []reference.Composed{{
					APIVersion:   "example.org/v1",
					Kind:         "Thing",
					Name:         "gone",
					ResourceName: "subnet",
					DependsOn:    []string{"vpc"},
				}},
				set: []corev1.ObjectReference{{
					APIVersion: "example.org/v1",
					Kind:       "Thing",
					Name:       "cool",
				}},
			},
			want: []reference.Composed{{
				APIVersion: "example.org/v1",
				Kind:       "Thing",
				Name:       "cool",
			}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			u := New()
			u.SetComposedResourceReferences(tc.args.recorded)
			u.SetResourceReferences(tc.args.set)

			got := u.GetComposedResourceReferences()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nu.GetComposedResourceReferences(): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestWriteConnectionSecretToReference(t *testing.T) {
	ref := &xpv2.SecretReference{Namespace: "ns", Name: "cool"}
	cases := map[string]struct {
		u    *Unstructured
		set  *xpv2.SecretReference
		want *xpv2.SecretReference
	}{
		"NewRef": {
			u:    New(WithSchema(SchemaLegacy)),
			set:  ref,
			want: ref,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetWriteConnectionSecretToReference(tc.set)

			got := tc.u.GetWriteConnectionSecretToReference()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetWriteConnectionSecretToReference(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestConnectionDetailsLastPublishedTime(t *testing.T) {
	now := &metav1.Time{Time: time.Now()}

	// The timestamp loses a little resolution when round-tripped through JSON
	// encoding.
	lores := func(t *metav1.Time) *metav1.Time {
		out := &metav1.Time{}
		j, _ := json.Marshal(t) //nolint:errchkjson // No encoding error in practice.
		_ = json.Unmarshal(j, out)

		return out
	}

	cases := map[string]struct {
		u    *Unstructured
		set  *metav1.Time
		want *metav1.Time
	}{
		"NewTimeLegacy": {
			u:    New(WithSchema(SchemaLegacy)),
			set:  now,
			want: lores(now),
		},
		"NewTimeModern": {
			u:    New(WithSchema(SchemaModern)),
			set:  now,
			want: nil, // modern schema doesn't support connection details
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.u.SetConnectionDetailsLastPublishedTime(tc.set)

			got := tc.u.GetConnectionDetailsLastPublishedTime()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetConnectionDetailsLastPublishedTime(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestObservedGeneration(t *testing.T) {
	cases := map[string]struct {
		u    *Unstructured
		want int64
	}{
		"Set": {
			u: New(func(u *Unstructured) {
				u.SetObservedGeneration(123)
			}),
			want: 123,
		},
		"NotFound": {
			u: New(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := tc.u.GetObservedGeneration()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetObservedGeneration(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestLastHandledReconcileAt(t *testing.T) {
	cases := map[string]struct {
		u    *Unstructured
		want string
	}{
		"Set": {
			u: New(func(u *Unstructured) {
				u.SetLastHandledReconcileAt("2024-01-15T10:30:00Z")
			}),
			want: "2024-01-15T10:30:00Z",
		},
		"NotFound": {
			u: New(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := tc.u.GetLastHandledReconcileAt()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\nu.GetLastHandledReconcileAt(): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestPendingResources(t *testing.T) {
	pending := []reference.Pending{
		{
			APIVersion:   "example.org/v1",
			Kind:         "Thing",
			ResourceName: "subnet",
			Operation:    reference.OperationCreate,
			DependsOn: []reference.Dependency{
				{Name: "vpc"},
				{
					Type:        reference.DependencyTypeRequiredResource,
					Requirement: &reference.RequirementDependency{Name: "kubeconfig"},
				},
			},
			Reason: "waiting for vpc to be ready",
		},
		{
			APIVersion:   "example.org/v1",
			Kind:         "Thing",
			Name:         "cool-xr-vpc",
			ResourceName: "vpc",
			Operation:    reference.OperationDelete,
			Reason:       "subnet still depends on it",
			Deadlocked:   true,
		},
	}

	cases := map[string]struct {
		reason string
		schema Schema
	}{
		"Modern": {
			reason: "A modern XR round trips what ordering is holding back.",
			schema: SchemaModern,
		},
		"Legacy": {
			reason: "A legacy one keeps it at the top of status, as it keeps its machinery at the top of spec.",
			schema: SchemaLegacy,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			u := New(WithSchema(tc.schema))

			u.SetPendingResources(pending)

			if diff := cmp.Diff(pending, u.GetPendingResources()); diff != "" {
				t.Errorf("\n%s\nGetPendingResources(): -want, +got:\n%s", tc.reason, diff)
			}

			// Nothing pending should leave no trace, rather than an empty
			// array that reads as "we looked and there was nothing".
			u.SetPendingResources(nil)

			if got := u.GetPendingResources(); len(got) != 0 {
				t.Errorf("\n%s\nGetPendingResources() after clearing: want none, got %v", tc.reason, got)
			}

			path := []string{"status", "crossplane", "pendingResources"}
			if tc.schema == SchemaLegacy {
				path = []string{"status", "pendingResources"}
			}

			if _, found, _ := unstructured.NestedFieldNoCopy(u.Object, path...); found {
				t.Errorf("\n%s\nclearing should remove %s, not empty it", tc.reason, strings.Join(path, "."))
			}
		})
	}
}

func TestDeletionPolicy(t *testing.T) {
	type args struct {
		u   *Unstructured
		set v1.CompositionDeletionPolicy
	}
	type want struct {
		policy v1.CompositionDeletionPolicy
		object map[string]any
	}

	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"Set": {
			reason: "Setting a deletion policy should record it under status.crossplane.",
			args: args{
				u:   New(),
				set: v1.CompositionDeletionPolicyPipeline,
			},
			want: want{
				policy: v1.CompositionDeletionPolicyPipeline,
				object: map[string]any{"status": map[string]any{"crossplane": map[string]any{"deletionPolicy": "Pipeline"}}},
			},
		},
		"Remove": {
			reason: "Setting an empty deletion policy should remove the recorded policy.",
			args: args{
				u: New(func(u *Unstructured) {
					u.SetDeletionPolicy(v1.CompositionDeletionPolicyForeground)
				}),
				set: "",
			},
			want: want{
				policy: "",
				object: map[string]any{"status": map[string]any{"crossplane": map[string]any{}}},
			},
		},
		"Legacy": {
			reason: "A legacy composite resource shouldn't record a deletion policy.",
			args: args{
				u:   New(WithSchema(SchemaLegacy)),
				set: v1.CompositionDeletionPolicyPipeline,
			},
			want: want{
				policy: "",
				object: map[string]any{},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.args.u.SetDeletionPolicy(tc.args.set)

			got := tc.args.u.GetDeletionPolicy()
			if diff := cmp.Diff(tc.want.policy, got); diff != "" {
				t.Errorf("\n%s\nu.GetDeletionPolicy(): -want, +got:\n%s", tc.reason, diff)
			}

			if diff := cmp.Diff(tc.want.object, tc.args.u.Object); diff != "" {
				t.Errorf("\n%s\nu.SetDeletionPolicy(%q): -want, +got:\n%s", tc.reason, tc.args.set, diff)
			}
		})
	}
}
