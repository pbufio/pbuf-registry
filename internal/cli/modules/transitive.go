package modules

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	v1 "github.com/pbufio/pbuf-registry/gen/pbuf-registry/v1"
	"github.com/pbufio/pbuf-registry/internal/cli/bsr"
	"github.com/pbufio/pbuf-registry/internal/cli/model"
	"github.com/pbufio/pbuf-registry/internal/cli/patcher"
	"github.com/pbufio/pbuf-registry/internal/cli/registry"
)

// importRe matches `import "x.proto";`, `import public 'x.proto';` and `import weak "x.proto";`
// in proto source with comments already stripped. A regexp is used instead of a full parser
// so that files the parser does not support (e.g. newer editions syntax) still contribute
// their imports.
var importRe = regexp.MustCompile(`\bimport\s+(?:public\s+|weak\s+)?(?:"([^"]+)"|'([^']+)')\s*;`)

// stripComments removes // and /* */ comments while leaving string literals intact.
func stripComments(content string) string {
	var b strings.Builder
	b.Grow(len(content))
	for i := 0; i < len(content); i++ {
		c := content[i]
		switch {
		case c == '"' || c == '\'':
			j := i + 1
			for j < len(content) && content[j] != c && content[j] != '\n' {
				if content[j] == '\\' {
					j++
				}
				j++
			}
			end := min(j+1, len(content))
			b.WriteString(content[i:end])
			i = end - 1
		case c == '/' && i+1 < len(content) && content[i+1] == '/':
			for i < len(content) && content[i] != '\n' {
				i++
			}
			b.WriteByte('\n')
		case c == '/' && i+1 < len(content) && content[i+1] == '*':
			end := strings.Index(content[i+2:], "*/")
			if end < 0 {
				return b.String()
			}
			i += end + 3
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// protoImports returns import paths declared in a .proto file.
func protoImports(content string) []string {
	matches := importRe.FindAllStringSubmatch(stripComments(content), -1)
	imports := make([]string, 0, len(matches))
	for _, m := range matches {
		imp := m[1]
		if imp == "" {
			imp = m[2]
		}
		imports = append(imports, filepath.ToSlash(filepath.Clean(imp)))
	}
	return imports
}

// importsOfFiles reads the given workspace files and returns their imports.
func importsOfFiles(paths []string) []string {
	var imports []string
	for _, p := range paths {
		content, err := os.ReadFile(p)
		if err != nil {
			log.Printf("warning: failed to read %s for import resolution: %v", p, err)
			continue
		}
		imports = append(imports, protoImports(string(content))...)
	}
	return imports
}

// outputRoots returns the normalized vendor and generation folders of the configured modules.
func outputRoots(config *model.Config) map[string]bool {
	roots := make(map[string]bool)
	for _, m := range config.Modules {
		out, err := patcher.NormalizeRelativeDir(m.OutputFolder)
		if err == nil {
			if out == "" && bsr.IsBSRModule(m) {
				out = "third_party" // VendorBSRModule default
			}
			roots[out] = true
		}
		if genOut, err := patcher.NormalizeRelativeDir(m.GenerateOutputFolder); err == nil && genOut != "" {
			roots[genOut] = true
		}
	}
	return roots
}

// ownProtoFiles lists the project's own .proto files: every .proto file in the workspace
// outside hidden directories, node_modules and the configured vendor/generation folders.
func ownProtoFiles(skipDirs map[string]bool) ([]string, error) {
	var files []string
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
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
	return files, err
}

// underRoot returns the import path of a workspace file relative to root.
func underRoot(root, path string) (string, bool) {
	if root == "" {
		return filepath.ToSlash(path), true
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// vendorImportedTransitiveFiles vendors only those files of the transitive candidate
// modules that are reachable via imports. For every output root the walk starts from
// the files vendored under that root and from the project's own protos, and follows
// the imports of every newly vendored file.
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

	skipDirs := outputRoots(config)
	delete(skipDirs, "")
	ownFiles, err := ownProtoFiles(skipDirs)
	if err != nil {
		return fmt.Errorf("failed to scan project protos for import resolution: %w", err)
	}
	ownImports := importsOfFiles(ownFiles)

	for _, root := range roots {
		var rootFiles []string
		for _, p := range written {
			if root == "" && underAnyRoot(skipDirs, p) {
				continue // belongs to another, non-empty output root
			}
			if _, ok := underRoot(root, p); ok {
				rootFiles = append(rootFiles, p)
			}
		}
		if err := vendorImportedFilesInRoot(root, byRoot[root], rootFiles, ownImports, client, patchers); err != nil {
			return err
		}
	}
	return nil
}

func underAnyRoot(roots map[string]bool, path string) bool {
	for root := range roots {
		if _, ok := underRoot(root, path); ok {
			return true
		}
	}
	return false
}

func vendorImportedFilesInRoot(
	root string,
	candidates []*model.Module,
	rootFiles []string,
	ownImports []string,
	client v1.RegistryClient,
	patchers []patcher.Patcher,
) error {
	type providedFile struct {
		module  *model.Module
		content string
	}
	// provided maps a registry filename to its file; bySuffix additionally maps every
	// trailing path suffix, so imports resolve even when the provider published from a
	// directory (e.g. export path `api`) that is not part of its import paths.
	provided := make(map[string]providedFile)
	bySuffix := make(map[string]providedFile)
	for _, m := range candidates {
		files, err := registry.PullModuleFiles(m, client)
		if err != nil {
			return fmt.Errorf("failed to pull transitive dependency %s@%s: %w", m.Name, m.Tag, err)
		}
		for _, f := range files {
			name, ok := patcher.MapVendoredProtoPath(f.Filename, "", "")
			if !ok {
				continue
			}
			name = filepath.ToSlash(name)
			pf := providedFile{module: m, content: f.Content}
			if _, exists := provided[name]; !exists {
				provided[name] = pf
			}
			for i := strings.Index(name, "/"); i >= 0; {
				suffix := name[i+1:]
				if _, exists := bySuffix[suffix]; !exists {
					bySuffix[suffix] = pf
				}
				next := strings.Index(suffix, "/")
				if next < 0 {
					break
				}
				i += next + 1
			}
		}
	}

	// seen holds import paths already present under root or already visited
	seen := make(map[string]bool)
	for _, p := range rootFiles {
		rel, _ := underRoot(root, p)
		seen[rel] = true
	}
	queue := append(importsOfFiles(rootFiles), ownImports...)

	used := make(map[*model.Module]bool)
	for len(queue) > 0 {
		imp := queue[0]
		queue = queue[1:]
		if seen[imp] || strings.HasPrefix(imp, "google/protobuf/") {
			continue
		}
		seen[imp] = true

		pf, ok := provided[imp]
		if !ok {
			pf, ok = bySuffix[imp]
		}
		if !ok {
			continue // provided by the project itself, a non-registry module, or missing
		}
		if !used[pf.module] {
			used[pf.module] = true
			log.Printf("vendoring transitive dependency: %s@%s", pf.module.Name, pf.module.Tag)
		}
		// written at the import path so the import resolves against the output root
		if err := patcher.WriteVendoredProto(filepath.Join(root, imp), root, pf.module.GenerateOutputFolder, pf.content, patchers); err != nil {
			return fmt.Errorf("failed to vendor transitive dependency %s: %w", pf.module.Name, err)
		}
		queue = append(queue, protoImports(pf.content)...)
	}

	for _, m := range candidates {
		if !used[m] {
			log.Printf("skipping transitive dependency %s@%s: none of its files are imported", m.Name, m.Tag)
		}
	}
	return nil
}
