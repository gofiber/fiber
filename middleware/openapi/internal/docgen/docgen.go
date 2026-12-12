// Package docgen reads the doc comments of the Fiber handlers of a Go package and renders the file the openapidoc
// generator writes, which registers them with openapi.RegisterHandlerDocs. It runs at build time only.
package docgen

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/doc/comment"
	"go/format"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const fiberImportPath = "github.com/gofiber/fiber/v3"

// Doc is the documentation of one handler, keyed by the runtime name of the function.
type Doc struct {
	Key         string
	Summary     string
	Description string
	OperationID string
	Tags        []string
	Deprecated  bool
}

// Package is what Parse found in a package.
type Package struct {
	Name string
	Docs []Doc
}

// Parse reads files, the names of the Go files of the package in dir that the build compiles (the go command's
// GoFiles and CgoFiles, without the generated file), and returns the documentation of each documented function
// shaped like a Fiber handler (func(fiber.Ctx) error) or a typed handler (func(fiber.Ctx, *Req) (*Res, error)).
// importPath is the package's import path, which runtime function names start with.
func Parse(dir, importPath string, files []string) (*Package, error) {
	pkg := &Package{}
	fset := token.NewFileSet()
	parsed := make([]*ast.File, 0, len(files))
	for _, name := range files {
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("docgen: %w", err)
		}
		if pkg.Name == "" {
			pkg.Name = file.Name.Name
		} else if file.Name.Name != pkg.Name {
			return nil, fmt.Errorf("docgen: found packages %s and %s in %s", pkg.Name, file.Name.Name, dir)
		}
		parsed = append(parsed, file)
	}
	prefix := runtimePrefix(importPath)
	if pkg.Name == "main" {
		prefix = "main" // the runtime names the functions of a command main.F
	}
	for _, file := range parsed {
		fiberName := importName(file, fiberImportPath)
		if fiberName == "" {
			continue
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Doc == nil || fn.Body == nil || !isHandler(fn.Type, fiberName) {
				continue
			}
			doc, err := parseDoc(fn)
			if err != nil {
				return nil, fmt.Errorf("docgen: %s: %w", fset.Position(fn.Pos()), err)
			}
			doc.Key = prefix + "." + funcKey(fn)
			pkg.Docs = append(pkg.Docs, doc)
		}
	}
	slices.SortFunc(pkg.Docs, func(a, b Doc) int { return strings.Compare(a.Key, b.Key) })
	return pkg, nil
}

// importName is the name a file imports path under, or "" when it does not import it.
func importName(file *ast.File, path string) string {
	for _, spec := range file.Imports {
		value, err := strconv.Unquote(spec.Path.Value)
		if err != nil || value != path {
			continue
		}
		if spec.Name != nil {
			if spec.Name.Name == "_" || spec.Name.Name == "." {
				return ""
			}
			return spec.Name.Name
		}
		return "fiber"
	}
	return ""
}

// isHandler reports whether a function type is func(fiber.Ctx) error or func(fiber.Ctx, *Req) (*Res, error).
func isHandler(t *ast.FuncType, fiberName string) bool {
	params, results := fieldTypes(t.Params), fieldTypes(t.Results)
	if len(params) == 0 || !isSelector(params[0], fiberName, "Ctx") || len(results) == 0 {
		return false
	}
	if last, ok := results[len(results)-1].(*ast.Ident); !ok || last.Name != "error" {
		return false
	}
	switch {
	case len(params) == 1 && len(results) == 1:
		return true
	case len(params) == 2 && len(results) == 2:
		_, reqPointer := params[1].(*ast.StarExpr)
		_, resPointer := results[0].(*ast.StarExpr)
		return reqPointer && resPointer
	default:
		return false
	}
}

// fieldTypes lists the type of each parameter or result, once per name.
func fieldTypes(list *ast.FieldList) []ast.Expr {
	if list == nil {
		return nil
	}
	var types []ast.Expr
	for _, field := range list.List {
		for range max(1, len(field.Names)) {
			types = append(types, field.Type)
		}
	}
	return types
}

func isSelector(expr ast.Expr, pkg, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == pkg
}

// funcKey is the part of a runtime function name after the package: F, T.M or (*T).M, without type arguments.
func funcKey(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := fn.Recv.List[0].Type
	pointer := false
	if star, ok := recv.(*ast.StarExpr); ok {
		pointer, recv = true, star.X
	}
	switch generic := recv.(type) {
	case *ast.IndexExpr:
		recv = generic.X
	case *ast.IndexListExpr:
		recv = generic.X
	}
	name := "?"
	if ident, ok := recv.(*ast.Ident); ok {
		name = ident.Name
	}
	if pointer {
		return "(*" + name + ")." + fn.Name.Name
	}
	return name + "." + fn.Name.Name
}

// runtimePrefix is how the runtime spells an import path in function names: the bytes the linker cannot keep, and
// a dot in the last element, are escaped as %xx (cmd/internal/objabi.PathToPrefix).
func runtimePrefix(path string) string {
	const hex = "0123456789abcdef"
	slash := strings.LastIndexByte(path, '/')
	out := make([]byte, 0, len(path))
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c <= ' ' || (c == '.' && i > slash) || c == '%' || c == '"' || c >= 0x7F {
			out = append(out, '%', hex[c>>4], hex[c&0xF])
			continue
		}
		out = append(out, c)
	}
	return string(out)
}

