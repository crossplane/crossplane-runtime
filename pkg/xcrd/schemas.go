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

package xcrd

import (
	"fmt"

	v1 "github.com/crossplane/crossplane/apis/v2/apiextensions/v1"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// Label keys.
const (
	LabelKeyNamePrefixForComposed = "crossplane.io/composite"
	LabelKeyClaimName             = "crossplane.io/claim-name"
	LabelKeyClaimNamespace        = "crossplane.io/claim-namespace"
)

// CompositionRevisionRef should be propagated dynamically.
const CompositionRevisionRef = "compositionRevisionRef"

// PropagateSpecProps is the list of XRC spec properties to propagate
// when translating an XRC into an XR.
var PropagateSpecProps = []string{"compositionRef", "compositionSelector", "compositionUpdatePolicy", "compositionRevisionSelector"} //nolint:gochecknoglobals // We treat this as a constant.

// TODO(negz): Add descriptions to schema fields.

// BaseProps is a partial OpenAPIV3Schema for the spec fields that Crossplane
// expects to be present for all CRDs that it creates.
func BaseProps() *extv1.JSONSchemaProps {
	return &extv1.JSONSchemaProps{
		Type:     "object",
		Required: []string{"spec"},
		Properties: map[string]extv1.JSONSchemaProps{
			"apiVersion": {
				Type: "string",
			},
			"kind": {
				Type: "string",
			},
			"metadata": {
				// NOTE(muvaf): api-server takes care of validating
				// metadata.
				Type: "object",
			},
			"spec": {
				Type:       "object",
				Properties: map[string]extv1.JSONSchemaProps{},
			},
			"status": {
				Type:       "object",
				Properties: map[string]extv1.JSONSchemaProps{},
			},
		},
	}
}

// CompositeResourceSpecProps is a partial OpenAPIV3Schema for the spec fields
// that Crossplane expects to be present for all defined composite resources.
func CompositeResourceSpecProps(s v1.CompositeResourceScope, defaultPol *xpv2.UpdatePolicy) map[string]extv1.JSONSchemaProps {
	props := map[string]extv1.JSONSchemaProps{
		"compositionRef": {
			Type:     "object",
			Required: []string{"name"},
			Properties: map[string]extv1.JSONSchemaProps{
				"name": {Type: "string"},
			},
		},
		"compositionSelector": {
			Type:     "object",
			Required: []string{"matchLabels"},
			Properties: map[string]extv1.JSONSchemaProps{
				"matchLabels": {
					Type: "object",
					AdditionalProperties: &extv1.JSONSchemaPropsOrBool{
						Allows: true,
						Schema: &extv1.JSONSchemaProps{Type: "string"},
					},
				},
			},
		},
		"compositionRevisionRef": {
			Type:     "object",
			Required: []string{"name"},
			Properties: map[string]extv1.JSONSchemaProps{
				"name": {Type: "string"},
			},
		},
		"compositionRevisionSelector": {
			Type:     "object",
			Required: []string{"matchLabels"},
			Properties: map[string]extv1.JSONSchemaProps{
				"matchLabels": {
					Type: "object",
					AdditionalProperties: &extv1.JSONSchemaPropsOrBool{
						Allows: true,
						Schema: &extv1.JSONSchemaProps{Type: "string"},
					},
				},
			},
		},
		"compositionUpdatePolicy": {
			Type: "string",
			Enum: []extv1.JSON{
				{Raw: []byte(`"Automatic"`)},
				{Raw: []byte(`"Manual"`)},
			},
			Default: func() *extv1.JSON {
				if defaultPol == nil {
					return nil
				}
				return &extv1.JSON{Raw: fmt.Appendf(nil, "\"%s\"", *defaultPol)}
			}(),
		},
		"resourceRefs": {
			Type: "array",
			Items: &extv1.JSONSchemaPropsOrArray{
				Schema: &extv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]extv1.JSONSchemaProps{
						"apiVersion":   {Type: "string"},
						"name":         {Type: "string"},
						"namespace":    {Type: "string"},
						"kind":         {Type: "string"},
						"resourceName": {Type: "string"},
						"dependsOn": {
							Type:      "array",
							XListType: new("set"),
							Items: &extv1.JSONSchemaPropsOrArray{
								Schema: &extv1.JSONSchemaProps{Type: "string"},
							},
						},
					},
					Required: []string{"apiVersion", "kind"},
				},
			},
			// Controllers should replace the entire resourceRefs array.
			XListType: new("atomic"),
		},
	}

	// Namespaced XRs don't get to reference composed resources in other
	// namespaces.
	if s == v1.CompositeResourceScopeNamespaced {
		props["resourceRefs"] = extv1.JSONSchemaProps{
			Type: "array",
			Items: &extv1.JSONSchemaPropsOrArray{
				Schema: &extv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]extv1.JSONSchemaProps{
						"apiVersion":   {Type: "string"},
						"name":         {Type: "string"},
						"kind":         {Type: "string"},
						"resourceName": {Type: "string"},
						"dependsOn": {
							Type:      "array",
							XListType: new("set"),
							Items: &extv1.JSONSchemaPropsOrArray{
								Schema: &extv1.JSONSchemaProps{Type: "string"},
							},
						},
					},
					Required: []string{"apiVersion", "kind"},
				},
			},
			// Controllers should replace the entire resourceRefs array.
			XListType: new("atomic"),
		}
	}

	// Legacy XRs have their Crossplane machinery fields directly under spec.
	// They also support referencing a claim, and writing a secret.
	if s == v1.CompositeResourceScopeLegacyCluster {
		props["claimRef"] = extv1.JSONSchemaProps{
			Type:     "object",
			Required: []string{"apiVersion", "kind", "namespace", "name"},
			Properties: map[string]extv1.JSONSchemaProps{
				"apiVersion": {Type: "string"},
				"kind":       {Type: "string"},
				"namespace":  {Type: "string"},
				"name":       {Type: "string"},
			},
		}

		props["writeConnectionSecretToRef"] = extv1.JSONSchemaProps{
			Type:     "object",
			Required: []string{"name", "namespace"},
			Properties: map[string]extv1.JSONSchemaProps{
				"name":      {Type: "string"},
				"namespace": {Type: "string"},
			},
		}

		return props
	}

	// Modern XRs nest their Crossplane machinery fields under spec.crossplane.
	return map[string]extv1.JSONSchemaProps{
		"crossplane": {
			Type:        "object",
			Description: "Configures how Crossplane will reconcile this composite resource",
			Properties:  props,
		},
	}
}

