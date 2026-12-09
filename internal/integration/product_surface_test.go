package integration

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/jackc/pgx/v5"
	"golang.org/x/tools/go/packages"
)

type auditSite struct {
	operation, action string
	transactional     bool
}

type productInventory struct {
	raw, transports, kinds []string
	membership             []string
	audits                 []auditSite
	sealers                map[string]bool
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

func registeredOperation(stack []ast.Node) string {
	for _, n := range slices.Backward(stack) {
		if call, ok := n.(*ast.CallExpr); ok && len(call.Args) > 3 {
			switch identifier(call.Fun) {
			case "regAtomic", "reg", "regMutation", "regPatch", "regRead", "regDelete", "regFieldList":
				return literal(call.Args[3])
			}
		}
	}
	return ""
}

// An audit in a shared local handler belongs to each operation that calls
// that handler. Match the declared Go object, including across nested closures.
func auditOperations(file *ast.File, stack []ast.Node, info *types.Info) []string {
	if op := registeredOperation(stack); op != "" {
		return []string{op}
	}
	for _, n := range slices.Backward(stack) {
		var owner *ast.Ident
		switch decl := n.(type) {
		case *ast.AssignStmt:
			if len(decl.Lhs) == 1 && len(decl.Rhs) == 1 {
				if _, ok := decl.Rhs[0].(*ast.FuncLit); ok {
					owner, _ = decl.Lhs[0].(*ast.Ident)
				}
			}
		case *ast.FuncDecl:
			owner = decl.Name
		}
		if owner == nil {
			continue
		}
		if owner.Name == "handleProxy" || owner.Name == "runProxy" {
			return []string{"proxy-data-plane"}
		}
		var ops []string
		ast.PreorderStack(file, nil, func(n ast.Node, parents []ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var id *ast.Ident
			switch f := call.Fun.(type) {
			case *ast.Ident:
				id = f
			case *ast.SelectorExpr:
				id = f.Sel
			}
			if id != nil && info.Uses[id] == info.Defs[owner] {
				callers := auditOperations(file, parents, info)
				if len(callers) == 0 {
					callers = []string{""}
				}
				ops = append(ops, callers...)
			}
			return true
		})
		return ops
	}
	return nil
}

func auditAction(expr ast.Expr) string {
	if record, ok := expr.(*ast.CompositeLit); ok {
		for _, field := range record.Elts {
			if kv, ok := field.(*ast.KeyValueExpr); ok && identifier(kv.Key) == "Action" {
				return literal(kv.Value)
			}
		}
	}
	return ""
}

func (inv *productInventory) scan(t *testing.T, file *ast.File, dir string, info *types.Info) {
	imports := map[string]string{}
	for _, item := range file.Imports {
		p := literal(item.Path)
		name := path.Base(p)
		if item.Name != nil {
			name = item.Name.Name
		}
		imports[name] = p
	}
	recordAudit := func(stack []ast.Node, action string, transactional bool) {
		ops := auditOperations(file, stack, info)
		if len(ops) == 0 || slices.Contains(ops, "") {
			t.Fatalf("unresolved audit operation in %s", dir)
		}
		// Multiple paths from one operation can reach the same audit statement.
		// Keep multiplicity across distinct statements, even with equal actions.
		slices.Sort(ops)
		for _, op := range slices.Compact(ops) {
			inv.audits = append(inv.audits, auditSite{operation: op, action: action, transactional: transactional})
		}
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
		case *ast.BasicLit:
			if strings.Contains(strings.ToLower(literal(v)), "insert into memberships") {
				inv.membership = append(inv.membership, site+" insert")
			}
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
				// Inventory the forwarding binding as well as its concrete callers.
				if site == "internal/httpapi.Handle" && types.TypeString(info.TypeOf(fn.X), nil) == "net/http.ServeMux" &&
					identifier(v.Args[0]) == "pattern" {
					inv.raw = append(inv.raw, "RouteMux.Handle pattern")
					break
				}
				inv.raw = append(inv.raw, identifier(fn.X)+" "+literal(v.Args[0]))
			case "CreateWorkspace", "AddMember", "createDemo":
				owner := registeredOperation(stack)
				if owner == "" {
					owner = site
				}
				inv.membership = append(inv.membership, owner+" "+fn.Sel.Name)
			case "InsertAudit":
				// Mandatory store writes return the insert error from the mutation transaction.
				_, returned := stack[len(stack)-1].(*ast.ReturnStmt)
				if returned && len(v.Args) == 3 && types.TypeString(info.TypeOf(v.Args[1]), nil) == "github.com/jackc/pgx/v5.Tx" {
					recordAudit(stack, auditAction(v.Args[2]), true)
				} else if dir == "internal/httpapi" && len(v.Args) == 3 && auditAction(v.Args[2]) != "" && registeredOperation(stack) != "" {
					recordAudit(stack, auditAction(v.Args[2]), false)
				}
			case "audit":
				if dir == "internal/httpapi" {
					recordAudit(stack, literal(v.Args[1]), false)
				}
			case "Do", "Get", "Head", "Post", "PostForm":
				method, ok := info.Uses[fn.Sel].(*types.Func)
				if !ok {
					break
				}
				if recv := method.Signature().Recv(); recv != nil {
					switch types.TypeString(recv.Type(), nil) {
					case "*net/http.Client":
						inv.transports = append(inv.transports, site+" net/http.Client."+fn.Sel.Name)
					case "*github.com/apet97/wrongendpoint/internal/outbound.Client":
						inv.transports = append(inv.transports, site+" outbound.Client."+fn.Sel.Name)
					}
				} else if method.Pkg() != nil && method.Pkg().Path() == "net/http" {
					inv.transports = append(inv.transports, site+" net/http."+fn.Sel.Name)
				}
			case "Seal":
				if dir != "internal/secrets" {
					inv.sealers[site] = true
				}
			case "Dial", "DialContext", "DialTimeout", "DialTLS", "DialTLSContext", "RoundTrip":
				inv.transports = append(inv.transports, site+" "+fn.Sel.Name)
			}
		}
		return true
	})
}

