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
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"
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
          "initProvider": {"type": "object", "properties": {"aId": {"type": "string"}, "bId": {"type": "string"}}},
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

// testOpenAPISpecWithCID is testOpenAPISpec with the field
// spec.forProvider.cId, as if its CRD gained a field.
var testOpenAPISpecWithCID = strings.Replace(testOpenAPISpec, `"bId": {"type": "string"},
            "nested"`, `"bId": {"type": "string"},
            "cId": {"type": "string"},
            "nested"`, 1)

// testOpenAPISpecWithOther is testOpenAPISpec plus the kind Other.
var testOpenAPISpecWithOther = strings.Replace(testOpenAPISpec, `"components": {"schemas": {`, `"components": {"schemas": {
    "org.example.v1.Other": {
      "type": "object",
      "x-kubernetes-group-version-kind": [{"group": "example.org", "version": "v1", "kind": "Other"}],
      "properties": {"spec": {"type": "object"}}
    },`, 1)

// fakeClient is an OpenAPI v3 client serving one schema per path, each with a
// ServerRelativeURL that includes its hash. It counts reads of the paths and of
// the schemas.
type fakeClient struct {
	mu            sync.Mutex
	gvs           map[string]*fakeGV
	pathsErr      error
	paths, schema int
}

// A fakeGV is one GroupVersion served by a fakeClient. If started is set, the
// first read of its schema closes started and waits for release or for its
// context to be done.
type fakeGV struct {
	c    *fakeClient
	spec string
	url  string
	err  error

	started, release chan struct{}
	once             sync.Once
}

func fakeOpenAPI(spec string, err error) *fakeClient {
	c := &fakeClient{gvs: map[string]*fakeGV{}}
	c.serve(testGVPath, spec, "1", err)

	return c
}

// serve serves spec at path with the supplied hash.
func (c *fakeClient) serve(path, spec, hash string, err error) *fakeGV {
	c.mu.Lock()
	defer c.mu.Unlock()

	g := &fakeGV{c: c, spec: spec, url: "/openapi/v3/" + path + "?hash=" + hash, err: err}
	c.gvs[path] = g

	return g
}

func (c *fakeClient) calls() (paths, schema int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.paths, c.schema
}

func (c *fakeClient) Paths() (map[string]openapi.GroupVersion, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.paths++
	if c.pathsErr != nil {
		return nil, c.pathsErr
	}

	out := map[string]openapi.GroupVersion{}
	for k, g := range c.gvs {
		out[k] = g
	}

	return out, nil
}

func (g *fakeGV) Schema(contentType string) ([]byte, error) {
	return g.SchemaWithContext(context.Background(), contentType)
}

