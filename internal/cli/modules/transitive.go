package modules

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"

	v1 "github.com/pbufio/pbuf-registry/gen/pbuf-registry/v1"
	"github.com/pbufio/pbuf-registry/internal/cli/bsr"
	"github.com/pbufio/pbuf-registry/internal/cli/model"
	"github.com/pbufio/pbuf-registry/internal/cli/patcher"
	"github.com/pbufio/pbuf-registry/internal/cli/registry"
	"github.com/yoheimuta/go-protoparser/v4"
	"github.com/yoheimuta/go-protoparser/v4/parser"
	"golang.org/x/mod/semver"
)

// protoImports returns import paths declared in a .proto file. It uses the same
// parser as the registry server, so registry files are known to parse.
func protoImports(filename, content string) ([]string, error) {
	parsed, err := protoparser.Parse(strings.NewReader(content), protoparser.WithFilename(filename))
	if err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", filename, err)
	}

	var imports []string
	for _, el := range parsed.ProtoBody {
		if imp, ok := el.(*parser.Import); ok {
			imports = append(imports, path.Clean(strings.Trim(imp.Location, `"'`)))
		}
	}
	return imports, nil
}

// outputRoots returns the normalized vendor and generation folders of the configured modules.
func outputRoots(config *model.Config) map[string]bool {
	roots := make(map[string]bool)
	for _, m := range config.Modules {
		out, err := patcher.NormalizeRelativeDir(m.OutputFolder)
		if err == nil && out == "" && bsr.IsBSRModule(m) {
			out = bsr.DefaultOutputFolder
		}
		if err == nil && out != "" {
			roots[out] = true
		}
		if genOut, err := patcher.NormalizeRelativeDir(m.GenerateOutputFolder); err == nil && genOut != "" {
			roots[genOut] = true
		}
	}
	return roots
}

// ownProtoFiles lists the project's own .proto files: every .proto file in the workspace
// outside hidden directories, node_modules and skipDirs. Unreadable directories are skipped.
func ownProtoFiles(skipDirs map[string]bool) []string {
	var files []string
	_ = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			log.Printf("warning: skipping %s during import resolution: %v", path, err)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if path != "." && (skipDirs[path] || strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && strings.HasSuffix(path, ".proto") {
			files = append(files, path)
		}
		return nil
	})
	return files
}

