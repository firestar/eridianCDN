package mcpmodules_test

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Route discovery for the MCP parity tests. Two sources, unioned:
//
//  1. Registrations: every X.Handle / X.HandleFunc call in a non-test Go
//     file under internal/ (MCP packages included: the OAuth consent API
//     lives there). Its pattern argument is evaluated statically: string
//     literals, constants (this package or an imported eridian package),
//     "+" concatenation, local variables, range variables over literal
//     tables (strings, map keys, struct fields such as op.path) and
//     parameters of helpers (read/edit/handle closures or functions),
//     resolved through every call site. A pattern that cannot be evaluated
//     fails the test unless its file is listed in manualRoutes.
//  2. Literals (the original scan, a backstop): every "METHOD /api/v1/..."
//     string literal in a non-test, non-MCP Go file under internal/.
//
// A registered pattern without a method ("/api/v1/x") serves every method
// and is kept as written.

var routeLit = regexp.MustCompile(`^(?:(GET|PUT|POST|PATCH|DELETE|HEAD) )?(/api/v1/[^ ]*)$`)

// manualRoutes lists routes whose registration the scan cannot evaluate,
// keyed by the registering file (relative to internal/). Empty today.
var manualRoutes = map[string][]string{}

type scanPkg struct {
	files  []*ast.File
	values map[string]scanExpr      // package-level const/var -> value
	funcs  map[string]*ast.FuncDecl // by name (methods too)
	types  map[string]ast.Expr      // type name -> type expression
}

type scanExpr struct {
	e ast.Expr
	f *ast.File
}

type routeScanner struct {
	modRoot, modPath string
	pkgs             map[string]*scanPkg  // dir -> package
	fileDir          map[*ast.File]string // file -> package dir
	parents          map[*ast.File]map[ast.Node]ast.Node
	fset             *token.FileSet
	unresolved       map[string]string // "file:line" -> expression
}

