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
)

// An OpenAPITypeConverterProvider returns type converters built from the API
// server's OpenAPI v3 schema of a GroupVersion. It fetches only the requested
// GroupVersion, lazily on first use, and caches its converter.
//
// The OpenAPI v3 paths list each GroupVersion with a hash of its schema. The
// provider reads the paths at most once per TTL, or again when asked to refresh,
// and fetches a GroupVersion's schema again only if its hash changed. A changed
// CRD, for example a list that changed from atomic to map, is therefore picked
// up within one TTL. A kind missing from a GroupVersion whose hash didn't change
// is an error, without fetching the schema again.
//
// Concurrent calls share one read of the paths and one fetch per GroupVersion,
// and different GroupVersions are fetched concurrently. Reads run detached from
// the callers' contexts, with their own timeout, so a caller that gives up
// doesn't fail the others. Failed reads are not cached.
type OpenAPITypeConverterProvider struct {
	client openapi.ClientWithContext
	ttl    time.Duration

	mu    sync.Mutex
	gen   uint64
	paths *pathsEntry
	cache map[schema.GroupVersion]*tcEntry
}

// A pathsEntry is the result of one read of the OpenAPI v3 paths. paths and err
// are set before done is closed.
type pathsEntry struct {
	done    chan struct{}
	gen     uint64
	started time.Time
	paths   map[string]openapi.GroupVersionWithContext
	err     error
}

// A tcEntry is the result of one fetch of a GroupVersion's type converter, from
// the schema at url in the paths read gen. tc, kinds and err are set before done
// is closed.
type tcEntry struct {
	done  chan struct{}
	url   string
	gen   uint64
	tc    managedfields.TypeConverter
	kinds map[schema.GroupVersionKind]bool
	err   error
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

// NewOpenAPITypeConverterProvider returns a TypeConverterProvider backed by the
// supplied OpenAPI v3 client. It makes no calls until first used.
func NewOpenAPITypeConverterProvider(c openapi.Client, o ...OpenAPITypeConverterProviderOption) *OpenAPITypeConverterProvider {
	p := &OpenAPITypeConverterProvider{client: openapi.ToClientWithContext(c), ttl: defaultSchemaTTL, cache: map[schema.GroupVersion]*tcEntry{}}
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
	pe, err := p.readPaths(ctx, refresh)
	if err != nil {
		return nil, err
	}

	gv := gvk.GroupVersion()

	key := "apis/" + gv.Group + "/" + gv.Version
	if gv.Group == "" {
		key = "api/" + gv.Version
	}

	g, ok := pe.paths[key]
	if !ok {
		return nil, errors.Errorf(errFmtNoOpenAPIPath, gv.String())
	}

	e, err := p.entry(ctx, gv, g, pe.gen)
	if err != nil {
		return nil, err
	}

	if !e.kinds[gvk] {
		return nil, errors.Errorf(errFmtNoKind, gvk.String())
	}

	return e.tc, nil
}

// readPaths returns the completed read of the OpenAPI v3 paths. It reads them
// again if the last read started more than the TTL ago, or if refresh is set
// and the last read started before this call.
func (p *OpenAPITypeConverterProvider) readPaths(ctx context.Context, refresh bool) (*pathsEntry, error) {
	called := time.Now()

	p.mu.Lock()
	e := p.paths
	if e == nil || called.Sub(e.started) >= p.ttl || (refresh && e.started.Before(called)) {
		p.gen++
		e = &pathsEntry{done: make(chan struct{}), gen: p.gen, started: time.Now()}
		p.paths = e

		go func() {
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openAPIFetchTimeout)
			defer cancel()

			e.paths, e.err = p.client.PathsWithContext(fctx)
			if e.err != nil {
				e.err = errors.Wrap(e.err, errGetOpenAPIPaths)

				// Don't cache the error; the next call reads again.
				p.mu.Lock()
				if p.paths == e {
					p.paths = nil
				}
				p.mu.Unlock()
			}

			close(e.done)
		}()
	}
	p.mu.Unlock()

	select {
	case <-e.done:
		return e, e.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// entry returns the completed cache entry for the supplied GroupVersion,
// fetching its schema from g if it isn't cached at g's URL, which includes the
// schema's hash. A cached entry from a later read of the paths than gen is kept,
// so a caller holding older paths doesn't replace a newer schema.
func (p *OpenAPITypeConverterProvider) entry(ctx context.Context, gv schema.GroupVersion, g openapi.GroupVersionWithContext, gen uint64) (*tcEntry, error) {
	url := g.ServerRelativeURL()

	p.mu.Lock()
	e, ok := p.cache[gv]
	if !ok || (e.url != url && gen > e.gen) {
		e = &tcEntry{done: make(chan struct{}), url: url, gen: gen}
		p.cache[gv] = e

		go func() {
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openAPIFetchTimeout)
			defer cancel()

			e.tc, e.kinds, e.err = fetch(fctx, g)
			if e.err != nil {
				// Don't cache the error; the next call fetches again.
				p.mu.Lock()
				if p.cache[gv] == e {
					delete(p.cache, gv)
				}
				p.mu.Unlock()
			}

			close(e.done)
		}()
	}
	p.mu.Unlock()

	select {
	case <-e.done:
		return e, e.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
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