// underRoot returns the import path of a workspace file relative to root.
func underRoot(root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// dedupeByName keeps one candidate per module name, preferring the higher semver tag.
func dedupeByName(candidates []*model.Module) []*model.Module {
	var result []*model.Module
	idx := make(map[string]int)
	for _, m := range candidates {
		i, ok := idx[m.Name]
		if !ok {
			idx[m.Name] = len(result)
			result = append(result, m)
			continue
		}
		oldVer, newVer := normalizeSemver(result[i].Tag), normalizeSemver(m.Tag)
		if semver.IsValid(newVer) && (!semver.IsValid(oldVer) || semver.Compare(newVer, oldVer) > 0) {
			result[i] = m
		}
	}
	return result
}

// vendorWholeModules is the fallback used when imports cannot be resolved reliably.
func vendorWholeModules(candidates []*model.Module, client v1.RegistryClient, patchers []patcher.Patcher) error {
	for _, m := range candidates {
		log.Printf("vendoring transitive dependency: %s@%s", m.Name, m.Tag)
		if _, err := registry.VendorRegistryModule(m, client, patchers); err != nil {
			return fmt.Errorf("failed to vendor transitive dependency %s: %w", m.Name, err)
		}
	}
	return nil
}

// vendorImportedTransitiveFiles vendors only those files of the transitive candidate
// modules that are reachable via imports. The walk starts from the directly vendored
// files and the project's own protos, and follows the imports of every newly vendored
// file. If a file on the way cannot be parsed, the affected candidates are vendored as
// whole modules, as with --all-transitive.
func vendorImportedTransitiveFiles(
	config *model.Config,
	candidates []*model.Module,
	written []string,
	client v1.RegistryClient,
	patchers []patcher.Patcher,
) error {
	if len(candidates) == 0 {
		return nil
	}

	// transitive deps are vendored into the output folder of the configured module
	// that pulled them in, so imports are resolved per output root
	byRoot := make(map[string][]*model.Module)
	var roots []string
	for _, m := range candidates {
		root, err := patcher.NormalizeRelativeDir(m.OutputFolder)
		if err != nil {
			return err
		}
		if _, ok := byRoot[root]; !ok {
			roots = append(roots, root)
		}
		byRoot[root] = append(byRoot[root], m)
	}

	allRoots := outputRoots(config)
	for _, root := range roots {
		allRoots[root] = true
	}
	skipDirs := make(map[string]bool, len(allRoots))
	for root := range allRoots {
		skipDirs[root] = root != ""
	}
	exportRoots := []string{""}
	for _, p := range config.Export.Paths {
		if clean, err := patcher.NormalizeRelativeDir(p); err == nil && clean != "" {
			delete(skipDirs, clean) // own protos may live next to vendored ones
			exportRoots = append(exportRoots, clean)
		}
	}
	ownFiles := ownProtoFiles(skipDirs)

	// present holds import paths that already resolve to a vendored or own file
	present := make(map[string]bool)
	markPresent := func(file string, under map[string]bool) {
		for root := range under {
			if rel, ok := underRoot(root, file); ok {
				present[rel] = true
			}
		}
	}
	exportSet := make(map[string]bool, len(exportRoots))
	for _, r := range exportRoots {
		exportSet[r] = true
	}
	for _, f := range written {
		markPresent(f, allRoots)
	}
	for _, f := range ownFiles {
		markPresent(f, exportSet)
	}

	var seeds []string
	for _, f := range append(append([]string(nil), written...), ownFiles...) {
		content, err := os.ReadFile(f)
		if err == nil {
			var imports []string
			imports, err = protoImports(f, string(content))
			seeds = append(seeds, imports...)
		}
		if err != nil {
			log.Printf("warning: %v; vendoring transitive dependencies as whole modules", err)
			return vendorWholeModules(dedupeByName(candidates), client, patchers)
		}
	}

	for _, root := range roots {
		if err := vendorImportedFilesInRoot(root, dedupeByName(byRoot[root]), seeds, present, client, patchers); err != nil {
			return err
		}
	}
	return nil
}

func vendorImportedFilesInRoot(
	root string,
	candidates []*model.Module,
	seeds []string,
	present map[string]bool,
	client v1.RegistryClient,
	patchers []patcher.Patcher,
) error {
	type providedFile struct {
		module   *model.Module
		filename string
		content  string
	}
	// provided maps a registry filename to its file. bySuffix maps trailing path suffixes
	// (at least one directory deep) so imports resolve even when the provider published
	// from a directory, e.g. export path `api`, that is not part of its import paths.
	// Ambiguous suffixes map to nil and are not used.
	provided := make(map[string]*providedFile)
	bySuffix := make(map[string]*providedFile)
	for _, m := range candidates {
		files, err := registry.PullModuleFiles(m, client)
		if err != nil {
			return fmt.Errorf("failed to pull transitive dependency %s@%s: %w", m.Name, m.Tag, err)
		}
		for _, f := range files {
			name, ok := patcher.MapVendoredProtoPath(f.Filename, "", "") // validates and cleans
			if !ok {
				continue
			}
			name = filepath.ToSlash(name)
			pf := &providedFile{module: m, filename: name, content: f.Content}
			if _, exists := provided[name]; !exists {
				provided[name] = pf
			}
			for rest := name; strings.Count(rest, "/") > 1; {
				rest = rest[strings.IndexByte(rest, '/')+1:]
				if _, exists := bySuffix[rest]; exists {
					bySuffix[rest] = nil
				} else {
					bySuffix[rest] = pf
				}
			}
		}
	}

	seen := make(map[string]bool)
	writtenFiles := make(map[*providedFile]string)
	queue := append([]string(nil), seeds...)
	for len(queue) > 0 {
		imp := queue[0]
		queue = queue[1:]
		// well-known types ship with protoc and must not be vendored
		if seen[imp] || present[imp] || strings.HasPrefix(imp, "google/protobuf/") {
			continue
		}
		seen[imp] = true

		pf := provided[imp]
		if pf == nil {
			pf = bySuffix[imp]
		}
		if pf == nil {
			continue // provided by the project itself, a non-registry module, or missing
		}
		if prev, ok := writtenFiles[pf]; ok {
			log.Printf("warning: %s from %s is imported as both %q and %q; keeping %q", pf.filename, pf.module.Name, prev, imp, prev)
			continue
		}
		imports, err := protoImports(pf.filename, pf.content)
		if err != nil {
			log.Printf("warning: %v; vendoring transitive dependencies in %q as whole modules", err, root)
			return vendorWholeModules(candidates, client, patchers)
		}
		// written at the import path so the import resolves against the output root
		if err := patcher.WriteVendoredProto(filepath.Join(root, imp), root, pf.module.GenerateOutputFolder, pf.content, patchers); err != nil {
			return fmt.Errorf("failed to vendor transitive dependency %s: %w", pf.module.Name, err)
		}
		writtenFiles[pf] = imp
		queue = append(queue, imports...)
	}

	used := make(map[*model.Module]bool)
	for pf := range writtenFiles {
		used[pf.module] = true
	}
	for _, m := range candidates {
		if used[m] {
			log.Printf("vendored imported files of transitive dependency %s@%s", m.Name, m.Tag)
		} else {
			log.Printf("skipping transitive dependency %s@%s: none of its files are imported", m.Name, m.Tag)
		}
	}
	return nil
}
