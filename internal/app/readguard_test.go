package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// collectionTables are owned by the collector. The backend reads them only through the Read API
// (internal/readapi); docs/sql/roles.sql revokes its SELECT on them.
var collectionTables = regexp.MustCompile(`\b(weather_readings|collection_runs|field_points|tide_sea_points|tide_series|` +
	`ramus_assets|ramus_assets_v|ramus_renames|ramus_devices|ramus_readings|ramus_sync_state|ramus_runs|` +
	`asset_weather|ports|wpi_ports|port_imports)\b`)

var sqlVerb = regexp.MustCompile(`(?i)\b(select|insert|update|delete|from|join)\b`)

// readGuardAllowed are the functions in the backend packages that may still query collection
// tables, because only the collector (or MODE=all) runs them.
var readGuardAllowed = map[string]bool{
	"handlers/db.go:*":             true, // the schema (Migrate)
	"handlers/history.go:coverage": true, // POST /history: proxied to the collector in MODE=backend
}

// TestBackendReadsOnlyThroughReadAPI fails when SQL in the backend's packages names a collection
// table, so a direct read cannot slip back in.
func TestBackendReadsOnlyThroughReadAPI(t *testing.T) {
	root := filepath.Join("..", "..")
	var files []string
	for _, dir := range []string{"handlers", "internal/datalog", "internal/geofence"} {
		m, err := filepath.Glob(filepath.Join(root, dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if readGuardAllowed[rel+":*"] {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			name := ""
			if fd, ok := decl.(*ast.FuncDecl); ok {
				name = fd.Name.Name
			}
			if readGuardAllowed[rel+":"+name] {
				continue
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				if table := collectionTables.FindString(s); table != "" && sqlVerb.MatchString(s) {
					t.Errorf("%s (%s): SQL on collection table %s; read it through the Read API (readerFor)",
						fset.Position(lit.Pos()), name, table)
				}
				return true
			})
		}
	}
}
