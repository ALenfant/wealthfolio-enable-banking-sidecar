// Package archtest checks the structure that keeps the sidecar from
// overwriting a user's edits in Wealthfolio (DESIGN.md §8.3): every change
// to Wealthfolio goes through the writer in internal/wealthfolio/wfwrite,
// and the state that remembers user edits is written only there.
package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/ALenfant/wealthfolio-enable-banking-sidecar/"

type file struct {
	path string // relative to the repository root
	dir  string
	test bool
	ast  *ast.File
}

func parseAll(t *testing.T) []file {
	t.Helper()
	var out []file
	fset := token.NewFileSet()
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") {
				return nil
			}
			f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel := strings.TrimPrefix(filepath.ToSlash(p), "../../")
			out = append(out, file{path: rel, dir: filepath.ToSlash(filepath.Dir(rel)), test: strings.HasSuffix(p, "_test.go"), ast: f})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(out) < 50 {
		t.Fatalf("only %d files parsed", len(out))
	}
	return out
}

func imports(f file, pkg string) bool {
	for _, im := range f.ast.Imports {
		if p, _ := strconv.Unquote(im.Path.Value); p == module+pkg {
			return true
		}
	}
	return false
}

// calls returns, for each call of a method or function named name in f, the
// enclosing function's name.
func calls(f file, name string) []string {
	var out []string
	for _, d := range f.ast.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch x := c.Fun.(type) {
			case *ast.SelectorExpr:
				if x.Sel.Name == name {
					out = append(out, funcName(fn))
				}
			case *ast.Ident:
				if x.Name == name {
					out = append(out, funcName(fn))
				}
			}
			return true
		})
	}
	return out
}

func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	t := fn.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// Only the read client and the writer use the Wealthfolio connection.
func TestOnlyTheClientsUseTheConnection(t *testing.T) {
	allowed := []string{"internal/wealthfolio", "internal/wealthfolio/wfwrite", "internal/wealthfolio/internal/transport"}
	for _, f := range parseAll(t) {
		if imports(f, "internal/wealthfolio/internal/transport") && !slices.Contains(allowed, f.dir) {
			t.Errorf("%s imports the Wealthfolio connection", f.path)
		}
	}
}

// The read client never writes, and sends POSTs only to endpoints that read.
func TestReadClientOnlyReads(t *testing.T) {
	reads := []string{"/activities/search", "/activities/import/check-duplicates", "/spending/cash-activities/search",
		"/activities/split-effects", "/activities/convert-to-transfer/split-effects"}
	for _, f := range parseAll(t) {
		if f.dir != "internal/wealthfolio" || f.test {
			continue
		}
		if n := calls(f, "Mutate"); len(n) > 0 {
			t.Errorf("%s writes to Wealthfolio in %v", f.path, n)
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := c.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Query" || len(c.Args) < 2 {
				return true
			}
			lit, ok := c.Args[1].(*ast.BasicLit)
			if !ok {
				t.Errorf("%s: a Query path that is not a literal", f.path)
				return true
			}
			if p, _ := strconv.Unquote(lit.Value); !slices.Contains(reads, p) {
				t.Errorf("%s: Query to %s, not a read endpoint", f.path, p)
			}
			return true
		})
	}
}

// Nothing outside internal/wealthfolio addresses Wealthfolio's API.
func TestNoWealthfolioAPIOutsideTheClients(t *testing.T) {
	for _, f := range parseAll(t) {
		if f.test || strings.HasPrefix(f.dir, "internal/wealthfolio") {
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && strings.Contains(lit.Value, "/api/v1") {
				t.Errorf("%s: Wealthfolio API path %s", f.path, lit.Value)
			}
			return true
		})
	}
}

// In the writer, only the guarded write functions send writes.
func TestWriterSendsFromOnePlace(t *testing.T) {
	want := []string{"Writer.Create", "Writer.DeleteForUndo", "Writer.commit", "Writer.commitConvert"}
	var got []string
	for _, f := range parseAll(t) {
		if f.dir == "internal/wealthfolio/wfwrite" && !f.test {
			got = append(got, calls(f, "Mutate")...)
		}
	}
	sort.Strings(got)
	if !slices.Equal(slices.Compact(got), want) {
		t.Errorf("writes sent from %v, want %v", got, want)
	}
}

// The state that remembers user edits and the write journal are written only
// by the writer.
func TestOnlyTheWriterRecordsWriteState(t *testing.T) {
	for _, q := range []string{"UpsertActivityBaseline", "MarkActivityTouched", "MarkActivityDeleted", "ForgetOurStatus", "InsertJournal", "FinishJournal"} {
		for _, f := range parseAll(t) {
			if f.dir == "internal/wealthfolio/wfwrite" || f.dir == "internal/store/db" || (f.test && f.dir == "internal/store") {
				continue
			}
			if n := calls(f, q); len(n) > 0 {
				t.Errorf("%s calls %s in %v", f.path, q, n)
			}
		}
	}
}

// touched_at is set only through COALESCE, so a set mark is never replaced
// (a database trigger refuses it as well).
func TestTouchedIsOnlyEverSetOnce(t *testing.T) {
	dir := "../../internal/store/queries"
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			l := strings.ToLower(line)
			if j := strings.Index(l, "touched_at ="); j >= 0 && !strings.Contains(l[j:], "coalesce(") {
				t.Errorf("%s:%d sets touched_at without COALESCE: %s", e.Name(), i+1, strings.TrimSpace(line))
			}
		}
	}
}
