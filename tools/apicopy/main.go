// Command apicopy freezes part of a Go package: it copies every top-level
// declaration that a set of root names needs (transitively, with all
// methods of every copied type and the init functions that touch copied
// names) into one standalone file, comments dropped. Contract tests use it
// to keep the control-stream decoder of a release (api/v1/testdata/vNN)
// and read documents of newer builds the way a node that was not upgraded
// does.
//
//	go run ./tools/apicopy -src api/v1 -pkg v47 \
//	    -roots ClusterSnapshot,ControlResponse,Heartbeat,Decode \
//	    -doc "Package v47 is the control stream decoder of release 1.2.1 ..." \
//	    -out api/v1/testdata/v47/v47.go
//
// Run it on the release's own source (a clean checkout of its commit), never
// on a working tree with later changes.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// unit is one copyable declaration: a function, a method, a type spec, a
// value spec, or a whole const block that relies on implicit repetition.
type unit struct {
	key  string // name, "T.method", or "#init<n>"
	recv string // receiver type of a method
	file *ast.File
	decl ast.Decl // printable declaration
	pos  token.Pos
	used bool
}

func main() {
	src := flag.String("src", "api/v1", "package directory to copy from")
	pkg := flag.String("pkg", "", "package name of the copy")
	roots := flag.String("roots", "", "comma-separated root names")
	doc := flag.String("doc", "", "package comment (without //)")
	out := flag.String("out", "", "output file (default stdout)")
	flag.Parse()
	if *pkg == "" || *roots == "" {
		fmt.Fprintln(os.Stderr, "apicopy: -pkg and -roots are required")
		os.Exit(2)
	}
	b, err := run(*src, *pkg, strings.Split(*roots, ","), *doc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "apicopy:", err)
		os.Exit(1)
	}
	if *out == "" {
		os.Stdout.Write(b)
		return
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "apicopy:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*out, b, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "apicopy:", err)
		os.Exit(1)
	}
}

func run(dir, pkg string, roots []string, doc string) ([]byte, error) {
	fset := token.NewFileSet()
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var units []*unit
	byKey := map[string][]*unit{}
	methods := map[string][]*unit{}
	var inits []*unit
	add := func(u *unit) {
		units = append(units, u)
		switch {
		case u.recv != "":
			methods[u.recv] = append(methods[u.recv], u)
		case strings.HasPrefix(u.key, "#init"):
			inits = append(inits, u)
		default:
			byKey[u.key] = append(byKey[u.key], u)
		}
	}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				u := &unit{key: d.Name.Name, file: f, decl: d, pos: d.Pos()}
				if d.Recv != nil && len(d.Recv.List) > 0 {
					u.recv = recvName(d.Recv.List[0].Type)
					u.key = u.recv + "." + d.Name.Name
				} else if d.Name.Name == "init" {
					u.key = fmt.Sprintf("#init%d", len(inits))
				}
				add(u)
			case *ast.GenDecl:
				if d.Tok == token.IMPORT {
					continue
				}
				if d.Tok == token.CONST && implicit(d) {
					// iota and repeated values only work as one block.
					for _, s := range d.Specs {
						for _, n := range s.(*ast.ValueSpec).Names {
							add(&unit{key: n.Name, file: f, decl: d, pos: d.Pos()})
						}
					}
					continue
				}
				for _, s := range d.Specs {
					one := &ast.GenDecl{Tok: d.Tok, Specs: []ast.Spec{s}}
					switch s := s.(type) {
					case *ast.TypeSpec:
						add(&unit{key: s.Name.Name, file: f, decl: one, pos: s.Pos()})
					case *ast.ValueSpec:
						for _, n := range s.Names {
							add(&unit{key: n.Name, file: f, decl: one, pos: s.Pos()})
						}
					}
				}
			}
		}
	}

	// Transitive closure from the roots.
	var queue []*unit
	mark := func(u *unit) {
		if !u.used {
			u.used = true
			queue = append(queue, u)
		}
	}
	use := func(name string) {
		for _, u := range byKey[name] {
			mark(u)
		}
	}
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if len(byKey[r]) == 0 {
			return nil, fmt.Errorf("root %q not found in %s", r, dir)
		}
		use(r)
	}
	imports := map[string]string{} // path -> name ("" = default)
	for {
		for len(queue) > 0 {
			u := queue[0]
			queue = queue[1:]
			refs, imps := deps(u)
			for _, n := range refs {
				use(n)
			}
			for p, n := range imps {
				imports[p] = n
			}
			if _, isType := typeName(u); isType {
				for _, m := range methods[u.key] {
					mark(m)
				}
			}
		}
		// init functions that touch a copied name (such as registering an
		// ID prefix) come along.
		grew := false
		for _, u := range inits {
			if u.used {
				continue
			}
			refs, _ := deps(u)
			if slices.ContainsFunc(refs, func(n string) bool {
				return slices.ContainsFunc(byKey[n], func(x *unit) bool { return x.used })
			}) {
				mark(u)
				grew = true
			}
		}
		if !grew && len(queue) == 0 {
			break
		}
	}

	var buf bytes.Buffer
	if doc != "" {
		for _, l := range strings.Split(doc, "\n") {
			buf.WriteString(strings.TrimRight("// "+l, " ") + "\n")
		}
	}
	fmt.Fprintf(&buf, "package %s\n\n", pkg)
	if len(imports) > 0 {
		paths := make([]string, 0, len(imports))
		for p := range imports {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		buf.WriteString("import (\n")
		for _, p := range paths {
			if n := imports[p]; n != "" {
				fmt.Fprintf(&buf, "\t%s %q\n", n, p)
			} else {
				fmt.Fprintf(&buf, "\t%q\n", p)
			}
		}
		buf.WriteString(")\n\n")
	}
	printed := map[ast.Decl]bool{}
	slices.SortStableFunc(units, func(a, b *unit) int { return int(a.pos - b.pos) })
	for _, u := range units {
		if !u.used || printed[u.decl] {
			continue
		}
		printed[u.decl] = true
		stripComments(u.decl)
		if err := printer.Fprint(&buf, fset, u.decl); err != nil {
			return nil, err
		}
		buf.WriteString("\n\n")
	}
	return format.Source(buf.Bytes())
}

