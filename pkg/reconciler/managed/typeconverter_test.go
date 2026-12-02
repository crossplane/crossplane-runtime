/*
Copyright 2026 The Crossplane Authors.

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
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"
	"k8s.io/client-go/openapi/openapitest"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/kube-openapi/pkg/spec3"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
)

var (
	testGV    = schema.GroupVersion{Group: "example.org", Version: "v1"}
	testGVK   = testGV.WithKind("Thing")
	testOther = testGV.WithKind("Other")
)

const testGVPath = "apis/example.org/v1"

// testOpenAPISpec is an OpenAPI v3 document for example.org/v1 Thing, with
// atomic, set and map lists.
const testOpenAPISpec = `{
  "openapi": "3.0.0",
  "info": {"title": "test", "version": "v1"},
  "paths": {},
  "components": {"schemas": {
    "org.example.v1.Thing": {
      "type": "object",
      "x-kubernetes-group-version-kind": [{"group": "example.org", "version": "v1", "kind": "Thing"}],
      "properties": {
        "apiVersion": {"type": "string"},
        "kind": {"type": "string"},
        "metadata": {"type": "object", "x-kubernetes-preserve-unknown-fields": true},
        "status": {"type": "object", "x-kubernetes-preserve-unknown-fields": true},
        "spec": {"type": "object", "properties": {
          "forProvider": {"type": "object", "properties": {
            "aId": {"type": "string"},
            "bId": {"type": "string"},
            "nested": {"type": "object", "properties": {"x": {"type": "string"}, "y": {"type": "string"}}},
            "ids": {"type": "array", "x-kubernetes-list-type": "set", "items": {"type": "string"}},
            "tags": {"type": "array", "x-kubernetes-list-type": "atomic", "items": {"type": "string"}},
            "vpcConfig": {
              "type": "array",
              "x-kubernetes-list-type": "map",
              "x-kubernetes-list-map-keys": ["index"],
              "items": {"type": "object", "required": ["index"], "properties": {
                "index": {"type": "string"},
                "subnetIds": {"type": "array", "x-kubernetes-list-type": "set", "items": {"type": "string"}},
                "endpointPublicAccess": {"type": "boolean"}
              }}
            },
            "sgs": {
              "type": "array",
              "x-kubernetes-list-type": "map",
              "x-kubernetes-list-map-keys": ["id"],
              "items": {"type": "object", "required": ["id"], "properties": {"id": {"type": "string"}, "name": {"type": "string"}}}
            }
          }}
        }}
      }
    }
  }}
}`

// testOpenAPISpecWithOther is testOpenAPISpec plus the kind Other.
var testOpenAPISpecWithOther = strings.Replace(testOpenAPISpec, `"components": {"schemas": {`, `"components": {"schemas": {
    "org.example.v1.Other": {
      "type": "object",
      "x-kubernetes-group-version-kind": [{"group": "example.org", "version": "v1", "kind": "Other"}],
      "properties": {"spec": {"type": "object"}}
    },`, 1)

// countingClient counts calls to Paths.
type countingClient struct {
	openapi.Client
	calls int
}

func (c *countingClient) Paths() (map[string]openapi.GroupVersion, error) {
	c.calls++
	return c.Client.Paths()
}

func fakeOpenAPI(spec string, err error) *openapitest.FakeClient {
	c := openapitest.NewFakeClient()
	c.PathsMap[testGVPath] = openapitest.FakeGroupVersion{GVSpec: []byte(spec), ForcedErr: err}

	return c
}

func TestOpenAPITypeConverterProvider(t *testing.T) {
	errBoom := errors.New("boom")
	errBadJSON := json.Unmarshal([]byte("{not json"), &spec3.OpenAPI{})

	type want struct {
		calls int
		err   error
	}

	cases := map[string]struct {
		reason string
		client func() *openapitest.FakeClient
		// update, if set, changes the served schema after the first get.
		update string
		gvk    schema.GroupVersionKind
		gets   int
		want   want
	}{
		"CacheHit": {
			reason: "A converter should be fetched once per GroupVersion.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI(testOpenAPISpec, nil) },
			gvk:    testGVK,
			gets:   2,
			want:   want{calls: 1},
		},
		"ErrorNotCached": {
			reason: "A failed fetch should be retried on the next call.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI("", errBoom) },
			gvk:    testGVK,
			gets:   2,
			want:   want{calls: 2, err: errors.Wrap(errBoom, errGetOpenAPISchema)},
		},
		"UnknownGroupVersion": {
			reason: "A GroupVersion without an OpenAPI path should be an error.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI(testOpenAPISpec, nil) },
			gvk:    schema.GroupVersionKind{Group: "other.org", Version: "v1", Kind: "Thing"},
			gets:   1,
			want:   want{calls: 1, err: errors.Errorf(errFmtNoOpenAPIPath, "other.org/v1")},
		},
		"BadSchema": {
			reason: "An unparseable schema should be an error.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI("{not json", nil) },
			gvk:    testGVK,
			gets:   1,
			want:   want{calls: 1, err: errors.Wrap(errBadJSON, errParseOpenAPISchema)},
		},
		"KindServedLaterRefetched": {
			reason: "A kind missing from the cached GroupVersion but present on refetch should succeed.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI(testOpenAPISpec, nil) },
			update: testOpenAPISpecWithOther,
			gvk:    testOther,
			gets:   1,
			want:   want{calls: 2},
		},
		"KindStillMissingErrors": {
			reason: "A kind missing from the GroupVersion even after a refetch should be an error.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI(testOpenAPISpec, nil) },
			gvk:    testOther,
			gets:   1,
			want:   want{calls: 2, err: errors.Errorf(errFmtNoKind, testOther.String())},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fc := tc.client()
			c := &countingClient{Client: fc}
			p := NewOpenAPITypeConverterProvider(c)

			if tc.update != "" {
				// Cache the GroupVersion as first served, then serve the update.
				if _, err := p.TypeConverterFor(context.Background(), testGVK); err != nil {
					t.Fatal(err)
				}

				fc.PathsMap[testGVPath] = openapitest.FakeGroupVersion{GVSpec: []byte(tc.update)}
			}

			for range tc.gets {
				tconv, err := p.TypeConverterFor(context.Background(), tc.gvk)
				if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
					t.Fatalf("\n%s\nTypeConverterFor(...): -want error, +got error:\n%s", tc.reason, diff)
				}

				if err == nil && tconv == nil {
					t.Errorf("\n%s\nTypeConverterFor(...): got nil converter", tc.reason)
				}
			}

			if diff := cmp.Diff(tc.want.calls, c.calls); diff != "" {
				t.Errorf("\n%s\nPaths calls: -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestTypeConverterProviderFor(t *testing.T) {
	t.Run("NilConfig", func(t *testing.T) {
		if p, err := typeConverterProviderFor(&fake.Manager{}); p != nil || err != nil {
			t.Errorf("typeConverterProviderFor(...): want nil provider and error for a nil config, got %v, %v", p, err)
		}

		r := defaultReferenceResolver(&fake.Manager{Client: &test.MockClient{}, Scheme: runtime.NewScheme()}, logging.NewNopLogger())
		if r.types != nil {
			t.Errorf("defaultReferenceResolver(...): want a resolver without a provider, got %#v", r)
		}
	})

	t.Run("SharedPerConfig", func(t *testing.T) {
		cfg := &rest.Config{Host: "https://example.org"}
		m := &fake.Manager{Client: &test.MockClient{}, Scheme: runtime.NewScheme(), Config: cfg}

		p1, err := typeConverterProviderFor(m)
		if p1 == nil || err != nil {
			t.Fatal("typeConverterProviderFor(...): want a provider for a valid config, got nil")
		}

		if p2, _ := typeConverterProviderFor(m); p1 != p2 {
			t.Errorf("typeConverterProviderFor(...): want one provider per config, got %p and %p", p1, p2)
		}

		other := &fake.Manager{Config: &rest.Config{Host: "https://example.org"}}
		if p3, _ := typeConverterProviderFor(other); p3 == p1 {
			t.Error("typeConverterProviderFor(...): want a distinct provider for a distinct config")
		}

		if r := defaultReferenceResolver(m, logging.NewNopLogger()); r.types != p1 {
			t.Errorf("defaultReferenceResolver(...): want the shared provider, got %#v", r)
		}
	})

	t.Run("BadConfigErrors", func(t *testing.T) {
		m := &fake.Manager{Config: &rest.Config{Host: "https://example.org", ExecProvider: &clientcmdapi.ExecConfig{}, AuthProvider: &clientcmdapi.AuthProviderConfig{}}}
		if p, err := typeConverterProviderFor(m); p != nil || err == nil {
			t.Errorf("typeConverterProviderFor(...): want an error for an unusable config, got %v, %v", p, err)
		}
	})
}

// recordingLogger is a logger that can be compared by identity.
type recordingLogger struct{ logging.Logger }

func TestNewReconcilerReferenceResolver(t *testing.T) {
	m := &fake.Manager{Client: &test.MockClient{}, Scheme: fake.SchemeWith(&fake.ModernManaged{})}
	gvk := resource.ManagedKind(fake.GVK(&fake.ModernManaged{}))

	t.Run("DefaultGetsReconcilerLogger", func(t *testing.T) {
		l := &recordingLogger{Logger: logging.NewNopLogger()}

		r := NewReconciler(m, gvk, WithLogger(l))
		if rr, ok := r.managed.ReferenceResolver.(*APISimpleReferenceResolver); !ok || rr.log != l {
			t.Errorf("NewReconciler(...): want the default resolver to use the reconciler's logger, got %#v", r.managed.ReferenceResolver)
		}
	})

	t.Run("UserResolverKept", func(t *testing.T) {
		rr := ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })

		r := NewReconciler(m, gvk, WithLogger(logging.NewNopLogger()), WithReferenceResolver(rr))
		if _, ok := r.managed.ReferenceResolver.(ReferenceResolverFn); !ok {
			t.Errorf("NewReconciler(...): want the supplied resolver kept, got %#v", r.managed.ReferenceResolver)
		}
	})
}

// blockingClient blocks the first call to Paths until release is closed.
type blockingClient struct {
	openapi.Client

	started, release chan struct{}
	once             sync.Once
}

func (c *blockingClient) Paths() (map[string]openapi.GroupVersion, error) {
	first := false
	c.once.Do(func() { first = true })

	if first {
		close(c.started)
		<-c.release
	}

	return c.Client.Paths()
}

func TestOpenAPITypeConverterProviderConcurrent(t *testing.T) {
	fc := fakeOpenAPI(testOpenAPISpec, nil)
	fc.PathsMap["apis/other.org/v1"] = openapitest.FakeGroupVersion{GVSpec: []byte(strings.ReplaceAll(testOpenAPISpec, `"group": "example.org"`, `"group": "other.org"`))}
	c := &blockingClient{Client: fc, started: make(chan struct{}), release: make(chan struct{})}
	p := NewOpenAPITypeConverterProvider(c)

	slow := make(chan error, 1)

	go func() {
		_, err := p.TypeConverterFor(context.Background(), testGVK)
		slow <- err
	}()

	<-c.started

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := p.TypeConverterFor(ctx, testGVK); !errors.Is(err, context.Canceled) {
		t.Errorf("TypeConverterFor(...): want a waiter to honour its ctx, got %v", err)
	}

	if _, err := p.TypeConverterFor(context.Background(), schema.GroupVersionKind{Group: "other.org", Version: "v1", Kind: "Thing"}); err != nil {
		t.Errorf("TypeConverterFor(...): want another GroupVersion fetched while one is blocked, got %v", err)
	}

	close(c.release)

	if err := <-slow; err != nil {
		t.Errorf("TypeConverterFor(...): %v", err)
	}
}