// CompositeResourceClaimSpecProps is a partial OpenAPIV3Schema for the spec
// fields that Crossplane expects to be present for all published infrastructure
// resources.
func CompositeResourceClaimSpecProps(defaultPol *xpv2.CompositeDeletePolicy) map[string]extv1.JSONSchemaProps {
	return map[string]extv1.JSONSchemaProps{
		"compositionRef": {
			Type:     "object",
			Required: []string{"name"},
			Properties: map[string]extv1.JSONSchemaProps{
				"name": {Type: "string"},
			},
		},
		"compositionSelector": {
			Type:     "object",
			Required: []string{"matchLabels"},
			Properties: map[string]extv1.JSONSchemaProps{
				"matchLabels": {
					Type: "object",
					AdditionalProperties: &extv1.JSONSchemaPropsOrBool{
						Allows: true,
						Schema: &extv1.JSONSchemaProps{Type: "string"},
					},
				},
			},
		},
		"compositionRevisionRef": {
			Type:     "object",
			Required: []string{"name"},
			Properties: map[string]extv1.JSONSchemaProps{
				"name": {Type: "string"},
			},
		},
		"compositionRevisionSelector": {
			Type:     "object",
			Required: []string{"matchLabels"},
			Properties: map[string]extv1.JSONSchemaProps{
				"matchLabels": {
					Type: "object",
					AdditionalProperties: &extv1.JSONSchemaPropsOrBool{
						Allows: true,
						Schema: &extv1.JSONSchemaProps{Type: "string"},
					},
				},
			},
		},
		"compositionUpdatePolicy": {
			Type: "string",
			Enum: []extv1.JSON{
				{Raw: []byte(`"Automatic"`)},
				{Raw: []byte(`"Manual"`)},
			},
		},
		"compositeDeletePolicy": {
			Type: "string",
			Enum: []extv1.JSON{
				{Raw: []byte(`"Background"`)},
				{Raw: []byte(`"Foreground"`)},
			},
			Default: func() *extv1.JSON {
				if defaultPol == nil {
					return nil
				}
				return &extv1.JSON{Raw: fmt.Appendf(nil, "\"%s\"", *defaultPol)}
			}(),
		},
		"resourceRef": {
			Type:     "object",
			Required: []string{"apiVersion", "kind", "name"},
			Properties: map[string]extv1.JSONSchemaProps{
				"apiVersion": {Type: "string"},
				"kind":       {Type: "string"},
				"name":       {Type: "string"},
			},
		},
		"writeConnectionSecretToRef": {
			Type:     "object",
			Required: []string{"name"},
			Properties: map[string]extv1.JSONSchemaProps{
				"name": {Type: "string"},
			},
		},
	}
}