func recvName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.StarExpr:
		return recvName(e.X)
	case *ast.IndexExpr:
		return recvName(e.X)
	case *ast.IndexListExpr:
		return recvName(e.X)
	case *ast.Ident:
		return e.Name
	}
	return ""
}

func typeName(u *unit) (string, bool) {
	if g, ok := u.decl.(*ast.GenDecl); ok && g.Tok == token.TYPE {
		return u.key, true
	}
	return "", false
}

// implicit reports a const block whose specs repeat an earlier value
// (iota style).
func implicit(d *ast.GenDecl) bool {
	for _, s := range d.Specs {
		vs := s.(*ast.ValueSpec)
		if len(vs.Values) == 0 {
			return true
		}
		found := false
		ast.Inspect(vs, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "iota" {
				found = true
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

// deps lists the top-level names and imports u refers to. Local names that
// shadow top-level ones only make the copy larger, never wrong.
func deps(u *unit) (names []string, imports map[string]string) {
	importNames := map[string]string{} // local name -> path
	explicit := map[string]string{}
	for _, is := range u.file.Imports {
		p, _ := strconv.Unquote(is.Path.Value)
		n := p[strings.LastIndex(p, "/")+1:]
		if is.Name != nil {
			n = is.Name.Name
			explicit[p] = n
		}
		importNames[n] = p
	}
	imports = map[string]string{}
	var walk func(n ast.Node) bool
	walk = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := n.X.(*ast.Ident); ok {
				if p, ok := importNames[id.Name]; ok {
					imports[p] = explicit[p]
					return false
				}
			}
			ast.Inspect(n.X, walk)
			return false
		case *ast.Ident:
			names = append(names, n.Name)
		}
		return true
	}
	ast.Inspect(u.decl, walk)
	return names, imports
}

// stripComments drops doc and line comments so the copy carries code only.
func stripComments(n ast.Node) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			n.Doc = nil
		case *ast.GenDecl:
			n.Doc = nil
		case *ast.TypeSpec:
			n.Doc, n.Comment = nil, nil
		case *ast.ValueSpec:
			n.Doc, n.Comment = nil, nil
		case *ast.Field:
			n.Doc, n.Comment = nil, nil
		}
		return true
	})
}
