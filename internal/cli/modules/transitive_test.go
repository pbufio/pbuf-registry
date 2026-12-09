package modules

import (
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/pbufio/pbuf-registry/gen/pbuf-registry/v1"
	"github.com/pbufio/pbuf-registry/internal/cli/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func protoFile(name string, imports ...string) *v1.ProtoFile {
	content := "syntax = \"proto3\";\n"
	for _, imp := range imports {
		content += "import \"" + imp + "\";\n"
	}
	return &v1.ProtoFile{Filename: name, Content: content}
}

func TestProtoImports(t *testing.T) {
	content := `syntax = "proto3"; import "a/b.proto";
  import public 'c/d.proto' ;
import weak "e/./f.proto"; import "g/h.proto";
// import "line/comment.proto";
/* import "block/comment.proto";
   import "block/comment2.proto"; */
option java_package = "see http://example.com/* not a comment";
import "after/string.proto";
`
	imports, err := protoImports("x.proto", content)
	require.NoError(t, err)
	assert.Equal(t, []string{"a/b.proto", "c/d.proto", "e/f.proto", "g/h.proto", "after/string.proto"}, imports)
}

func TestProtoImportsEditionsAndInvalidFiles(t *testing.T) {
	editions := `edition = "2023";
import "a/b.proto";
message M { string s = 1 [features.field_presence = IMPLICIT]; }
`
	imports, err := protoImports("editions.proto", editions)
	require.NoError(t, err)
	assert.Equal(t, []string{"a/b.proto"}, imports)

	broken := `syntax = "proto3";
import "a/b.proto";
message M { this is not valid }
`
	_, err = protoImports("broken.proto", broken)
	require.Error(t, err)
}

// newTransitiveFixture models a consumer that depends on org/api. org/api exports
// api.proto, which imports org/types; org/types imports org/units. org/api also
// lists org/server-only in its pbuf.yaml (for its own server-side needs), and
// org/server-only depends on org/server-only-dep. Neither is imported by org/api.
func newTransitiveFixture() *fakeRegistryClient {
	return &fakeRegistryClient{
		deps: map[string][]*v1.Dependency{
			"org/api@v1.0.0": {
				{Name: "org/server-only", Tag: "v1.0.0", DependencyType: "direct"},
				{Name: "org/types", Tag: "v1.0.0", DependencyType: "direct"},
				{Name: "org/server-only-dep", Tag: "v1.0.0", DependencyType: "transitive"},
				{Name: "org/units", Tag: "v1.0.0", DependencyType: "transitive"},
			},
		},
		files: map[string][]*v1.ProtoFile{
			"org/api@v1.0.0": {
				protoFile("org/api/v1/api.proto", "org/types/v1/money.proto", "google/protobuf/timestamp.proto"),
			},
			"org/types@v1.0.0": {
				protoFile("org/types/v1/money.proto", "org/units/v1/currency.proto"),
				protoFile("org/types/v1/unused.proto"),
			},
			"org/units@v1.0.0": {
				protoFile("org/units/v1/currency.proto"),
			},
			"org/server-only@v1.0.0": {
				protoFile("org/server-only/v1/settings.proto", "org/server-only-dep/v1/annotations.proto"),
			},
			"org/server-only-dep@v1.0.0": {
				protoFile("org/server-only-dep/v1/annotations.proto"),
			},
		},
	}
}

func transitiveFixtureConfig() *model.Config {
	return &model.Config{
		Name:     "org/app",
		Registry: model.Registry{Addr: "localhost:6777"},
		Modules: []*model.Module{
			{Name: "org/api", Tag: "v1.0.0", OutputFolder: "vendor"},
		},
	}
}

func TestVendorPrunesTransitiveDependenciesByImports(t *testing.T) {
	t.Chdir(t.TempDir())

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, newTransitiveFixture(), false))

	for _, rel := range []string{
		"vendor/org/api/v1/api.proto",
		"vendor/org/types/v1/money.proto",
		"vendor/org/units/v1/currency.proto",
	} {
		assert.FileExists(t, filepath.FromSlash(rel))
	}
	for _, rel := range []string{
		"vendor/org/types/v1/unused.proto",
		"vendor/org/server-only",
		"vendor/org/server-only-dep",
		"vendor/google",
	} {
		assert.NoFileExists(t, filepath.FromSlash(rel))
		assert.NoDirExists(t, filepath.FromSlash(rel))
	}
}

