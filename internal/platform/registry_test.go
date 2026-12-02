package platform

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubModule struct {
	manifest Manifest
}

func (m stubModule) Dashboard(context.Context, Host) ([]DashboardCard, error) { return nil, nil }
func (m stubModule) Manifest() Manifest                                       { return m.manifest }
func (m stubModule) Mount(*http.ServeMux, Host)                               {}

func TestRegistrySortsAndRejectsConflicts(t *testing.T) {
	a := assert.New(t)
	r := require.New(t)

	registry, err := NewRegistry(
		stubModule{manifest: Manifest{ID: "later", Name: "Later", Order: 20, Path: "/later"}},
		stubModule{manifest: Manifest{ID: "first", Name: "First", Order: 10, Path: "/first"}},
	)
	r.NoError(err)
	a.Equal([]string{"first", "later"}, []string{registry.Manifests()[0].ID, registry.Manifests()[1].ID})

	err = registry.Register(stubModule{manifest: Manifest{ID: "first", Name: "Again", Path: "/again"}})
	a.EqualError(err, `module "first" already registered`)

	err = registry.Register(stubModule{manifest: Manifest{ID: "again", Name: "Again", Path: "/first"}})
	a.EqualError(err, `module path "/first" already registered`)
}

func TestRegistryValidatesRequiredMetadata(t *testing.T) {
	_, err := NewRegistry(stubModule{manifest: Manifest{Name: "Missing", Path: "/missing"}})
	require.EqualError(t, err, "module manifest requires id, name, and path")
}

func TestRegistryOrdersByOrderThenName(t *testing.T) {
	registry, err := NewRegistry(
		stubModule{manifest: Manifest{ID: "aardvark", Name: "Aardvark", Order: 20, Path: "/aardvark"}},
		stubModule{manifest: Manifest{ID: "beta", Name: "Beta", Order: 10, Path: "/beta"}},
		stubModule{manifest: Manifest{ID: "alpha", Name: "Alpha", Order: 10, Path: "/alpha"}},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha", "beta", "aardvark"}, manifestIDs(registry))
}

func TestRegistryKeepsRegistrationOrderForEqualKeys(t *testing.T) {
	registry, err := NewRegistry(
		stubModule{manifest: Manifest{ID: "first", Name: "Same", Order: 10, Path: "/first"}},
		stubModule{manifest: Manifest{ID: "second", Name: "Same", Order: 10, Path: "/second"}},
		stubModule{manifest: Manifest{ID: "third", Name: "Same", Order: 10, Path: "/third"}},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"first", "second", "third"}, manifestIDs(registry))
}

func TestRegistryDuplicatePrecedence(t *testing.T) {
	registry, err := NewRegistry(
		stubModule{manifest: Manifest{ID: "first", Name: "First", Order: 10, Path: "/first"}},
		stubModule{manifest: Manifest{ID: "second", Name: "Second", Order: 20, Path: "/second"}},
	)
	require.NoError(t, err)

	// One entry conflicts on both keys: its ID error wins over its path error.
	err = registry.Register(stubModule{manifest: Manifest{ID: "first", Name: "Again", Path: "/first"}})
	require.EqualError(t, err, `module "first" already registered`)

	// The first registered entry's path conflict wins before the later ID.
	err = registry.Register(stubModule{manifest: Manifest{ID: "second", Name: "Again", Path: "/first"}})
	require.EqualError(t, err, `module path "/first" already registered`)
}

func manifestIDs(registry *Registry) []string {
	manifests := registry.Manifests()
	ids := make([]string, 0, len(manifests))
	for _, manifest := range manifests {
		ids = append(ids, manifest.ID)
	}
	return ids
}
