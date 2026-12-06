package integration

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/jackc/pgx/v5"
)

type productInventory struct {
	raw, audits, transports, kinds []string
	sealers                        map[string]bool
}

func identifier(expr ast.Expr) string {
	if v, ok := expr.(*ast.Ident); ok {
		return v.Name
	}
	return ""
}

func literal(expr ast.Expr) string {
	if v, ok := expr.(*ast.BasicLit); ok && v.Kind == token.STRING {
		s, _ := strconv.Unquote(v.Value)
		return s
	}
	return ""
}

func auditOwner(stack []ast.Node) string {
	for _, n := range slices.Backward(stack) {
		switch v := n.(type) {
		case *ast.CallExpr:
			if identifier(v.Fun) == "reg" && len(v.Args) > 3 {
				return literal(v.Args[3])
			}
		case *ast.AssignStmt:
			if len(v.Rhs) == 1 {
				if _, ok := v.Rhs[0].(*ast.FuncLit); ok {
					return identifier(v.Lhs[0])
				}
			}
		}
	}
	return ""
}

func auditAction(expr ast.Expr) string {
	if record, ok := expr.(*ast.CompositeLit); ok {
		for _, field := range record.Elts {
			if kv, ok := field.(*ast.KeyValueExpr); ok && identifier(kv.Key) == "Action" {
				if s := literal(kv.Value); s != "" {
					return s
				}
				return identifier(kv.Value)
			}
		}
	}
	return ""
}

func (inv *productInventory) scan(file *ast.File, dir string) {
	imports := map[string]string{}
	for _, item := range file.Imports {
		p := literal(item.Path)
		name := path.Base(p)
		if item.Name != nil {
			name = item.Name.Name
		}
		imports[name] = p
	}
	ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
		var site string
		for _, parent := range slices.Backward(stack) {
			if fn, ok := parent.(*ast.FuncDecl); ok {
				site = dir + "." + fn.Name.Name
				break
			}
		}
		if site == "" {
			site = dir + ".<package>"
		}
		switch v := node.(type) {
		case *ast.SelectorExpr:
			if imports[identifier(v.X)] == "net/http" && (v.Sel.Name == "DefaultClient" || v.Sel.Name == "DefaultTransport") {
				inv.transports = append(inv.transports, site+" net/http."+v.Sel.Name)
			}
		case *ast.CompositeLit:
			if typ, ok := v.Type.(*ast.SelectorExpr); ok {
				name := imports[identifier(typ.X)] + "." + typ.Sel.Name
				switch name {
				case "github.com/apet97/wrongendpoint/internal/outbound.Request":
					inv.transports = append(inv.transports, site+" outbound.Request")
				case "net.Dialer", "net/http.Transport", "net/http.Client", "crypto/tls.Dialer":
					inv.transports = append(inv.transports, site+" "+name)
				}
			}
		case *ast.CallExpr:
			if site == "internal/httpapi.exportConfiguration" && identifier(v.Fun) == "line" {
				inv.kinds = append(inv.kinds, literal(v.Args[0]))
			}
			fn, ok := v.Fun.(*ast.SelectorExpr)
			if !ok {
				break
			}
			switch fn.Sel.Name {
			case "Handle", "HandleFunc":
				inv.raw = append(inv.raw, identifier(fn.X)+" "+literal(v.Args[0]))
			case "InsertAudit":
				// Mandatory store writes return the insert error from the mutation transaction.
				_, returned := stack[len(stack)-1].(*ast.ReturnStmt)
				if returned && len(v.Args) == 3 && identifier(v.Args[1]) == "tx" {
					inv.audits = append(inv.audits, auditOwner(stack)+" "+auditAction(v.Args[2]))
				}
			case "Seal":
				if dir != "internal/secrets" {
					inv.sealers[site] = true
				}
			case "Dial", "DialContext", "DialTimeout", "DialTLS", "DialTLSContext", "RoundTrip":
				inv.transports = append(inv.transports, site+" "+fn.Sel.Name)
			default:
				if imports[identifier(fn.X)] == "net/http" && slices.Contains([]string{"Get", "Post", "PostForm", "Head"}, fn.Sel.Name) {
					inv.transports = append(inv.transports, site+" net/http."+fn.Sel.Name)
				}
			}
		}
		return true
	})
}