func (g *fakeGV) SchemaWithContext(ctx context.Context, _ string) ([]byte, error) {
	g.c.mu.Lock()
	g.c.schema++
	g.c.mu.Unlock()

	if g.started != nil {
		first := false
		g.once.Do(func() { first = true })

		if first {
			close(g.started)

			select {
			case <-g.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}

	return []byte(g.spec), g.err
}

func (g *fakeGV) ServerRelativeURL() string { return g.url }

func TestOpenAPITypeConverterProvider(t *testing.T) {
	errBoom := errors.New("boom")
	errBadJSON := json.Unmarshal([]byte("{not json"), &spec3.OpenAPI{})

	type want struct {
		paths  int
		schema int
		err    error
	}

	cases := map[string]struct {
		reason string
		client func() *fakeClient
		gvk    schema.GroupVersionKind
		gets   int
		want   want
	}{
		"CacheHit": {
			reason: "Within the TTL the paths and a GroupVersion's schema should be read once.",
			client: func() *fakeClient { return fakeOpenAPI(testOpenAPISpec, nil) },
			gvk:    testGVK,
			gets:   2,
			want:   want{paths: 1, schema: 1},
		},
		"SchemaErrorNotCached": {
			reason: "A failed schema fetch should be retried on the next call.",
			client: func() *fakeClient { return fakeOpenAPI("", errBoom) },
			gvk:    testGVK,
			gets:   2,
			want:   want{paths: 1, schema: 2, err: errors.Wrap(errBoom, errGetOpenAPISchema)},
		},
		"PathsErrorNotCached": {
			reason: "A failed read of the paths should be retried on the next call.",
			client: func() *fakeClient {
				c := fakeOpenAPI(testOpenAPISpec, nil)
				c.pathsErr = errBoom

				return c
			},
			gvk:  testGVK,
			gets: 2,
			want: want{paths: 2, err: errors.Wrap(errBoom, errGetOpenAPIPaths)},
		},
		"UnknownGroupVersion": {
			reason: "A GroupVersion without an OpenAPI path should be an error.",
			client: func() *fakeClient { return fakeOpenAPI(testOpenAPISpec, nil) },
			gvk:    schema.GroupVersionKind{Group: "other.org", Version: "v1", Kind: "Thing"},
			gets:   1,
			want:   want{paths: 1, err: errors.Errorf(errFmtNoOpenAPIPath, "other.org/v1")},
		},
		"BadSchema": {
			reason: "An unparseable schema should be an error.",
			client: func() *fakeClient { return fakeOpenAPI("{not json", nil) },
			gvk:    testGVK,
			gets:   1,
			want:   want{paths: 1, schema: 1, err: errors.Wrap(errBadJSON, errParseOpenAPISchema)},
		},
		"KindMissingSameHashNotRefetched": {
			reason: "A kind missing from a GroupVersion whose hash didn't change should be an error without fetching its schema again.",
			client: func() *fakeClient { return fakeOpenAPI(testOpenAPISpec, nil) },
			gvk:    testOther,
			gets:   2,
			want:   want{paths: 1, schema: 1, err: errors.Errorf(errFmtNoKind, testOther.String())},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := tc.client()
			p := NewOpenAPITypeConverterProvider(c)

			for range tc.gets {
				tconv, err := p.TypeConverterFor(context.Background(), tc.gvk)
				if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
					t.Fatalf("\n%s\nTypeConverterFor(...): -want error, +got error:\n%s", tc.reason, diff)
				}

				if err == nil && tconv == nil {
					t.Errorf("\n%s\nTypeConverterFor(...): got nil converter", tc.reason)
				}
			}

			paths, sch := c.calls()
			if diff := cmp.Diff(want{paths: tc.want.paths, schema: tc.want.schema}, want{paths: paths, schema: sch}, cmp.AllowUnexported(want{})); diff != "" {
				t.Errorf("\n%s\nreads of paths and schema: -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestOpenAPITypeConverterProviderRefresh(t *testing.T) {
	type args struct {
		ttl     time.Duration
		hash    string
		refresh bool
	}

	type want struct {
		paths  int
		schema int
		err    error
	}

	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"TTLExpiredHashChanged": {
			reason: "After the TTL a GroupVersion whose hash changed should be fetched again, picking up a changed CRD.",
			args:   args{ttl: 0, hash: "2"},
			want:   want{paths: 2, schema: 2},
		},
		"TTLExpiredHashUnchanged": {
			reason: "After the TTL a GroupVersion whose hash didn't change should not be fetched again.",
			args:   args{ttl: 0, hash: "1"},
			want:   want{paths: 3, schema: 1, err: errors.Errorf(errFmtNoKind, testOther.String())},
		},
		"WithinTTL": {
			reason: "Within the TTL and the minimum refresh interval a changed schema should not be picked up.",
			args:   args{ttl: time.Hour, hash: "2"},
			want:   want{paths: 1, schema: 1, err: errors.Errorf(errFmtNoKind, testOther.String())},
		},
		"ForcedRefreshHashChanged": {
			reason: "A forced refresh should read the paths within the TTL and fetch a GroupVersion whose hash changed.",
			args:   args{ttl: time.Hour, hash: "2", refresh: true},
			want:   want{paths: 2, schema: 2},
		},
		"ForcedRefreshHashUnchanged": {
			reason: "A forced refresh should not fetch a GroupVersion whose hash didn't change.",
			args:   args{ttl: time.Hour, hash: "1", refresh: true},
			want:   want{paths: 2, schema: 1, err: errors.Errorf(errFmtNoKind, testOther.String())},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := fakeOpenAPI(testOpenAPISpec, nil)
			// Only the explicitly forced refreshes skip the default minimum
			// refresh interval; WithinTTL relies on it.
			o := []OpenAPITypeConverterProviderOption{WithSchemaTTL(tc.args.ttl)}
			if tc.args.refresh {
				o = append(o, WithMinSchemaRefreshInterval(0))
			}

			p := NewOpenAPITypeConverterProvider(c, o...)

			if _, err := p.TypeConverterFor(context.Background(), testGVK); err != nil {
				t.Fatal(err)
			}

			// The CRD gains the kind Other, served at the supplied hash.
			c.serve(testGVPath, testOpenAPISpecWithOther, tc.args.hash, nil)

			get := p.TypeConverterFor
			if tc.args.refresh {
				get = p.RefreshTypeConverterFor
			}

			_, err := get(context.Background(), testOther)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nTypeConverterFor(...): -want error, +got error:\n%s", tc.reason, diff)
			}

			paths, sch := c.calls()
			if diff := cmp.Diff(want{paths: tc.want.paths, schema: tc.want.schema}, want{paths: paths, schema: sch}, cmp.AllowUnexported(want{})); diff != "" {
				t.Errorf("\n%s\nreads of paths and schema: -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestSharedTypeConverterProvider(t *testing.T) {
	t.Run("NilConfigErrors", func(t *testing.T) {
		_, err := SharedTypeConverterProvider(&fake.Manager{})
		if diff := cmp.Diff(errors.New(errNoRESTConfig), err, test.EquateErrors()); diff != "" {
			t.Errorf("SharedTypeConverterProvider(...): -want error, +got error:\n%s", diff)
		}

		r := defaultReferenceResolver(&fake.Manager{Client: &test.MockClient{}, Scheme: runtime.NewScheme()}, logging.NewNopLogger(), true)
		if r.types != nil {
			t.Errorf("defaultReferenceResolver(...): want a resolver without a provider, got %#v", r)
		}
	})

	t.Run("SharedPerConfig", func(t *testing.T) {
		cfg := &rest.Config{Host: "https://example.org"}
		m := &fake.Manager{Client: &test.MockClient{}, Scheme: runtime.NewScheme(), Config: cfg}

		p1, err := SharedTypeConverterProvider(m)
		if p1 == nil || err != nil {
			t.Fatalf("SharedTypeConverterProvider(...): want a provider for a valid config, got %v, %v", p1, err)
		}

		if p2, _ := SharedTypeConverterProvider(m); p1 != p2 {
			t.Errorf("SharedTypeConverterProvider(...): want one provider per config, got %p and %p", p1, p2)
		}

		other := &fake.Manager{Config: &rest.Config{Host: "https://example.org"}}
		if p3, _ := SharedTypeConverterProvider(other); p3 == p1 {
			t.Error("SharedTypeConverterProvider(...): want a distinct provider for a distinct config")
		}

		if r := defaultReferenceResolver(m, logging.NewNopLogger(), true); r.types != p1 || r.reader != m.GetAPIReader() {
			t.Errorf("defaultReferenceResolver(...): want the shared provider and the manager's API reader, got %#v", r)
		}

		if r := defaultReferenceResolver(m, logging.NewNopLogger(), false); r.types != nil {
			t.Errorf("defaultReferenceResolver(...): want no provider unless schema-aware, got %#v", r)
		}
	})

	t.Run("FirstLoggerWins", func(t *testing.T) {
		m := &fake.Manager{Client: &test.MockClient{}, Scheme: runtime.NewScheme(), Config: &rest.Config{Host: "https://example.org"}}
		first, second := logging.NewLogrLogger(logr.Discard().WithName("first")), logging.NewNopLogger()

		r := defaultReferenceResolver(m, first, true)
		defaultReferenceResolver(m, second, true)

		if p, ok := r.types.(*OpenAPITypeConverterProvider); !ok || p.log != first {
			t.Errorf("defaultReferenceResolver(...): want the shared provider to log to the first reconciler's logger, got %#v", r.types)
		}
	})

	t.Run("BadConfigErrors", func(t *testing.T) {
		m := &fake.Manager{Config: &rest.Config{Host: "https://example.org", ExecProvider: &clientcmdapi.ExecConfig{}, AuthProvider: &clientcmdapi.AuthProviderConfig{}}}
		if p, err := SharedTypeConverterProvider(m); p != nil || err == nil {
			t.Errorf("SharedTypeConverterProvider(...): want an error for an unusable config, got %v, %v", p, err)
		}
	})
}

// recordingLogger is a logger that can be compared by identity.
type recordingLogger struct{ logging.Logger }

func TestNewReconcilerReferenceResolver(t *testing.T) {
	gvk := resource.ManagedKind(fake.GVK(&fake.ModernManaged{}))

	type want struct {
		user        bool
		schemaAware bool
	}

	cases := map[string]struct {
		reason string
		config *rest.Config
		o      []ReconcilerOption
		want   want
	}{
		"DefaultDiffOnly": {
			reason: "Without WithSchemaAwareReferenceResolution the default resolver should apply only the changed fields.",
			config: &rest.Config{Host: "https://example.org"},
		},
		"SchemaAware": {
			reason: "WithSchemaAwareReferenceResolution should give the default resolver the shared provider and the API reader.",
			config: &rest.Config{Host: "https://example.org"},
			o:      []ReconcilerOption{WithSchemaAwareReferenceResolution()},
			want:   want{schemaAware: true},
		},
		"SchemaAwareNoConfigDiffOnly": {
			reason: "If the shared provider can't be built, the default resolver should apply only the changed fields.",
			o:      []ReconcilerOption{WithSchemaAwareReferenceResolution()},
		},
		"UserResolverKept": {
			reason: "WithSchemaAwareReferenceResolution should not override WithReferenceResolver.",
			config: &rest.Config{Host: "https://example.org"},
			o: []ReconcilerOption{
				WithReferenceResolver(ReferenceResolverFn(func(_ context.Context, _ resource.Managed) error { return nil })),
				WithSchemaAwareReferenceResolution(),
			},
			want: want{user: true},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			m := &fake.Manager{Client: &test.MockClient{}, Scheme: fake.SchemeWith(&fake.ModernManaged{}), Config: tc.config}
			l := &recordingLogger{Logger: logging.NewNopLogger()}

			r := NewReconciler(m, gvk, append([]ReconcilerOption{WithLogger(l)}, tc.o...)...)

			if _, ok := r.managed.ReferenceResolver.(ReferenceResolverFn); ok != tc.want.user {
				t.Fatalf("\n%s\nNewReconciler(...): want the supplied resolver kept: %t, got %#v", tc.reason, tc.want.user, r.managed.ReferenceResolver)
			}

			if tc.want.user {
				return
			}

			rr, ok := r.managed.ReferenceResolver.(*APISimpleReferenceResolver)
			if !ok || rr.log != l {
				t.Fatalf("\n%s\nNewReconciler(...): want the default resolver to use the reconciler's logger, got %#v", tc.reason, r.managed.ReferenceResolver)
			}

			if got := rr.types != nil && rr.reader == m.GetAPIReader(); got != tc.want.schemaAware {
				t.Errorf("\n%s\nNewReconciler(...): want a schema-aware resolver: %t, got %#v", tc.reason, tc.want.schemaAware, rr)
			}
		})
	}
}

func TestOpenAPITypeConverterProviderConcurrent(t *testing.T) {
	c := fakeOpenAPI(testOpenAPISpec, nil)
	c.serve("apis/other.org/v1", strings.ReplaceAll(testOpenAPISpec, `"group": "example.org"`, `"group": "other.org"`), "1", nil)

	blocked := c.gvs[testGVPath]
	blocked.started, blocked.release = make(chan struct{}), make(chan struct{})

	p := NewOpenAPITypeConverterProvider(c)

	// The first caller starts the fetch, then gives up.
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)

	go func() {
		_, err := p.TypeConverterFor(ctx, testGVK)
		first <- err
	}()

	<-blocked.started

	// A second caller waits on the same fetch.
	second := make(chan error, 1)

	go func() {
		_, err := p.TypeConverterFor(context.Background(), testGVK)
		second <- err
	}()

	cancel()

	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("TypeConverterFor(...): want the first caller to honour its ctx, got %v", err)
	}

	if _, err := p.TypeConverterFor(context.Background(), schema.GroupVersionKind{Group: "other.org", Version: "v1", Kind: "Thing"}); err != nil {
		t.Errorf("TypeConverterFor(...): want another GroupVersion fetched while one is blocked, got %v", err)
	}

	close(blocked.release)

	if err := <-second; err != nil {
		t.Errorf("TypeConverterFor(...): want a waiter unaffected by the first caller cancelling, got %v", err)
	}

	if _, sch := c.calls(); sch != 2 {
		t.Errorf("TypeConverterFor(...): want one shared fetch per GroupVersion, got %d schema reads", sch)
	}
}

func TestOpenAPITypeConverterProviderMissingKindRefreshes(t *testing.T) {
	c := fakeOpenAPI(testOpenAPISpec, nil)
	p := NewOpenAPITypeConverterProvider(c, WithSchemaTTL(time.Hour), WithMinSchemaRefreshInterval(0))

	if _, err := p.TypeConverterFor(context.Background(), testGVK); err != nil {
		t.Fatal(err)
	}

	// A CRD for the kind Other is added to the cached GroupVersion.
	c.serve(testGVPath, testOpenAPISpecWithOther, "2", nil)

	if _, err := p.TypeConverterFor(context.Background(), testOther); err != nil {
		t.Errorf("TypeConverterFor(...): want a kind added to a cached GroupVersion resolved within the TTL, got %v", err)
	}

	if paths, sch := c.calls(); paths != 2 || sch != 2 {
		t.Errorf("TypeConverterFor(...): want 2 reads of the paths and 2 of the schema, got %d and %d", paths, sch)
	}
}

func TestOpenAPITypeConverterProviderMissingGroupVersionRefreshes(t *testing.T) {
	c := &fakeClient{gvs: map[string]*fakeGV{}}
	c.serve("apis/other.org/v1", strings.ReplaceAll(testOpenAPISpec, `"group": "example.org"`, `"group": "other.org"`), "1", nil)
	p := NewOpenAPITypeConverterProvider(c, WithSchemaTTL(time.Hour), WithMinSchemaRefreshInterval(0))

	if _, err := p.TypeConverterFor(context.Background(), schema.GroupVersionKind{Group: "other.org", Version: "v1", Kind: "Thing"}); err != nil {
		t.Fatal(err)
	}

	// The first CRD of a new GroupVersion is published after the paths were read.
	c.serve(testGVPath, testOpenAPISpec, "1", nil)

	if _, err := p.TypeConverterFor(context.Background(), testGVK); err != nil {
		t.Errorf("TypeConverterFor(...): want a GroupVersion added after the paths were read resolved within the TTL, got %v", err)
	}

	if paths, _ := c.calls(); paths != 2 {
		t.Errorf("TypeConverterFor(...): want 2 reads of the paths, got %d", paths)
	}
}

func TestOpenAPITypeConverterProviderStalePaths(t *testing.T) {
	errBoom := errors.New("boom")
	c := fakeOpenAPI(testOpenAPISpec, nil)
	c.serve("apis/other.org/v1", strings.ReplaceAll(testOpenAPISpec, `"group": "example.org"`, `"group": "other.org"`), "1", nil)
	p := NewOpenAPITypeConverterProvider(c, WithSchemaTTL(0), WithMinSchemaRefreshInterval(0))

	if _, err := p.TypeConverterFor(context.Background(), testGVK); err != nil {
		t.Fatal(err)
	}

	c.mu.Lock()
	c.pathsErr = errBoom
	c.mu.Unlock()

	if _, err := p.TypeConverterFor(context.Background(), testGVK); err != nil {
		t.Errorf("TypeConverterFor(...): want a cached GroupVersion to use the last good paths after a failed read, got %v", err)
	}

	want := errors.Wrap(errBoom, errGetOpenAPIPaths)

	if _, err := p.RefreshTypeConverterFor(context.Background(), testGVK); !errors.Is(err, errBoom) {
		t.Errorf("RefreshTypeConverterFor(...): want %v, got %v", want, err)
	}

	if _, err := p.TypeConverterFor(context.Background(), schema.GroupVersionKind{Group: "other.org", Version: "v1", Kind: "Thing"}); !errors.Is(err, errBoom) {
		t.Errorf("TypeConverterFor(...): want %v for a GroupVersion without a cached converter, got %v", want, err)
	}
}

func TestOpenAPITypeConverterProviderMinRefresh(t *testing.T) {
	c := fakeOpenAPI(testOpenAPISpec, nil)
	p := NewOpenAPITypeConverterProvider(c, WithSchemaTTL(time.Hour), WithMinSchemaRefreshInterval(50*time.Millisecond))

	for range 3 {
		if _, err := p.RefreshTypeConverterFor(context.Background(), testGVK); err != nil {
			t.Fatal(err)
		}
	}

	if paths, _ := c.calls(); paths != 1 {
		t.Errorf("RefreshTypeConverterFor(...): want 1 read of the paths within the minimum refresh interval, got %d", paths)
	}

	time.Sleep(60 * time.Millisecond)

	if _, err := p.RefreshTypeConverterFor(context.Background(), testGVK); err != nil {
		t.Fatal(err)
	}

	if paths, _ := c.calls(); paths != 2 {
		t.Errorf("RefreshTypeConverterFor(...): want a second read of the paths after the minimum refresh interval, got %d", paths)
	}
}
