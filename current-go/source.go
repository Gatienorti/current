package current

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
)

type sourceCall struct {
	Name string
	Line int
}

// Source outlines are loaded only from explicitly registered source files at
// startup. The dashboard cannot use an HTTP parameter to select a file.
func jobMethodSource(job any, root, methodName string) (string, string) {
	typ := reflect.TypeOf(job)
	if typ == nil {
		return "", ""
	}
	base := typ
	if typ.Kind() == reflect.Pointer {
		base = typ.Elem()
	}
	method, ok := base.MethodByName(methodName)
	if !ok {
		method, ok = reflect.PointerTo(base).MethodByName(methodName)
	}
	if !ok || !method.Func.IsValid() {
		return "", ""
	}
	fn := runtime.FuncForPC(method.Func.Pointer())
	if fn == nil {
		return "", ""
	}
	path, _ := fn.FileLine(fn.Entry())
	var err error
	path, err = filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(path) || !filepath.IsLocal(relativePath(root, path)) || filepath.Ext(path) != ".go" {
		return "", ""
	}
	return path, base.Name()
}

func readSourceOutline(job any, root string) []sourceCall {
	path, receiver := jobMethodSource(job, root, "Handle")
	if path == "" {
		return nil
	}
	return parseSourceCalls(path, receiver)
}

func relativePath(root, path string) string {
	rel, _ := filepath.Rel(root, path)
	return rel
}

func parseJobMethod(path, receiver, name string) (*ast.FuncDecl, *token.FileSet) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	defer file.Close()
	const maxSourceSize = 512 * 1024
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSourceSize {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxSourceSize+1))
	if err != nil || len(raw) > maxSourceSize {
		return nil, nil
	}
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, path, raw, parser.SkipObjectResolution)
	if err != nil {
		return nil, nil
	}
	for _, node := range f.Decls {
		method, ok := node.(*ast.FuncDecl)
		if !ok || method.Name.Name != name || method.Recv == nil || method.Body == nil || len(method.Recv.List) != 1 {
			continue
		}
		decl := method.Recv.List[0].Type
		if pointer, ok := decl.(*ast.StarExpr); ok {
			decl = pointer.X
		}
		name, ok := decl.(*ast.Ident)
		if !ok || name.Name != receiver {
			continue
		}
		return method, fs
	}
	return nil, nil
}

func parseSourceCalls(path, receiver string) []sourceCall {
	method, fs := parseJobMethod(path, receiver, "Handle")
	if method == nil {
		return nil
	}
	var calls []sourceCall
	ast.Inspect(method.Body, func(n ast.Node) bool {
		if len(calls) >= 60 {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var name string
		switch target := call.Fun.(type) {
		case *ast.Ident:
			name = target.Name
		case *ast.SelectorExpr:
			name = target.Sel.Name
		}
		if name != "" {
			calls = append(calls, sourceCall{Name: name, Line: fs.Position(call.Pos()).Line})
		}
		return true
	})
	return slices.Compact(calls)
}

// Read only a literal Queue in a single return statement. Dynamic options
// remain unknown, and Current never invokes application job methods.
func literalJobQueue(job any, root string) string {
	path, receiver := jobMethodSource(job, root, "JobOptions")
	if path == "" {
		return ""
	}
	method, _ := parseJobMethod(path, receiver, "JobOptions")
	if method == nil || len(method.Body.List) != 1 {
		return ""
	}
	ret, ok := method.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return ""
	}
	options, ok := ret.Results[0].(*ast.CompositeLit)
	if !ok {
		return ""
	}
	for _, element := range options.Elts {
		field, ok := element.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := field.Key.(*ast.Ident)
		if !ok || key.Name != "Queue" {
			continue
		}
		value, ok := field.Value.(*ast.BasicLit)
		if ok && value.Kind == token.STRING {
			name, err := strconv.Unquote(value.Value)
			if err == nil && queueArgument.MatchString(name) {
				return name
			}
		}
	}
	return ""
}

func sourceQueueDefaults(opts Options) map[string][]string {
	root, err := filepath.EvalSymlinks(opts.SourceRoot)
	if !filepath.IsAbs(opts.SourceRoot) || err != nil {
		return nil
	}
	result := make(map[string][]string)
	for name, job := range opts.SourceJobs {
		if route := literalJobQueue(job, root); route != "" {
			result[route] = append(result[route], name)
		}
	}
	for _, jobs := range result {
		slices.Sort(jobs)
	}
	return result
}

func sourceOutlines(opts Options) map[string][]sourceCall {
	if len(opts.SourceJobs) == 0 || !filepath.IsAbs(opts.SourceRoot) {
		return nil
	}
	root, err := filepath.EvalSymlinks(opts.SourceRoot)
	if err != nil {
		return nil
	}
	result := make(map[string][]sourceCall, len(opts.SourceJobs))
	for name, job := range opts.SourceJobs {
		if calls := readSourceOutline(job, root); len(calls) != 0 {
			result[name] = calls
		}
	}
	return result
}
