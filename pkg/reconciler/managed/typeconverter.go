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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/client-go/openapi"
	"k8s.io/kube-openapi/pkg/spec3"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
)

const (
	errGetOpenAPIPaths    = "cannot get the OpenAPI v3 paths"
	errFmtNoOpenAPIPath   = "no OpenAPI v3 path for group version %q"
	errGetOpenAPISchema   = "cannot get the OpenAPI v3 schema"
	errParseOpenAPISchema = "cannot parse the OpenAPI v3 schema"
	errNoComponents       = "the OpenAPI v3 schema has no components"
	errNewTypeConverter   = "cannot build a type converter from the OpenAPI v3 schema"
	errFmtNoKind          = "no OpenAPI v3 schema for kind %q"
)

const (
	// defaultSchemaTTL is how long the provider uses the OpenAPI v3 paths
	// before reading them again to check for schema changes.
	defaultSchemaTTL = 1 * time.Minute

	// openAPIFetchTimeout bounds a read of the OpenAPI v3 paths or of a
	// GroupVersion's schema.
	openAPIFetchTimeout = 30 * time.Second

	// defaultMinSchemaRefresh is how soon after the last read of the OpenAPI
	// v3 paths a forced refresh may read them again.
	defaultMinSchemaRefresh = 1 * time.Second
)

// An OpenAPITypeConverterProvider returns type converters built from the API
// server's OpenAPI v3 schema of a GroupVersion. It fetches only the requested
// GroupVersion, lazily on first use, and caches its converter.
//
// The OpenAPI v3 paths list each GroupVersion with a hash of its schema. The
// provider reads the paths at most once per TTL, or again when asked to refresh,
// and fetches a GroupVersion's schema again only if its hash changed. A changed
// CRD, for example a list that changed from atomic to map, is therefore picked
// up within one TTL. A kind missing from a cached GroupVersion forces a refresh,
// so a CRD added to an existing group is picked up once the API server
// publishes it. A forced refresh reads the paths at most once per minimum
// refresh interval.
//
// If a read of the paths after the TTL fails, a GroupVersion that has a cached
// converter keeps using the last paths read successfully. A forced refresh, or
// a GroupVersion without a cached converter, returns the error.
//
// Concurrent calls share one read of the paths and one fetch per GroupVersion,
// and different GroupVersions are fetched concurrently. Reads run detached from
// the callers' contexts, with their own timeout, so a caller that gives up
// doesn't fail the others. Failed reads are not cached.
type OpenAPITypeConverterProvider struct {
	client     openapi.ClientWithContext
	ttl        time.Duration
	minRefresh time.Duration
	log        logging.Logger

	mu    sync.Mutex
	paths *pathsEntry
	good  map[string]openapi.GroupVersionWithContext
	cache map[schema.GroupVersion]*tcEntry
}

// A flight is one read run detached from its callers. v and err are set before
// done is closed.
type flight[T any] struct {
	done chan struct{}
	v    T
	err  error
}

// fly runs fn with its own timeout, detached from ctx, then calls settle with
// the completed flight before closing done.
func fly[T any](ctx context.Context, fn func(context.Context) (T, error), settle func(*flight[T])) *flight[T] {
	f := &flight[T]{done: make(chan struct{})}

	go func() {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openAPIFetchTimeout)
		defer cancel()

		f.v, f.err = fn(fctx)
		settle(f)
		close(f.done)
	}()

	return f
}