// pendingResourcesProps is the schema for what the ordering graph is holding
// back: composed resources Crossplane will not create or delete yet, and why.
//
// A resource held back from creation has no entry in resourceRefs - a
// reference to an object that does not exist reads as an error rather than as
// waiting - so this is the only place it appears at all.
func pendingResourcesProps(namespaced bool) extv1.JSONSchemaProps {
	props := map[string]extv1.JSONSchemaProps{
		"apiVersion":   {Type: "string"},
		"kind":         {Type: "string"},
		"name":         {Type: "string"},
		"resourceName": {Type: "string"},
		"operation":    {Type: "string", Enum: []extv1.JSON{{Raw: []byte(`"Create"`)}, {Raw: []byte(`"Delete"`)}}},
		"reason":       {Type: "string"},
		"deadlocked":   {Type: "boolean"},
		"dependsOn": {
			Type:      "array",
			XListType: new("atomic"),
			Items: &extv1.JSONSchemaPropsOrArray{
				Schema: &extv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]extv1.JSONSchemaProps{
						"type": {Type: "string", Enum: []extv1.JSON{
							{Raw: []byte(`"ComposedResource"`)},
							{Raw: []byte(`"RequiredResource"`)},
						}},
						"name": {Type: "string"},
						"requirement": {
							Type: "object",
							Properties: map[string]extv1.JSONSchemaProps{
								"name":         {Type: "string"},
								"resourceName": {Type: "string"},
								"namespace":    {Type: "string"},
							},
							Required: []string{"name"},
						},
					},
				},
			},
		},
	}

	// A namespaced composite can only compose resources in its own namespace,
	// so there is no namespace to record.
	if !namespaced {
		props["namespace"] = extv1.JSONSchemaProps{Type: "string"}
	}

	return extv1.JSONSchemaProps{
		Type:      "array",
		XListType: new("atomic"),
		Items: &extv1.JSONSchemaPropsOrArray{
			Schema: &extv1.JSONSchemaProps{
				Type:       "object",
				Properties: props,
				Required:   []string{"apiVersion", "kind", "resourceName", "operation"},
			},
		},
	}
}

// crossplaneStatusProps is the schema for the Crossplane machinery a modern
// composite resource reports under status.crossplane.
func crossplaneStatusProps() extv1.JSONSchemaProps {
	return extv1.JSONSchemaProps{
		Type:        "object",
		Description: "Crossplane machinery state of this composite resource.",
		Properties: map[string]extv1.JSONSchemaProps{
			"deletionPolicy": {
				Type:        "string",
				Description: "The deletion policy Crossplane follows when this composite resource is deleted. Crossplane records it from the resource's Composition.",
				Enum: []extv1.JSON{
					{Raw: []byte(`"Background"`)},
					{Raw: []byte(`"Foreground"`)},
					{Raw: []byte(`"Pipeline"`)},
				},
			},
		},
	}
}

