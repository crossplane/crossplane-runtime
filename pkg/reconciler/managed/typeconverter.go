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
)

// An OpenAPITypeConverterProvider returns type converters built from the API
// server's OpenAPI v3 schema of a GroupVersion. It fetches only the requested
// GroupVersion, lazily on first use, and caches the converter for the lifetime
// of the process. Different GroupVersions are fetched concurrently, and
// concurrent calls for one GroupVersion share a single fetch. Failed fetches
// are not cached. A CRD schema change while the
// provider runs keeps the old list and map semantics until restart; providers
// are restarted when their CRDs are upgraded.
type OpenAPITypeConverterProvider struct {
	client openapi.ClientWithContext

	mu    sync.Mutex
	cache map[schema.GroupVersion]*tcEntry
}

// A tcEntry is the result of one fetch of a GroupVersion's type converter.
// tc and err are set before done is closed.
type tcEntry struct {
	done chan struct{}
	tc   managedfields.TypeConverter
	err  error
}

// NewOpenAPITypeConverterProvider returns a TypeConverterProvider backed by the
// supplied OpenAPI v3 client. It makes no calls until first used.
func NewOpenAPITypeConverterProvider(c openapi.Client) *OpenAPITypeConverterProvider {
	return &OpenAPITypeConverterProvider{client: openapi.ToClientWithContext(c), cache: map[schema.GroupVersion]*tcEntry{}}
}

// TypeConverterFor returns the type converter for the supplied GroupVersion.
func (p *OpenAPITypeConverterProvider) TypeConverterFor(ctx context.Context, gv schema.GroupVersion) (managedfields.TypeConverter, error) {
	p.mu.Lock()
	e, ok := p.cache[gv]
	if !ok {
		e = &tcEntry{done: make(chan struct{})}
		p.cache[gv] = e
	}
	p.mu.Unlock()

	if !ok {
		e.tc, e.err = p.fetch(ctx, gv)
		if e.err != nil {
			// Don't cache the error; the next call fetches again.
			p.mu.Lock()
			delete(p.cache, gv)
			p.mu.Unlock()
		}

		close(e.done)
	}

	select {
	case <-e.done:
		return e.tc, e.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *OpenAPITypeConverterProvider) fetch(ctx context.Context, gv schema.GroupVersion) (managedfields.TypeConverter, error) {
	paths, err := p.client.PathsWithContext(ctx)
	if err != nil {
		return nil, errors.Wrap(err, errGetOpenAPIPaths)
	}

	key := "apis/" + gv.Group + "/" + gv.Version
	if gv.Group == "" {
		key = "api/" + gv.Version
	}

	g, ok := paths[key]
	if !ok {
		return nil, errors.Errorf(errFmtNoOpenAPIPath, gv.String())
	}

	b, err := g.SchemaWithContext(ctx, runtime.ContentTypeJSON)
	if err != nil {
		return nil, errors.Wrap(err, errGetOpenAPISchema)
	}

	doc := &spec3.OpenAPI{}
	if err := json.Unmarshal(b, doc); err != nil {
		return nil, errors.Wrap(err, errParseOpenAPISchema)
	}

	if doc.Components == nil {
		return nil, errors.New(errNoComponents)
	}

	tc, err := managedfields.NewTypeConverter(doc.Components.Schemas, false)

	return tc, errors.Wrap(err, errNewTypeConverter)
}