func newRouteScanner(t *testing.T) *routeScanner {
	t.Helper()
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^module\s+(\S+)`).FindSubmatch(mod)
	if m == nil {
		t.Fatal("no module line in go.mod")
	}
	return &routeScanner{modRoot: "../..", modPath: string(m[1]), pkgs: map[string]*scanPkg{},
		fileDir: map[*ast.File]string{}, parents: map[*ast.File]map[ast.Node]ast.Node{},
		fset: token.NewFileSet(), unresolved: map[string]string{}}
}

func (s *routeScanner) pkg(dir string) *scanPkg {
	dir = filepath.Clean(dir)
	if p, ok := s.pkgs[dir]; ok {
		return p
	}
	p := &scanPkg{values: map[string]scanExpr{}, funcs: map[string]*ast.FuncDecl{}, types: map[string]ast.Expr{}}
	s.pkgs[dir] = p
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(s.fset, filepath.Join(dir, n), nil, 0)
		if err != nil {
			continue
		}
		s.fileDir[f] = dir
		p.files = append(p.files, f)
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				p.funcs[d.Name.Name] = d
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					switch sp := sp.(type) {
					case *ast.ValueSpec:
						for i, id := range sp.Names {
							if i < len(sp.Values) {
								p.values[id.Name] = scanExpr{sp.Values[i], f}
							}
						}
					case *ast.TypeSpec:
						p.types[sp.Name.Name] = sp.Type
					}
				}
			}
		}
	}
	return p
}

func (s *routeScanner) parentsOf(f *ast.File) map[ast.Node]ast.Node {
	if m, ok := s.parents[f]; ok {
		return m
	}
	m := map[ast.Node]ast.Node{}
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		if len(stack) > 0 {
			m[n] = stack[len(stack)-1]
		}
		stack = append(stack, n)
		return true
	})
	s.parents[f] = m
	return m
}

// importDir maps an import name used in f to the package directory.
func (s *routeScanner) importDir(f *ast.File, name string) (string, bool) {
	for _, im := range f.Imports {
		path, _ := strconv.Unquote(im.Path.Value)
		local := filepath.Base(path)
		if im.Name != nil {
			local = im.Name.Name
		}
		if local != name {
			continue
		}
		if rest, ok := strings.CutPrefix(path, s.modPath+"/"); ok {
			return filepath.Join(s.modRoot, rest), true
		}
		return "", false
	}
	return "", false
}

// eval returns every string e can take, or ok=false.
func (s *routeScanner) eval(e ast.Expr, f *ast.File, depth int) ([]string, bool) {
	if depth > 16 {
		return nil, false
	}
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return nil, false
		}
		v, err := strconv.Unquote(e.Value)
		return []string{v}, err == nil
	case *ast.ParenExpr:
		return s.eval(e.X, f, depth+1)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return nil, false
		}
		xs, ok := s.eval(e.X, f, depth+1)
		if !ok {
			return nil, false
		}
		ys, ok := s.eval(e.Y, f, depth+1)
		if !ok {
			return nil, false
		}
		var out []string
		for _, x := range xs {
			for _, y := range ys {
				out = append(out, x+y)
			}
		}
		return out, true
	case *ast.Ident:
		return s.evalIdent(e, f, depth)
	case *ast.SelectorExpr:
		if x, ok := e.X.(*ast.Ident); ok && x.Obj == nil {
			if dir, ok := s.importDir(f, x.Name); ok {
				if v, ok := s.pkg(dir).values[e.Sel.Name]; ok {
					return s.eval(v.e, v.f, depth+1)
				}
				return nil, false
			}
		}
		// struct field of a range variable over a literal table
		elems, elemType, ef, ok := s.rangeElems(e.X, f, depth)
		if !ok {
			return nil, false
		}
		var out []string
		for _, el := range elems {
			cl, ok := el.(*ast.CompositeLit)
			if !ok {
				return nil, false
			}
			v, ok := s.field(cl, elemType, e.Sel.Name, ef)
			if !ok {
				return nil, false
			}
			vs, ok := s.eval(v, ef, depth+1)
			if !ok {
				return nil, false
			}
			out = append(out, vs...)
		}
		return out, true
	}
	return nil, false
}

func (s *routeScanner) evalIdent(id *ast.Ident, f *ast.File, depth int) ([]string, bool) {
	if id.Obj == nil {
		if v, ok := s.pkg(s.fileDir[f]).values[id.Name]; ok {
			return s.eval(v.e, v.f, depth+1)
		}
		return nil, false
	}
	var init ast.Expr
	switch d := id.Obj.Decl.(type) {
	case *ast.ValueSpec:
		for i, n := range d.Names {
			if n.Name == id.Name && i < len(d.Values) {
				init = d.Values[i]
			}
		}
	case *ast.AssignStmt:
		i := identIndex(d.Lhs, id.Name)
		if i < 0 {
			return nil, false
		}
		if u, ok := d.Rhs[0].(*ast.UnaryExpr); ok && u.Op == token.RANGE {
			cl, ok := s.composite(u.X, f, depth)
			if !ok {
				return nil, false
			}
			var out []string
			for _, el := range cl.Elts {
				v := el
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					v = kv.Value
					if i == 0 {
						v = kv.Key
					}
				} else if i == 0 {
					return nil, false // slice index
				}
				vs, ok := s.eval(v, f, depth+1)
				if !ok {
					return nil, false
				}
				out = append(out, vs...)
			}
			return out, true
		}
		if len(d.Rhs) == len(d.Lhs) {
			init = d.Rhs[i]
		}
	case *ast.Field:
		return s.evalParam(id, d, f, depth)
	}
	if init == nil {
		return nil, false
	}
	// The initial value plus every later plain assignment
	// (base := a; if group { base = b }).
	exprs := []ast.Expr{init}
	ast.Inspect(f, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || as.Tok != token.ASSIGN {
			return true
		}
		for i, l := range as.Lhs {
			if l, ok := l.(*ast.Ident); ok && l.Obj == id.Obj {
				if len(as.Rhs) != len(as.Lhs) {
					exprs = append(exprs, nil)
				} else {
					exprs = append(exprs, as.Rhs[i])
				}
			}
		}
		return true
	})
	var out []string
	for _, e := range exprs {
		if e == nil {
			return nil, false
		}
		vs, ok := s.eval(e, f, depth+1)
		if !ok {
			return nil, false
		}
		out = append(out, vs...)
	}
	return out, true
}

func identIndex(l []ast.Expr, name string) int {
	for i, x := range l {
		if x, ok := x.(*ast.Ident); ok && x.Name == name {
			return i
		}
	}
	return -1
}

// composite resolves e to a composite literal (directly or via a variable).
func (s *routeScanner) composite(e ast.Expr, f *ast.File, depth int) (*ast.CompositeLit, bool) {
	switch e := e.(type) {
	case *ast.CompositeLit:
		return e, true
	case *ast.Ident:
		if e.Obj == nil {
			return nil, false
		}
		switch d := e.Obj.Decl.(type) {
		case *ast.ValueSpec:
			for i, n := range d.Names {
				if n.Name == e.Name && i < len(d.Values) {
					return s.composite(d.Values[i], f, depth+1)
				}
			}
		case *ast.AssignStmt:
			if i := identIndex(d.Lhs, e.Name); i >= 0 && len(d.Rhs) == len(d.Lhs) {
				return s.composite(d.Rhs[i], f, depth+1)
			}
		}
	}
	return nil, false
}

// rangeElems resolves x, a range value variable, to the elements of the
// literal table it ranges over and the table's element type.
func (s *routeScanner) rangeElems(x ast.Expr, f *ast.File, depth int) ([]ast.Expr, ast.Expr, *ast.File, bool) {
	id, ok := x.(*ast.Ident)
	if !ok || id.Obj == nil {
		return nil, nil, nil, false
	}
	d, ok := id.Obj.Decl.(*ast.AssignStmt)
	if !ok || identIndex(d.Lhs, id.Name) != 1 {
		return nil, nil, nil, false
	}
	u, ok := d.Rhs[0].(*ast.UnaryExpr)
	if !ok || u.Op != token.RANGE {
		return nil, nil, nil, false
	}
	cl, ok := s.composite(u.X, f, depth)
	if !ok {
		return nil, nil, nil, false
	}
	var elem ast.Expr
	switch t := cl.Type.(type) {
	case *ast.ArrayType:
		elem = t.Elt
	case *ast.MapType:
		elem = t.Value
	default:
		return nil, nil, nil, false
	}
	var elems []ast.Expr
	for _, el := range cl.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			el = kv.Value
		}
		elems = append(elems, el)
	}
	return elems, elem, f, true
}

// field returns the value of field name in cl, a literal of type typ.
func (s *routeScanner) field(cl *ast.CompositeLit, typ ast.Expr, name string, f *ast.File) (ast.Expr, bool) {
	if len(cl.Elts) > 0 {
		if _, keyed := cl.Elts[0].(*ast.KeyValueExpr); keyed {
			for _, el := range cl.Elts {
				kv := el.(*ast.KeyValueExpr)
				if k, ok := kv.Key.(*ast.Ident); ok && k.Name == name {
					return kv.Value, true
				}
			}
			return nil, false
		}
	}
	if st, ok := typ.(*ast.StarExpr); ok {
		typ = st.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		typ = s.pkg(s.fileDir[f]).types[id.Name]
	}
	st, ok := typ.(*ast.StructType)
	if !ok {
		return nil, false
	}
	i := 0
	for _, fl := range st.Fields.List {
		names := fl.Names
		if len(names) == 0 {
			names = []*ast.Ident{{Name: ""}}
		}
		for _, n := range names {
			if n.Name == name {
				if i < len(cl.Elts) {
					return cl.Elts[i], true
				}
				return nil, false
			}
			i++
		}
	}
	return nil, false
}

// evalParam resolves a function parameter through every call site.
func (s *routeScanner) evalParam(id *ast.Ident, field *ast.Field, f *ast.File, depth int) ([]string, bool) {
	par := s.parentsOf(f)
	fl, ok := par[field].(*ast.FieldList)
	if !ok {
		return nil, false
	}
	ft, ok := par[fl].(*ast.FuncType)
	if !ok || ft.Params != fl {
		return nil, false
	}
	idx := 0
	found := false
	for _, fd := range fl.List {
		for _, n := range fd.Names {
			if n.Name == id.Name {
				found = true
				break
			}
			idx++
		}
		if found {
			break
		}
	}
	if !found {
		return nil, false
	}
	type site struct {
		call *ast.CallExpr
		f    *ast.File
	}
	var sites []site
	switch fn := par[ft].(type) {
	case *ast.FuncLit:
		var obj *ast.Object
		switch d := par[fn].(type) {
		case *ast.AssignStmt:
			for i, r := range d.Rhs {
				if r == fn && i < len(d.Lhs) {
					if l, ok := d.Lhs[i].(*ast.Ident); ok {
						obj = l.Obj
					}
				}
			}
		case *ast.ValueSpec:
			for i, r := range d.Values {
				if r == fn && i < len(d.Names) {
					obj = d.Names[i].Obj
				}
			}
		}
		if obj == nil {
			return nil, false
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if x, ok := c.Fun.(*ast.Ident); ok && x.Obj == obj {
					sites = append(sites, site{c, f})
				}
			}
			return true
		})
	case *ast.FuncDecl:
		for _, pf := range s.pkg(s.fileDir[f]).files {
			ast.Inspect(pf, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch x := c.Fun.(type) {
				case *ast.Ident:
					if fn.Recv == nil && x.Name == fn.Name.Name {
						sites = append(sites, site{c, pf})
					}
				case *ast.SelectorExpr:
					if fn.Recv != nil && x.Sel.Name == fn.Name.Name {
						sites = append(sites, site{c, pf})
					}
				}
				return true
			})
		}
	default:
		return nil, false
	}
	if len(sites) == 0 {
		return nil, false
	}
	var out []string
	for _, st := range sites {
		if idx >= len(st.call.Args) {
			return nil, false
		}
		vs, ok := s.eval(st.call.Args[idx], st.f, depth+1)
		if !ok {
			return nil, false
		}
		out = append(out, vs...)
	}
	return out, true
}

// registeredRoutes returns route -> registering file (relative to
// internal/) from both discovery sources.
func registeredRoutes(t *testing.T) map[string]string {
	t.Helper()
	s := newRouteScanner(t)
	out := map[string]string{}
	root := ".."
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			s.pkg(path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for dir, p := range s.pkgs {
		rel, _ := filepath.Rel(root, dir)
		if strings.HasPrefix(rel, "..") {
			continue // imported from outside internal/: constants only
		}
		mcp := strings.HasPrefix(rel, "mcp")
		for _, f := range p.files {
			file, _ := filepath.Rel(root, s.fset.File(f.Pos()).Name())
			prefix := map[ast.Node]bool{} // "POST /api/v1/x/{id}/"+op.path: evaluated as a whole
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.BinaryExpr:
					if n.Op == token.ADD {
						prefix[n.X] = true
					}
				case *ast.BasicLit:
					if mcp || n.Kind != token.STRING || prefix[n] {
						return true
					}
					if v, err := strconv.Unquote(n.Value); err == nil {
						if m := routeLit.FindStringSubmatch(v); m != nil && m[1] != "" {
							out[v] = file
						}
					}
				case *ast.CallExpr:
					sel, ok := n.Fun.(*ast.SelectorExpr)
					if !ok || (sel.Sel.Name != "Handle" && sel.Sel.Name != "HandleFunc") || len(n.Args) != 2 || isContext(n.Args[0]) {
						return true
					}
					vs, ok := s.eval(n.Args[0], f, 0)
					if !ok {
						if _, manual := manualRoutes[file]; !manual {
							var b bytes.Buffer
							_ = printer.Fprint(&b, s.fset, n.Args[0])
							s.unresolved[file+":"+strconv.Itoa(s.fset.Position(n.Pos()).Line)] = b.String()
						}
						return true
					}
					for _, v := range vs {
						if routeLit.MatchString(v) {
							out[v] = file
						}
					}
				}
				return true
			})
		}
	}
	for file, routes := range manualRoutes {
		for _, r := range routes {
			out[r] = file
		}
	}
	for at, expr := range s.unresolved {
		t.Errorf("%s: cannot evaluate route pattern %s statically: teach routescan_test.go the pattern or list the file's routes in manualRoutes", at, expr)
	}
	return out
}

// isContext reports whether e is a context.Context parameter (slog's
// Handler.Handle(ctx, record), not a mux registration).
func isContext(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	if !ok || id.Obj == nil {
		return false
	}
	fd, ok := id.Obj.Decl.(*ast.Field)
	if !ok {
		return false
	}
	sel, ok := fd.Type.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Context"
}

// authPublicRoutes returns the keys of auth.publicRoutes (internal/auth),
// the routes the auth layer serves without a session.
func authPublicRoutes(t *testing.T) map[string]bool {
	t.Helper()
	s := newRouteScanner(t)
	v, ok := s.pkg("../auth").values["publicRoutes"]
	if !ok {
		t.Fatal("internal/auth has no publicRoutes")
	}
	cl, ok := s.composite(v.e, v.f, 0)
	if !ok {
		t.Fatal("auth.publicRoutes is not a literal")
	}
	out := map[string]bool{}
	for _, el := range cl.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			t.Fatal("auth.publicRoutes element is not key: value")
		}
		ks, ok := s.eval(kv.Key, v.f, 0)
		if !ok {
			t.Fatal("auth.publicRoutes key is not a constant")
		}
		for _, k := range ks {
			out[k] = true
		}
	}
	return out
}