// CompositeResourceStatusProps is a partial OpenAPIV3Schema for the status
// fields that Crossplane expects to be present for all composite resources.
func CompositeResourceStatusProps(s v1.CompositeResourceScope) map[string]extv1.JSONSchemaProps {
	props := map[string]extv1.JSONSchemaProps{
		"conditions": {
			Description: "Conditions of the resource.",
			Type:        "array",
			XListMapKeys: []string{
				"type",
			},
			XListType: new("map"),
			Items: &extv1.JSONSchemaPropsOrArray{
				Schema: &extv1.JSONSchemaProps{
					Type:     "object",
					Required: []string{"lastTransitionTime", "reason", "status", "type"},
					Properties: map[string]extv1.JSONSchemaProps{
						"lastTransitionTime": {Type: "string", Format: "date-time"},
						"message":            {Type: "string"},
						"reason":             {Type: "string"},
						"status":             {Type: "string"},
						"type":               {Type: "string"},
						"observedGeneration": {Type: "integer", Format: "int64"},
					},
				},
			},
		},
	}

	switch s {
	case v1.CompositeResourceScopeNamespaced, v1.CompositeResourceScopeCluster:
		// Modern XRs don't have connection details or support claims. They
		// report Crossplane machinery under status.crossplane, the way they
		// configure it under spec.crossplane: the deletion policy they
		// recorded, and what ordering is holding back.
		c := crossplaneStatusProps()
		c.Properties["pendingResources"] = pendingResourcesProps(s == v1.CompositeResourceScopeNamespaced)
		props["crossplane"] = c
	case v1.CompositeResourceScopeLegacyCluster:
		// Legacy XRs keep their machinery at the top of status, as they do in
		// spec.
		props["pendingResources"] = pendingResourcesProps(false)

		// Legacy XRs don't use status.crossplane, and support claims.
		props["connectionDetails"] = extv1.JSONSchemaProps{
			Type: "object",
			Properties: map[string]extv1.JSONSchemaProps{
				"lastPublishedTime": {Type: "string", Format: "date-time"},
			},
		}
		props["claimConditionTypes"] = extv1.JSONSchemaProps{
			Type:      "array",
			XListType: new("set"),
			Items: &extv1.JSONSchemaPropsOrArray{
				Schema: &extv1.JSONSchemaProps{
					Type: "string",
				},
			},
		}
	}

	return props
}

// CompositeResourcePrinterColumns returns the set of default printer columns
// that should exist in all generated composite resource CRDs.
func CompositeResourcePrinterColumns(s v1.CompositeResourceScope) []extv1.CustomResourceColumnDefinition {
	cols := []extv1.CustomResourceColumnDefinition{
		{
			Name:     "SYNCED",
			Type:     "string",
			JSONPath: ".status.conditions[?(@.type=='Synced')].status",
		},
		{
			Name:     "READY",
			Type:     "string",
			JSONPath: ".status.conditions[?(@.type=='Ready')].status",
		},
		{
			Name:     "RESPONSIVE",
			Type:     "string",
			JSONPath: ".status.conditions[?(@.type=='Responsive')].status",
		},
		{
			Name:     "COMPOSITION",
			Type:     "string",
			JSONPath: ".spec.crossplane.compositionRef.name",
		},
		{
			Name:     "COMPOSITIONREVISION",
			Type:     "string",
			JSONPath: ".spec.crossplane.compositionRevisionRef.name",
			Priority: 1,
		},
		{
			Name:     "AGE",
			Type:     "date",
			JSONPath: ".metadata.creationTimestamp",
		},
	}

	if s == v1.CompositeResourceScopeLegacyCluster {
		for i := range cols {
			if cols[i].Name == "COMPOSITION" {
				cols[i].JSONPath = ".spec.compositionRef.name"
			}

			if cols[i].Name == "COMPOSITIONREVISION" {
				cols[i].JSONPath = ".spec.compositionRevisionRef.name"
			}
		}
	}

	return cols
}

// CompositeResourceClaimPrinterColumns returns the set of default printer
// columns that should exist in all generated composite resource claim CRDs.
func CompositeResourceClaimPrinterColumns() []extv1.CustomResourceColumnDefinition {
	return []extv1.CustomResourceColumnDefinition{
		{
			Name:     "SYNCED",
			Type:     "string",
			JSONPath: ".status.conditions[?(@.type=='Synced')].status",
		},
		{
			Name:     "READY",
			Type:     "string",
			JSONPath: ".status.conditions[?(@.type=='Ready')].status",
		},
		{
			Name:     "CONNECTION-SECRET",
			Type:     "string",
			JSONPath: ".spec.writeConnectionSecretToRef.name",
		},
		{
			Name:     "AGE",
			Type:     "date",
			JSONPath: ".metadata.creationTimestamp",
		},
	}
}

// GetPropFields returns the fields from a map of schema properties.
func GetPropFields(props map[string]extv1.JSONSchemaProps) []string {
	propFields := make([]string, len(props))

	i := 0
	for k := range props {
		propFields[i] = k
		i++
	}

	return propFields
}
