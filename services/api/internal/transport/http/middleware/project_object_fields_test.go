package middleware

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// These tests read the source of the handlers and the request types, so that a
// new id field in a request body fails here until somebody decides what it must
// belong to, wherever in the body it sits.

// requestsOutsideProjects are request types of routes that are not under a
// project, so the guard never sees them.
var requestsOutsideProjects = map[string]bool{
	"InstallPluginRequest":                true,
	"ReplaceUserGlobalRolesRequest":       true,
	"UpdatePluginRequest":                 true,
	"UpdatePluginExtensionSettingRequest": true,
}

// handlersOutsideProjects are handler files without a project route.
var handlersOutsideProjects = map[string]bool{
	"nexus_webhook_handler.go": true,
	"oidc_handler.go":          true,
}

func TestBodyRules_CoverEveryRequestField(t *testing.T) {
	fields, unread := requestIDFields(t, "../dto", "../handler", "../../../domain")
	for _, where := range unread {
		t.Errorf("%s: cannot tell which fields this has; use a struct type of dto, handler or a domain package", where)
	}
	if len(fields) < 30 {
		t.Fatalf("expected to find the request types, found only %v", fields)
	}
	for _, field := range fields {
		_, checked := bodyRules[field.name()]
		_, explained := bodyFieldsWithoutRule[field.name()]
		switch {
		case checked && explained:
			t.Errorf("%s is in both maps", field.name())
		case explained:
		case !checked:
			t.Errorf("%s: add %s to bodyRules, or to bodyFieldsWithoutRule with a reason", field, field.name())
		default:
			id := uuid.NewString()
			named := make(map[string][]string)
			collectBodyIDs(field.sampleBody(t, id), maxBodyDepth, named)
			if !slices.Contains(named[field.name()], id) {
				t.Errorf("%s: the guard does not read ids there; add the field holding it to bodyContainers, or raise maxBodyDepth", field)
			}
		}
	}
}