// wait returns the flight's result once it completes, or ctx's error if ctx is
// done first.
func (f *flight[T]) wait(ctx context.Context) (T, error) {
	select {
	case <-f.done:
		return f.v, f.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// A pathsEntry is one read of the OpenAPI v3 paths.
type pathsEntry struct {
	*flight[map[string]openapi.GroupVersionWithContext]

	started time.Time
}

// A converter is a GroupVersion's type converter and the kinds its schema
// describes.
type converter struct {
	tc    managedfields.TypeConverter
	kinds map[schema.GroupVersionKind]bool
}

// A tcEntry is one fetch of a GroupVersion's converter from the schema at url.
type tcEntry struct {
	*flight[converter]

	url string
}

// An OpenAPITypeConverterProviderOption configures an
// OpenAPITypeConverterProvider.
type OpenAPITypeConverterProviderOption func(*OpenAPITypeConverterProvider)

// WithSchemaTTL specifies how long the provider uses the OpenAPI v3 paths before
// reading them again to check for changed schemas. It bounds how long a changed
// CRD can be served with its old schema. The default is one minute.
func WithSchemaTTL(d time.Duration) OpenAPITypeConverterProviderOption {
	return func(p *OpenAPITypeConverterProvider) {
		p.ttl = d
	}
}

// WithMinSchemaRefreshInterval specifies how soon after the last read of the
// OpenAPI v3 paths a forced refresh may read them again. It bounds the reads
// caused by a kind that stays missing or an object that never matches its
// schema. The default is one second.
func WithMinSchemaRefreshInterval(d time.Duration) OpenAPITypeConverterProviderOption {
	return func(p *OpenAPITypeConverterProvider) {
		p.minRefresh = d
	}
}

// WithSchemaLogger specifies how the provider should log, e.g. when it keeps
// using the last paths read because a new read failed.
func WithSchemaLogger(l logging.Logger) OpenAPITypeConverterProviderOption {
	return func(p *OpenAPITypeConverterProvider) {
		p.log = l
	}
}

// NewOpenAPITypeConverterProvider returns a TypeConverterProvider backed by the
// supplied OpenAPI v3 client. It makes no calls until first used.
func NewOpenAPITypeConverterProvider(c openapi.Client, o ...OpenAPITypeConverterProviderOption) *OpenAPITypeConverterProvider {
	p := &OpenAPITypeConverterProvider{
		client:     openapi.ToClientWithContext(c),
		ttl:        defaultSchemaTTL,
		minRefresh: defaultMinSchemaRefresh,
		log:        logging.NewNopLogger(),
		cache:      map[schema.GroupVersion]*tcEntry{},
	}
	for _, fn := range o {
		fn(p)
	}

	return p
}

// TypeConverterFor returns the type converter for the supplied
// GroupVersionKind's GroupVersion. It returns an error if the GroupVersion's
// schema doesn't describe the kind.
func (p *OpenAPITypeConverterProvider) TypeConverterFor(ctx context.Context, gvk schema.GroupVersionKind) (managedfields.TypeConverter, error) {
	return p.typeConverterFor(ctx, gvk, false)
}

// RefreshTypeConverterFor is like TypeConverterFor, but first reads the OpenAPI
// v3 paths again even if the TTL hasn't passed, so a changed schema is fetched.
func (p *OpenAPITypeConverterProvider) RefreshTypeConverterFor(ctx context.Context, gvk schema.GroupVersionKind) (managedfields.TypeConverter, error) {
	return p.typeConverterFor(ctx, gvk, true)
}

func (p *OpenAPITypeConverterProvider) typeConverterFor(ctx context.Context, gvk schema.GroupVersionKind, refresh bool) (managedfields.TypeConverter, error) {
	gv := gvk.GroupVersion()

	paths, err := p.readPaths(ctx, refresh)
	if err != nil {
		p.mu.Lock()
		_, cached := p.cache[gv]
		good := p.good
		p.mu.Unlock()

		if refresh || !cached || good == nil {
			return nil, err
		}

		p.log.Debug("Cannot read the OpenAPI v3 paths; using the last paths read", "groupVersion", gv.String(), "error", err)
		paths = good
	}

	key := "apis/" + gv.Group + "/" + gv.Version
	if gv.Group == "" {
		key = "api/" + gv.Version
	}

	g, ok := paths[key]
	if !ok {
		if !refresh {
			// The GroupVersion may have been published after the last read.
			return p.typeConverterFor(ctx, gvk, true)
		}

		return nil, errors.Errorf(errFmtNoOpenAPIPath, gv.String())
	}

	c, err := p.converter(ctx, gv, g)
	if err != nil {
		return nil, err
	}

	if !c.kinds[gvk] {
		if !refresh {
			// The kind may be a CRD just added to the GroupVersion.
			return p.typeConverterFor(ctx, gvk, true)
		}

		return nil, errors.Errorf(errFmtNoKind, gvk.String())
	}

	return c.tc, nil
}

// readPaths returns the OpenAPI v3 paths. It reads them again if the last read
// started more than the TTL ago, or if refresh is set and the last read started
// at least the minimum refresh interval ago.
func (p *OpenAPITypeConverterProvider) readPaths(ctx context.Context, refresh bool) (map[string]openapi.GroupVersionWithContext, error) {
	p.mu.Lock()
	e := p.paths
	if age := time.Since(e.startedAt()); e == nil || age >= p.ttl || (refresh && age >= p.minRefresh) {
		e = &pathsEntry{started: time.Now()}
		e.flight = fly(ctx, func(ctx context.Context) (map[string]openapi.GroupVersionWithContext, error) {
			paths, err := p.client.PathsWithContext(ctx)
			return paths, errors.Wrap(err, errGetOpenAPIPaths)
		}, func(f *flight[map[string]openapi.GroupVersionWithContext]) {
			p.mu.Lock()
			defer p.mu.Unlock()

			switch {
			case f.err == nil:
				p.good = f.v
			case p.paths != nil && p.paths.flight == f:
				// Don't cache the error; the next call reads again.
				p.paths = nil
			}
		})
		p.paths = e
	}
	p.mu.Unlock()

	return e.wait(ctx)
}

// startedAt returns when the read started, or the zero time for no read.
func (e *pathsEntry) startedAt() time.Time {
	if e == nil {
		return time.Time{}
	}

	return e.started
}

// converter returns the converter for the supplied GroupVersion, fetching its
// schema from g if it isn't cached at g's URL, which includes the schema's hash.
func (p *OpenAPITypeConverterProvider) converter(ctx context.Context, gv schema.GroupVersion, g openapi.GroupVersionWithContext) (converter, error) {
	url := g.ServerRelativeURL()

	p.mu.Lock()
	e, ok := p.cache[gv]
	if !ok || e.url != url {
		e = &tcEntry{url: url}
		e.flight = fly(ctx, func(ctx context.Context) (converter, error) {
			tc, kinds, err := fetch(ctx, g)
			return converter{tc: tc, kinds: kinds}, err
		}, func(f *flight[converter]) {
			if f.err == nil {
				return
			}

			// Don't cache the error; the next call fetches again.
			p.mu.Lock()
			defer p.mu.Unlock()

			if c := p.cache[gv]; c != nil && c.flight == f {
				delete(p.cache, gv)
			}
		})
		p.cache[gv] = e
	}
	p.mu.Unlock()

	return e.wait(ctx)
}

func fetch(ctx context.Context, g openapi.GroupVersionWithContext) (managedfields.TypeConverter, map[schema.GroupVersionKind]bool, error) {
	b, err := g.SchemaWithContext(ctx, runtime.ContentTypeJSON)
	if err != nil {
		return nil, nil, errors.Wrap(err, errGetOpenAPISchema)
	}

	doc := &spec3.OpenAPI{}
	if err := json.Unmarshal(b, doc); err != nil {
		return nil, nil, errors.Wrap(err, errParseOpenAPISchema)
	}

	if doc.Components == nil {
		return nil, nil, errors.New(errNoComponents)
	}

	tc, err := managedfields.NewTypeConverter(doc.Components.Schemas, false)
	if err != nil {
		return nil, nil, errors.Wrap(err, errNewTypeConverter)
	}

	return tc, kindsOf(doc), nil
}

// kindsOf returns the kinds described by the component schemas of the supplied
// document, read from their x-kubernetes-group-version-kind extensions.
func kindsOf(doc *spec3.OpenAPI) map[schema.GroupVersionKind]bool {
	kinds := map[schema.GroupVersionKind]bool{}

	for _, s := range doc.Components.Schemas {
		var gvks []schema.GroupVersionKind
		if err := s.Extensions.GetObject("x-kubernetes-group-version-kind", &gvks); err != nil {
			continue
		}

		for _, gvk := range gvks {
			kinds[gvk] = true
		}
	}

	return kinds
}