func TestAuditInventoryCountsSitesPerOperation(t *testing.T) {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "audit.go", `package example
		type server struct{}
		func (s *server) audit(_ any, _ string) {}
		func reg(_, _, _ any, _ string, _ func()) {}
		func shared(s *server) {
			s.audit(nil, "example.write")
			s.audit(nil, "example.write")
		}
		func register(s *server, choice bool) {
			reg(nil, nil, nil, "first", func() {
				if choice { shared(s) } else { shared(s) }
			})
			reg(nil, nil, nil, "second", func() { shared(s) })
		}
	`, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{}
	if _, err := conf.Check("example", files, []*ast.File{file}, info); err != nil {
		t.Fatal(err)
	}
	var inv productInventory
	inv.scan(t, file, "internal/httpapi", info)
	want := []auditSite{
		{operation: "first", action: "example.write"}, {operation: "second", action: "example.write"},
		{operation: "first", action: "example.write"}, {operation: "second", action: "example.write"},
	}
	if !slices.Equal(inv.audits, want) {
		t.Fatalf("audit statements by operation: got %v, want %v", inv.audits, want)
	}
}

func discoverProduct(t *testing.T) productInventory {
	t.Helper()
	inv := productInventory{sealers: map[string]bool{}}
	pkgs, err := packages.Load(&packages.Config{Dir: "../..", Mode: packages.LoadSyntax},
		"./cmd/...", "./internal/...", "./pkg/...")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) != 0 {
		t.Fatal("could not type-check the product inventory")
	}
	for _, pkg := range pkgs {
		dir := strings.TrimPrefix(pkg.PkgPath, "github.com/apet97/wrongendpoint/")
		if dir == "internal/testutil" || strings.HasPrefix(dir, "internal/testutil/") {
			continue
		}
		for _, file := range pkg.Syntax {
			inv.scan(t, file, dir, pkg.TypesInfo)
		}
	}
	return inv
}

// These handlers select their audit action at runtime. Read the record for
// each successful request in its workspace, scoped to the affected resource.
func observedDynamicAudits(t *testing.T) map[string]string {
	t.Helper()
	f := newFixture(t, testutil.Options{})
	observed := map[string]string{}
	record := func(op, target string, response *testutil.Resp) {
		t.Helper()
		rows, err := f.env.App.Pool.Query(t.Context(), `SELECT action FROM audit_log
			WHERE workspace_id=$1 AND request_id=$2 AND target_id=$3`,
			f.c.Workspace, response.Header.Get("X-Request-Id"), target)
		if err != nil {
			t.Fatal(err)
		}
		action, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("%s audit: %v", op, err)
		}
		observed[op] = action
	}
	member := invite(t, f.env, f.c, "audit-member@example.org", "member")
	id := member.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	record("update-member", id, f.c.Patch("/workspace/members/"+id, map[string]string{"role": "viewer"}).Want(204))
	record("remove-member", id, f.c.Delete("/workspace/members/"+id).Want(204))

	dest := f.destination("Audit receiver", newSink(t).URL, nil)
	rule := map[string]any{"name": "Queue audit", "kind": "dead_letters_over", "format": "generic",
		"destination_id": dest, "threshold": 1, "cooldown_seconds": 120, "enabled": false}
	created := f.c.Post("/alert-rules", rule).Want(201)
	id = created.Str("id")
	record("create-alert-rule", id, created)
	record("replace-alert-rule", id, f.c.Do("PUT", "/alert-rules/"+id, rule).Want(200))
	return observed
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
	t.Run("required_audits", func(t *testing.T) {
		actions := observedDynamicAudits(t)
		var transactional, handler, dynamic []string
		for _, site := range inv.audits {
			if site.action == "" {
				dynamic = append(dynamic, site.operation)
				site.action = actions[site.operation]
			}
			binding := site.operation + " " + site.action
			if site.transactional {
				transactional = append(transactional, binding)
			} else {
				handler = append(handler, binding)
			}
		}
		if err := compareCases(slices.Collect(maps.Keys(actions)), dynamic); err != nil {
			t.Fatal(err)
		}
		checkInventory(t, transactionalAudits, transactional, "create-workspace workspace.create")
		checkInventory(t, transactionalAudits, transactional, "remove-member member.remove")
		checkInventory(t, handlerAudits, handler, "get-test-case test_case.reveal")
	})
	t.Run("dial_sites", func(t *testing.T) {
		checkInventory(t, transportSites, inv.transports, "internal/outbound.dialPinned net.Dialer")
		checkInventory(t, transportSites, inv.transports, "pkg/client.ExportStream net/http.Client.Do")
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