// The scan must see an id wherever a request can hold one. Otherwise the test
// above passes because it looked at nothing.
func TestRequestIDFields_SeesEveryShape(t *testing.T) {
	dir := t.TempDir()
	for name, source := range map[string]string{
		"dto/types.go": `package dto
type Leaf struct { LeafID uuid.UUID ` + "`json:\"leaf_id\"`" + ` }
type Base struct { BaseID uuid.UUID ` + "`json:\"base_id,omitempty\"`" + ` }
type Alias = savedom.Filters
type Loop struct { Next *Loop ` + "`json:\"next\"`" + `; LoopID string ` + "`json:\"loop_id\"`" + ` }
type SaveRequest struct {
	Base
	Plain    string            ` + "`json:\"plain\"`" + `
	Hidden   uuid.UUID         ` + "`json:\"-\"`" + `
	Single   Leaf              ` + "`json:\"single\"`" + `
	Pointer  *Leaf             ` + "`json:\"pointer\"`" + `
	List     []Leaf            ` + "`json:\"list\"`" + `
	Pointers []*Leaf           ` + "`json:\"pointers\"`" + `
	ListPtr  *[]Leaf           ` + "`json:\"list_ptr\"`" + `
	ByName   map[string]Leaf   ` + "`json:\"by_name\"`" + `
	Inline   struct { InlineID string ` + "`json:\"inline_id\"`" + ` } ` + "`json:\"inline\"`" + `
	Owner    uuid.UUID         ` + "`json:\"owner\"`" + `
	Owners   []uuid.UUID       ` + "`json:\"owners\"`" + `
	Cleared  OptionalUUID      ` + "`json:\"cleared\"`" + `
	Loop     Loop              ` + "`json:\"loop\"`" + `
	Filters *Alias             ` + "`json:\"filters\"`" + `
	Unknown *elsewhere.Thing   ` + "`json:\"unknown\"`" + `
	UntaggedID uuid.UUID
}
type Renamed struct { RenamedID string ` + "`json:\"renamed_id\"`" + ` }
type SaveResponse struct { ResponseID string ` + "`json:\"response_id\"`" + ` }`,
		// A name that also exists in dto, to show that packages are kept apart.
		"domain/save/types.go": `package savedom
type Filters struct { Leaf *Leaf ` + "`json:\"leaf\"`" + ` }
type Leaf struct { FarID string ` + "`json:\"far_id\"`" + ` }`,
		"handler/save_handler.go": `package handler
type local struct { LocalID string ` + "`json:\"local_id\"`" + ` }
func (h *H) Save(w http.ResponseWriter, r *http.Request) {
	var body struct { Nested *struct { DeepID string ` + "`json:\"deep_id\"`" + ` } ` + "`json:\"nested\"`" + ` }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil { return }
	var mine local
	json.Unmarshal(raw, &mine)
	var renamed dto.Renamed
	middleware.BindJSON(w, r, &renamed)
	short := dto.Leaf{}
	middleware.BindJSON(w, r, &short)
	var anything map[string]any
	middleware.BindJSON(w, r, &anything)
}`,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fields, unread := requestIDFields(t, filepath.Join(dir, "dto"), filepath.Join(dir, "handler"), filepath.Join(dir, "domain"))
	var got []string
	for _, field := range fields {
		got = append(got, field.String())
	}
	want := []string{
		"Renamed: renamed_id",
		"SaveRequest: UntaggedID", "SaveRequest: base_id", "SaveRequest: by_name.*.leaf_id", "SaveRequest: cleared",
		"SaveRequest: filters.leaf.far_id", "SaveRequest: inline.inline_id", "SaveRequest: list.leaf_id", "SaveRequest: list_ptr.leaf_id",
		"SaveRequest: loop.loop_id", "SaveRequest: owner", "SaveRequest: owners", "SaveRequest: pointer.leaf_id",
		"SaveRequest: pointers.leaf_id", "SaveRequest: single.leaf_id",
		"Leaf: leaf_id", "local: local_id", "save_handler.go body: nested.deep_id",
	}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	sort.Strings(unread)
	if want := []string{"SaveRequest: unknown is elsewhere.Thing", "save_handler.go: Save decodes into anything"}; !reflect.DeepEqual(unread, want) {
		t.Errorf("unread = %q, want %q", unread, want)
	}
}

// bodyStep is one field on the way to an id: its JSON name and whether its
// value is a list or a map of the next step.
type bodyStep struct {
	name        string
	list, byKey bool
}

// idField is one field of a request body that holds an id or a list of ids.
type idField struct {
	request string
	path    []bodyStep
}

func (f idField) name() string { return f.path[len(f.path)-1].name }

func (f idField) String() string {
	names := make([]string, 0, len(f.path))
	for _, step := range f.path {
		names = append(names, step.name)
		if step.byKey {
			names = append(names, "*")
		}
	}
	return f.request + ": " + strings.Join(names, ".")
}

// sampleBody is a request body that holds id in this field and nothing else.
func (f idField) sampleBody(t *testing.T, id string) json.RawMessage {
	t.Helper()
	var value any = id
	for _, step := range slices.Backward(f.path) {
		if step.byKey {
			value = map[string]any{"key": value}
		}
		if step.list {
			value = []any{value}
		}
		value = map[string]any{step.name: value}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode %s: %v", f, err)
	}
	return raw
}

// requestIDFields returns every id field of a request body: of the types named
// "...Request", and of whatever else a handler decodes JSON into. Variables and
// fields whose content cannot be read from the source are returned as unread.
func requestIDFields(t *testing.T, dtoDir, handlerDir, domainDir string) (fields []idField, unread []string) {
	t.Helper()
	scan := &requestScan{types: map[string]goType{}, seen: map[string]bool{}}
	dtoFiles, handlerFiles := parseDir(t, dtoDir), parseDir(t, handlerDir)
	packages := []map[string]*ast.File{dtoFiles, handlerFiles}
	domains, err := filepath.Glob(filepath.Join(domainDir, "*"))
	if err != nil || len(domains) == 0 {
		t.Fatalf("list %s: found %v, %v", domainDir, domains, err)
	}
	for _, dir := range domains {
		packages = append(packages, parseDir(t, dir))
	}
	for _, files := range packages {
		for _, file := range files {
			ast.Inspect(file, func(n ast.Node) bool {
				if spec, ok := n.(*ast.TypeSpec); ok {
					scan.types[file.Name.Name+"."+spec.Name.Name] = goType{file.Name.Name, spec.Type}
				}
				return true
			})
		}
	}
	for _, file := range dtoFiles {
		ast.Inspect(file, func(n ast.Node) bool {
			if spec, ok := n.(*ast.TypeSpec); ok && strings.HasSuffix(spec.Name.Name, "Request") {
				scan.request(spec.Name.Name, goType{file.Name.Name, spec.Type})
			}
			return true
		})
	}
	for name, file := range handlerFiles {
		if handlersOutsideProjects[name] {
			continue
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				scan.decodes(name, file.Name.Name, fn)
			}
		}
	}
	sort.Slice(scan.found, func(i, j int) bool { return scan.found[i].String() < scan.found[j].String() })
	return scan.found, scan.unread
}

