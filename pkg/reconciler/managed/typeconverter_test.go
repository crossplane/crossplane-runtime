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
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"
	"k8s.io/client-go/openapi/openapitest"
	"k8s.io/client-go/rest"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
)

var testGV = schema.GroupVersion{Group: "example.org", Version: "v1"}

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

	type want struct {
		calls int
		err   bool
	}

	cases := map[string]struct {
		reason string
		client func() *openapitest.FakeClient
		gv     schema.GroupVersion
		gets   int
		want   want
	}{
		"CacheHit": {
			reason: "A converter should be fetched once per GroupVersion.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI(testOpenAPISpec, nil) },
			gv:     testGV,
			gets:   2,
			want:   want{calls: 1},
		},
		"ErrorNotCached": {
			reason: "A failed fetch should be retried on the next call.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI("", errBoom) },
			gv:     testGV,
			gets:   2,
			want:   want{calls: 2, err: true},
		},
		"UnknownGroupVersion": {
			reason: "A GroupVersion without an OpenAPI path should be an error.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI(testOpenAPISpec, nil) },
			gv:     schema.GroupVersion{Group: "other.org", Version: "v1"},
			gets:   1,
			want:   want{calls: 1, err: true},
		},
		"BadSchema": {
			reason: "An unparseable schema should be an error.",
			client: func() *openapitest.FakeClient { return fakeOpenAPI("{not json", nil) },
			gv:     testGV,
			gets:   1,
			want:   want{calls: 1, err: true},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := &countingClient{Client: tc.client()}
			p := NewOpenAPITypeConverterProvider(c)

			for range tc.gets {
				tconv, err := p.TypeConverterFor(context.Background(), tc.gv)
				if (err != nil) != tc.want.err {
					t.Fatalf("\n%s\nTypeConverterFor(...): want error %t, got %v", tc.reason, tc.want.err, err)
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
		if p := typeConverterProviderFor(&fake.Manager{}); p != nil {
			t.Errorf("typeConverterProviderFor(...): want nil provider for a nil config, got %v", p)
		}

		mr := defaultMRManaged(&fake.Manager{Client: &test.MockClient{}, Scheme: runtime.NewScheme()}, &fake.ModernManaged{})
		if r, ok := mr.ReferenceResolver.(*APISimpleReferenceResolver); !ok || r.types != nil {
			t.Errorf("defaultMRManaged(...): want a resolver without a provider, got %#v", mr.ReferenceResolver)
		}
	})

	t.Run("SharedPerConfig", func(t *testing.T) {
		cfg := &rest.Config{Host: "https://example.org"}
		m := &fake.Manager{Client: &test.MockClient{}, Scheme: runtime.NewScheme(), Config: cfg}

		p1 := typeConverterProviderFor(m)
		if p1 == nil {
			t.Fatal("typeConverterProviderFor(...): want a provider for a valid config, got nil")
		}

		if p2 := typeConverterProviderFor(m); p1 != p2 {
			t.Errorf("typeConverterProviderFor(...): want one provider per config, got %p and %p", p1, p2)
		}

		other := &fake.Manager{Config: &rest.Config{Host: "https://example.org"}}
		if p3 := typeConverterProviderFor(other); p3 == p1 {
			t.Error("typeConverterProviderFor(...): want a distinct provider for a distinct config")
		}

		mr := defaultMRManaged(m, &fake.ModernManaged{})
		if r, ok := mr.ReferenceResolver.(*APISimpleReferenceResolver); !ok || r.types != p1 {
			t.Errorf("defaultMRManaged(...): want the shared provider, got %#v", mr.ReferenceResolver)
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
	fc.PathsMap["apis/other.org/v1"] = fc.PathsMap[testGVPath]
	c := &blockingClient{Client: fc, started: make(chan struct{}), release: make(chan struct{})}
	p := NewOpenAPITypeConverterProvider(c)

	slow := make(chan error, 1)

	go func() {
		_, err := p.TypeConverterFor(context.Background(), testGV)
		slow <- err
	}()

	<-c.started

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := p.TypeConverterFor(ctx, testGV); !errors.Is(err, context.Canceled) {
		t.Errorf("TypeConverterFor(...): want a waiter to honour its ctx, got %v", err)
	}

	if _, err := p.TypeConverterFor(context.Background(), schema.GroupVersion{Group: "other.org", Version: "v1"}); err != nil {
		t.Errorf("TypeConverterFor(...): want another GroupVersion fetched while one is blocked, got %v", err)
	}

	close(c.release)

	if err := <-slow; err != nil {
		t.Errorf("TypeConverterFor(...): %v", err)
	}
}
