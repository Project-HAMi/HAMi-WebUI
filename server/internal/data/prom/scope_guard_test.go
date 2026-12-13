package prom

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestOnlyPromPackageImportsPrometheusAPIClient prevents production packages
// outside internal/data/prom from constructing raw unscoped Prometheus API
// clients that could bypass deployment-level externalLabelMatchers or headers.
func TestOnlyPromPackageImportsPrometheusAPIClient(t *testing.T) {
	internalRoot := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(internalRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(internalRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "data/prom/") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			pkg, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Errorf("%s has invalid import literal %s: %v", rel, imp.Path.Value, err)
				continue
			}
			if pkg == "github.com/prometheus/client_golang/api" {
				t.Errorf("%s imports %q directly; route Prometheus queries through internal/data/prom.Client", rel, pkg)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk server/internal: %v", err)
	}
}