func discoverProduct(t *testing.T) productInventory {
	t.Helper()
	inv := productInventory{sealers: map[string]bool{}}
	repo := os.DirFS("../..")
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		err := fs.WalkDir(repo, dir, func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if name == "internal/testutil" || d.IsDir() && d.Name() == "testdata" {
				return fs.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			src, err := fs.ReadFile(repo, name)
			if err != nil {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			inv.scan(file, path.Dir(name))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return inv
}

// Compare both directions, including multiplicity, so a stale registration or
// a second site in an already registered function is visible.
func compareCases(registered, observed []string) error {
	want, got := slices.Sorted(slices.Values(registered)), slices.Sorted(slices.Values(observed))
	if !slices.Equal(want, got) {
		return fmt.Errorf("registered %v\nobserved %v", want, got)
	}
	return nil
}

func checkInventory(t *testing.T, registered, observed []string, omit string) {
	t.Helper()
	if err := compareCases(registered, observed); err != nil {
		t.Fatal(err)
	}
	incomplete := slices.DeleteFunc(slices.Clone(registered), func(s string) bool { return s == omit })
	if compareCases(incomplete, observed) == nil {
		t.Fatalf("accepted registration missing %q", omit)
	}
}

func TestProductSurfaceInventory(t *testing.T) {
	inv := discoverProduct(t)
	t.Run("raw_routes", func(t *testing.T) { checkInventory(t, rawRoutes, inv.raw, "root /in/") })
	t.Run("required_audits", func(t *testing.T) { checkInventory(t, requiredAudits, inv.audits, "create-workspace workspace.create") })
	t.Run("dial_sites", func(t *testing.T) {
		checkInventory(t, transportSites, inv.transports, "internal/cli.newForwarder net.Dialer")
	})
	t.Run("ciphertext_owners", func(t *testing.T) {
		checkInventory(t, slices.Collect(maps.Keys(ciphertextOwners)), slices.Collect(maps.Keys(inv.sealers)), "internal/store.SaveOIDCLogin")
	})
	t.Run("stored_fields_and_required_audit", func(t *testing.T) {
		f := newFixture(t, testutil.Options{})
		pool := f.env.App.Store.Pool
		rows, err := pool.Query(t.Context(), `SELECT table_name || '.' || column_name FROM information_schema.columns WHERE table_schema=current_schema() AND udt_name='bytea'`)
		if err != nil {
			t.Fatal(err)
		}
		fields, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		registered := slices.Clone(otherBinaryFields)
		for _, columns := range ciphertextOwners {
			registered = append(registered, columns...)
		}
		checkInventory(t, registered, fields, "events.sealed_details")

		bindings := observedCiphertextBindings(t, f, fields)
		checkInventory(t, registeredCiphertextBindings(ciphertextOwners), bindings, "internal/store.BeginEnrollment user_mfa.secret")
		t.Run("reclassified_MFA_secret", func(t *testing.T) {
			// The same columns and writer names still exist after reclassification.
			// Only the writer-to-column comparison can detect the lost ownership.
			owners := maps.Clone(ciphertextOwners)
			owners["internal/store.BeginEnrollment"] = nil
			columns := append(slices.Clone(otherBinaryFields), "user_mfa.secret")
			for _, owned := range owners {
				columns = append(columns, owned...)
			}
			if err := compareCases(columns, fields); err != nil {
				t.Fatal(err)
			}
			if compareCases(registeredCiphertextBindings(owners), bindings) == nil {
				t.Fatal("accepted user_mfa.secret as ordinary binary data")
			}
		})

		// Force a real audit insert failure inside this test's private schema.
		_, err = pool.Exec(t.Context(), `ALTER TABLE audit_log ADD CONSTRAINT reject_new_workspace CHECK (action <> 'workspace.create') NOT VALID`)
		if err != nil {
			t.Fatal(err)
		}
		f.c.Post("/workspaces", map[string]string{"name": "must roll back"}).Want(500)
		for _, ws := range f.c.Get("/workspaces").Want(200).List() {
			if ws["name"] == "must roll back" {
				t.Fatal("workspace survived rejected audit insert")
			}
		}
	})
}