func TestVendorTransitiveAllKeepsWholeModules(t *testing.T) {
	t.Chdir(t.TempDir())

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, newTransitiveFixture(), true))

	for _, rel := range []string{
		"vendor/org/types/v1/unused.proto",
		"vendor/org/server-only/v1/settings.proto",
		"vendor/org/server-only-dep/v1/annotations.proto",
	} {
		assert.FileExists(t, filepath.FromSlash(rel))
	}
}

func TestVendorPruneKeepsTransitiveFilesImportedByOwnProtos(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)

	require.NoError(t, os.MkdirAll(filepath.Join("api", "app"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("api", "app", "app.proto"),
		[]byte("syntax = \"proto3\";\nimport \"org/server-only/v1/settings.proto\";\n"), 0o644))

	// no export paths: own protos are found by scanning the workspace
	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, newTransitiveFixture(), false))

	assert.FileExists(t, filepath.Join("vendor", "org", "server-only", "v1", "settings.proto"))
	assert.FileExists(t, filepath.Join("vendor", "org", "server-only-dep", "v1", "annotations.proto"))
}

func TestVendorPruneRespectsDirectModuleSubpath(t *testing.T) {
	t.Chdir(t.TempDir())

	client := newTransitiveFixture()
	client.files["org/api@v1.0.0"] = []*v1.ProtoFile{
		protoFile("org/api/v1/api.proto", "org/types/v1/money.proto"),
		protoFile("org/api/internal/server.proto", "org/server-only/v1/settings.proto"),
	}

	cfg := transitiveFixtureConfig()
	cfg.Modules[0].Path = "org/api/v1"

	require.NoError(t, Vendor(cfg, nil, client, false))

	assert.FileExists(t, filepath.Join("vendor", "api.proto"))
	assert.FileExists(t, filepath.Join("vendor", "org", "types", "v1", "money.proto"))
	assert.NoDirExists(t, filepath.Join("vendor", "org", "server-only"))
}

func TestVendorPruneResolvesFilesPublishedUnderExportDir(t *testing.T) {
	t.Chdir(t.TempDir())

	client := newTransitiveFixture()
	// org/types was pushed with `export.paths: [proto]`, so registry filenames keep that prefix
	client.files["org/types@v1.0.0"] = []*v1.ProtoFile{
		protoFile("proto/org/types/v1/money.proto", "org/units/v1/currency.proto"),
	}

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, client, false))

	assert.FileExists(t, filepath.Join("vendor", "org", "types", "v1", "money.proto"))
	assert.FileExists(t, filepath.Join("vendor", "org", "units", "v1", "currency.proto"))
}

func TestVendorPruneFallsBackToWholeModulesOnParseError(t *testing.T) {
	t.Chdir(t.TempDir())

	client := newTransitiveFixture()
	client.files["org/types@v1.0.0"] = []*v1.ProtoFile{
		{Filename: "org/types/v1/money.proto", Content: "syntax = \"proto3\";\nmessage M { not valid }\n"},
	}

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, client, false))

	assert.FileExists(t, filepath.Join("vendor", "org", "server-only", "v1", "settings.proto"))
}

func TestVendorPruneDoesNotOverwriteOwnProtos(t *testing.T) {
	t.Chdir(t.TempDir())

	own := "syntax = \"proto3\";\nimport \"org/types/v1/money.proto\";\n"
	require.NoError(t, os.MkdirAll(filepath.Join("org", "types", "v1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("org", "types", "v1", "money.proto"), []byte("syntax = \"proto3\";\n"), 0o644))
	require.NoError(t, os.WriteFile("app.proto", []byte(own), 0o644))

	cfg := transitiveFixtureConfig()
	cfg.Modules[0].OutputFolder = ""

	require.NoError(t, Vendor(cfg, nil, newTransitiveFixture(), false))

	data, err := os.ReadFile(filepath.Join("org", "types", "v1", "money.proto"))
	require.NoError(t, err)
	assert.Equal(t, "syntax = \"proto3\";\n", string(data))
}

func TestVendorPruneIgnoresAmbiguousSuffixes(t *testing.T) {
	t.Chdir(t.TempDir())

	client := newTransitiveFixture()
	client.files["org/types@v1.0.0"] = []*v1.ProtoFile{
		protoFile("a/org/types/v1/money.proto"),
		protoFile("b/org/types/v1/money.proto"),
	}

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, client, false))

	assert.NoFileExists(t, filepath.Join("vendor", "org", "types", "v1", "money.proto"))
}