// directivePrefix starts a directive line of a doc comment, which go/doc leaves out of the text.
const directivePrefix = "//openapi:"

var errUnknownDirective = errors.New("unknown directive")

// parseDoc reads the documentation of a handler from its doc comment: the first sentence, without the function's
// name, is the summary; the rest, as Markdown, the description; a "Deprecated:" paragraph marks it deprecated;
// //openapi:id and //openapi:tags directives set the operationId and the tags.
func parseDoc(fn *ast.FuncDecl) (Doc, error) {
	var doc Doc
	for _, line := range fn.Doc.List {
		directive, ok := strings.CutPrefix(line.Text, directivePrefix)
		if !ok {
			continue
		}
		key, value, _ := strings.Cut(directive, " ")
		value = strings.TrimSpace(value)
		switch key {
		case "id":
			doc.OperationID = value
		case "tags":
			for tag := range strings.SplitSeq(value, ",") {
				if tag = strings.TrimSpace(tag); tag != "" {
					doc.Tags = append(doc.Tags, tag)
				}
			}
		default:
			return Doc{}, fmt.Errorf("%w %s%s", errUnknownDirective, directivePrefix, key)
		}
	}

	text := strings.TrimSpace(fn.Doc.Text())
	for paragraph := range strings.SplitSeq(text, "\n\n") {
		if strings.HasPrefix(paragraph, "Deprecated: ") {
			doc.Deprecated = true
		}
	}
	summary, rest := firstSentence(text)
	doc.Summary = withoutName(summary, fn.Name.Name)
	if rest = strings.TrimSpace(rest); rest != "" {
		// Headings get no anchor and doc links point at pkg.go.dev: the description is read outside godoc.
		printer := comment.Printer{HeadingID: func(*comment.Heading) string { return "" }, DocLinkBaseURL: "https://pkg.go.dev"}
		var p comment.Parser
		doc.Description = strings.TrimSpace(string(printer.Markdown(p.Parse(rest))))
	}
	return doc, nil
}

// firstSentence splits text after the first sentence of its first paragraph, which ends at a period followed by a
// space or a line break, or with the paragraph.
func firstSentence(text string) (sentence, rest string) { //nolint:nonamedreturns // two strings read better named
	paragraph, after, _ := strings.Cut(text, "\n\n")
	for i := 0; i+1 < len(paragraph); i++ {
		if paragraph[i] == '.' && (paragraph[i+1] == ' ' || paragraph[i+1] == '\n') {
			rest = paragraph[i+1:]
			if after != "" {
				rest += "\n\n" + after
			}
			return strings.Join(strings.Fields(paragraph[:i+1]), " "), rest
		}
	}
	return strings.Join(strings.Fields(paragraph), " "), after
}

// withoutName drops a leading function name, as Go doc comments start with it, capitalizes what is left, and
// drops the final period.
func withoutName(sentence, name string) string {
	if first, after, found := strings.Cut(sentence, " "); found && first == name {
		sentence = after
	}
	sentence = strings.TrimSuffix(sentence, ".")
	r, size := utf8.DecodeRuneInString(sentence)
	if r == utf8.RuneError {
		return sentence
	}
	return string(unicode.ToUpper(r)) + sentence[size:]
}

// Render returns the Go file that registers the documentation of pkg, formatted, or nil when it has none.
func Render(pkg *Package, generator string) ([]byte, error) {
	if len(pkg.Docs) == 0 {
		return nil, nil
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated by %s; DO NOT EDIT.\n\npackage %s\n\n", generator, pkg.Name)
	fmt.Fprint(&b, "import fiberopenapi \"github.com/gofiber/fiber/v3/middleware/openapi\"\n\n")
	fmt.Fprint(&b, "func init() {\n\tfiberopenapi.RegisterHandlerDocs(map[string]fiberopenapi.HandlerDoc{\n")
	for _, doc := range pkg.Docs {
		fmt.Fprintf(&b, "\t\t%s: {", strconv.Quote(doc.Key))
		writeField(&b, "Summary", doc.Summary)
		writeField(&b, "Description", doc.Description)
		writeField(&b, "OperationID", doc.OperationID)
		if len(doc.Tags) > 0 {
			quoted := make([]string, len(doc.Tags))
			for i, tag := range doc.Tags {
				quoted[i] = strconv.Quote(tag)
			}
			fmt.Fprintf(&b, "Tags: []string{%s}, ", strings.Join(quoted, ", "))
		}
		if doc.Deprecated {
			fmt.Fprint(&b, "Deprecated: true, ")
		}
		fmt.Fprint(&b, "},\n")
	}
	fmt.Fprint(&b, "\t})\n}\n")
	out, err := format.Source(b.Bytes())
	if err != nil {
		return nil, fmt.Errorf("docgen: format: %w", err)
	}
	return out, nil
}

func writeField(b *bytes.Buffer, name, value string) {
	if value != "" {
		fmt.Fprintf(b, "%s: %s, ", name, strconv.Quote(value))
	}
}
