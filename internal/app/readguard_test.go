package app

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// collectionTables are owned by the collector. The backend and the alert service read them only
// through the Read API (internal/readapi); docs/sql/roles.sql revokes their SELECT on them.
var collectionTables = regexp.MustCompile(`\b(weather_readings|collection_runs|field_points|tide_sea_points|tide_series|` +
	`ramus_assets|ramus_assets_v|ramus_renames|ramus_devices|ramus_readings|ramus_sync_state|ramus_runs|` +
	`asset_weather|ports|wpi_ports|port_imports)\b|\bcollection\.\w+`)

var sqlVerb = regexp.MustCompile(`(?i)\b(select|insert|update|delete|from|join)\b`)

// readGuardAllowed are the functions in the scanned packages that may still query collection
// tables, because only the collector (or MODE=all) runs them.
var readGuardAllowed = map[string]bool{
	"handlers/db.go:*":             true, // the schema (Migrate)
	"handlers/db_collection.go:*":  true, // the collection schema (Migrate)
	"handlers/history.go:coverage": true, // POST /history: proxied to the collector in MODE=backend
}

// TestBackendReadsOnlyThroughReadAPI fails when SQL in the backend's packages names a collection
// table, so a direct read cannot slip back in.
func TestBackendReadsOnlyThroughReadAPI(t *testing.T) {
	for _, e := range scanCollectionSQL(t, []string{"handlers/*.go", "internal/datalog/*.go", "internal/geofence/*.go"}) {
		t.Errorf("%s: SQL on collection table %s; read it through the Read API (readerFor)", e.where, e.table)
	}
}

// alertGuardFiles is the alert service's code (MODE=alerts). The other internal/ramus files are
// collector code (ingest, asset weather) and internal/field is the collector's (zone rules reach it
// through POST /field/series), so they are not scanned.
var alertGuardFiles = []string{
	"internal/notify/*.go",
	"internal/notify/store/*.go",
	"internal/zone/*.go",
	"internal/cap/*.go",
	"internal/alertapi/*.go",
	"internal/ramus/assetrules.go",
	"internal/ramus/fencewatch.go",
	"internal/ramus/shipalerts.go",
}

// TestAlertsReadOnlyThroughReadAPI fails when SQL in the alert service's code names a collection
// table: it reads them through readstore.AlertReader (internal/alertsrc).
func TestAlertsReadOnlyThroughReadAPI(t *testing.T) {
	for _, e := range scanCollectionSQL(t, alertGuardFiles) {
		t.Errorf("%s: SQL on collection table %s; read it through alertsrc.For(db) (readstore.AlertReader)", e.where, e.table)
	}
}

// The guard itself: a reintroduced query is caught, a log line naming a table is not.
func TestScanCollectionSQL(t *testing.T) {
	dir := t.TempDir()
	src := `package x

func q() {
	db.Query(ctx, "SELECT time FROM ramus_readings WHERE asset_id = $1")
	log.Printf("ports imported")
}
`
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	found := scanFiles(t, dir, []string{"x.go"})
	if len(found) != 1 || found[0].table != "ramus_readings" || !strings.Contains(found[0].where, "(q)") {
		t.Fatalf("found %+v", found)
	}
}

type guardHit struct{ where, table string }

// scanCollectionSQL returns the string literals in the repo files matching patterns (relative to
// the module root, test files skipped) that look like SQL naming a collection table.
func scanCollectionSQL(t *testing.T, patterns []string) []guardHit {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []string
	for _, p := range patterns {
		m, err := filepath.Glob(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		if len(m) == 0 {
			t.Fatalf("%s matches no file", p)
		}
		for _, f := range m {
			rel, _ := filepath.Rel(root, f)
			files = append(files, rel)
		}
	}
	return scanFiles(t, root, files)
}

func scanFiles(t *testing.T, root string, files []string) []guardHit {
	t.Helper()
	var hits []guardHit
	fset := token.NewFileSet()
	for _, rel := range files {
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(rel, "_test.go") || readGuardAllowed[rel+":*"] {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(root, rel), nil, 0)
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
					hits = append(hits, guardHit{fmt.Sprintf("%s (%s)", fset.Position(lit.Pos()), name), table})
				}
				return true
			})
		}
	}
	return hits
}