func parseDir(t *testing.T, dir string) map[string]*ast.File {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatalf("list %s: %v", dir, err)
	}
	files := map[string]*ast.File{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		files[filepath.Base(path)] = file
	}
	return files
}

// goType is a type expression and the package it is written in, which is where
// its unqualified names are looked up.
type goType struct {
	pkg  string
	expr ast.Expr
}

type requestScan struct {
	types  map[string]goType // every type of the scanned packages, as pkg.Name
	seen   map[string]bool   // requests already scanned
	found  []idField
	unread []string
}

// plainPackages declare types that hold one value, not fields.
var plainPackages = map[string]bool{"uuid": true, "time": true, "json": true}

// decodes scans the variables that fn decodes JSON into.
func (s *requestScan) decodes(file, pkg string, fn *ast.FuncDecl) {
	declared := map[string]ast.Expr{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ValueSpec:
			for _, name := range n.Names {
				declared[name.Name] = n.Type
			}
		case *ast.AssignStmt:
			if n.Tok != token.DEFINE || len(n.Lhs) != len(n.Rhs) {
				return true
			}
			for i, value := range n.Rhs {
				if name, ok := n.Lhs[i].(*ast.Ident); ok {
					if literal, ok := value.(*ast.CompositeLit); ok {
						declared[name.Name] = literal.Type
					}
				}
			}
		case *ast.CallExpr:
			function, target := decodeTarget(n)
			if target == "" {
				return true
			}
			body := goType{pkg, declared[target]}
			label := fmt.Sprintf("%s %s", file, target)
			if name := typeName(body.expr); name != "" {
				label = name
			}
			if _, ok := s.resolve(body).expr.(*ast.StructType); ok {
				s.request(label, body)
			} else if function != "Unmarshal" { // used for values taken out of a request already read
				s.unread = append(s.unread, fmt.Sprintf("%s: %s decodes into %s", file, fn.Name.Name, target))
			}
		}
		return true
	})
}

// decodeTarget returns the function and x for BindJSON(…, &x), Decode(&x) and
// Unmarshal(…, &x).
func decodeTarget(call *ast.CallExpr) (function, variable string) {
	fn, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || len(call.Args) == 0 {
		return "", ""
	}
	switch fn.Sel.Name {
	case "BindJSON", "Decode", "Unmarshal":
	default:
		return "", ""
	}
	pointer, ok := call.Args[len(call.Args)-1].(*ast.UnaryExpr)
	if !ok || pointer.Op != token.AND {
		return "", ""
	}
	target, ok := pointer.X.(*ast.Ident)
	if !ok {
		return "", ""
	}
	return fn.Sel.Name, target.Name
}

func (s *requestScan) request(name string, body goType) {
	if requestsOutsideProjects[name] || s.seen[name] {
		return
	}
	s.seen[name] = true
	s.visit(name, nil, body, nil)
}

// visit walks the fields of a struct type. open holds the named types being
// walked, so that a type that contains itself ends.
func (s *requestScan) visit(request string, path []bodyStep, t goType, open []string) {
	if name := t.qualifiedName(); name != "" {
		if slices.Contains(open, name) {
			return
		}
		open = append(slices.Clone(open), name)
	}
	resolved := s.resolve(t)
	body, ok := resolved.expr.(*ast.StructType)
	if !ok {
		if outside, ok := resolved.expr.(*ast.SelectorExpr); ok && !plainPackages[resolved.qualifier()] {
			s.unread = append(s.unread, idField{request, path}.String()+" is "+resolved.qualifier()+"."+outside.Sel.Name)
		}
		return
	}
	for _, field := range body.Fields.List {
		tag := ""
		if field.Tag != nil {
			tag, _, _ = strings.Cut(reflect.StructTag(strings.Trim(field.Tag.Value, "`")).Get("json"), ",")
		}
		if tag == "-" {
			continue
		}
		if len(field.Names) == 0 && tag == "" {
			s.visit(request, path, goType{resolved.pkg, field.Type}, open) // embedded: its fields are ours
			continue
		}
		names := []string{tag}
		if tag == "" {
			names = nil
			for _, name := range field.Names {
				names = append(names, name.Name)
			}
		}
		step, element := container(field.Type)
		for _, name := range names {
			step.name = name
			here := append(slices.Clone(path), step)
			if isIDName(name) || isIDType(element) {
				here[len(here)-1] = bodyStep{name: name}
				s.found = append(s.found, idField{request: request, path: here})
				continue
			}
			s.visit(request, here, goType{resolved.pkg, element}, open)
		}
	}
}

// container strips pointers, lists and maps off a field's type.
func container(expr ast.Expr) (step bodyStep, element ast.Expr) {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.ArrayType:
			step.list, expr = true, e.Elt
		case *ast.MapType:
			step.byKey, expr = true, e.Value
		default:
			return step, expr
		}
	}
}

// resolve follows pointers and type names to the type they stand for.
func (s *requestScan) resolve(t goType) goType {
	for range 10 {
		if pointer, ok := t.expr.(*ast.StarExpr); ok {
			t.expr = pointer.X
			continue
		}
		next, ok := s.types[t.qualifiedName()]
		if !ok {
			return t
		}
		t = next
	}
	return t
}

// qualifier is the package a type name belongs to.
func (t goType) qualifier() string {
	if selector, ok := t.expr.(*ast.SelectorExpr); ok {
		if pkg, ok := selector.X.(*ast.Ident); ok {
			return pkg.Name
		}
	}
	return t.pkg
}

func (t goType) qualifiedName() string {
	if pointer, ok := t.expr.(*ast.StarExpr); ok {
		return goType{t.pkg, pointer.X}.qualifiedName()
	}
	name := typeName(t.expr)
	if name == "" {
		return ""
	}
	return t.qualifier() + "." + name
}

func typeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return typeName(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

func isIDName(name string) bool {
	lower := strings.ToLower(name)
	return lower == "id" || lower == "ids" || strings.HasSuffix(lower, "_id") || strings.HasSuffix(lower, "_ids") ||
		strings.HasSuffix(name, "ID") || strings.HasSuffix(name, "IDs") || strings.HasSuffix(name, "Id") || strings.HasSuffix(name, "Ids")
}

func isIDType(expr ast.Expr) bool {
	switch typeName(expr) {
	case "UUID", "NullUUID", "OptionalUUID", "OptionalUUIDSlice":
		return true
	}
	return false
}
