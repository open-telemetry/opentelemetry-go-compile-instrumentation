// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ast

import (
	"bytes"
	goast "go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dave/dst"
	"github.com/dave/dst/decorator"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

type AstParser struct {
	fset *token.FileSet
	dec  *decorator.Decorator
	// parsed holds the files that Parse read from disk. A node whose position
	// is inside one of them comes from user source. Snippets that
	// ParseSnippet parses get their own token.File, so they are not in it.
	parsed map[*token.File]struct{}
}

func NewAstParser() *AstParser {
	fset := token.NewFileSet()
	return &AstParser{
		fset:   fset,
		dec:    decorator.NewDecorator(fset),
		parsed: make(map[*token.File]struct{}),
	}
}

// Parse parses the AST from a file.
func (ap *AstParser) Parse(filePath string, mode parser.Mode) (*dst.File, error) {
	util.Assert(ap.fset != nil, "fset is not initialized")

	file, err := os.Open(filePath)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to open file %s", filePath)
	}
	defer file.Close()
	return ap.parse(filePath, file, mode)
}

// ParseBytes parses the AST from in-memory source bytes.
func (ap *AstParser) ParseBytes(filePath string, src []byte, mode parser.Mode) (*dst.File, error) {
	util.Assert(ap.fset != nil, "fset is not initialized")
	if src == nil {
		src = []byte{}
	}
	return ap.parse(filePath, src, mode)
}

func (ap *AstParser) parse(filePath string, src any, mode parser.Mode) (*dst.File, error) {
	name := filepath.Base(filePath)
	astFile, err := parser.ParseFile(ap.fset, name, src, mode)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to parse file %s", filePath)
	}
	ap.parsed[ap.fset.File(astFile.Package)] = struct{}{}
	// Skip DST decoration when only the package clause is needed; decoration
	// is expensive and unnecessary when the caller only reads astFile.Name.
	if mode == parser.PackageClauseOnly {
		return &dst.File{Name: &dst.Ident{Name: astFile.Name.Name}}, nil
	}
	dstFile, err := ap.dec.DecorateFile(astFile)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to decorate file %s", filePath)
	}
	return dstFile, nil
}

// ParseSnippet parses the AST from incomplete source code snippet.
func (ap *AstParser) ParseSnippet(source string) ([]dst.Stmt, error) {
	if strings.TrimSpace(source) == "" {
		return nil, ex.New("empty source")
	}
	snippet := "package main; func _() {" + source + "\n}"
	file, err := decorator.ParseFile(ap.fset, "", snippet, 0)
	if err != nil {
		return nil, ex.Wrapf(err, "can not parse snippet %s", source)
	}
	funcDecl := util.AssertType[*dst.FuncDecl](file.Decls[0])
	return funcDecl.Body.List, nil
}

// ParseSource parses the AST from complete source code.
func (ap *AstParser) ParseSource(source string) (*dst.File, error) {
	if source == "" {
		return nil, ex.New("empty source")
	}
	dstRoot, err := ap.dec.Parse(source)
	if err != nil {
		return nil, ex.Wrap(err)
	}
	return dstRoot, nil
}

// FindPosition finds the source position of a node in the AST.
// It returns a zero-value token.Position{} when the node is unmapped.
func (ap *AstParser) FindPosition(node dst.Node) token.Position {
	astNode := ap.dec.Ast.Nodes[node]
	if astNode == nil {
		return token.Position{}
	}
	return ap.fset.Position(astNode.Pos())
}

// Lparen finds the source position of the opening parenthesis of call, like
// FindPosition finds the start of a node. Calls such as f(x) and f(x)(y)
// start at the same position, but each has its own opening parenthesis. It
// returns a zero-value token.Position{} when call is unmapped.
func (ap *AstParser) Lparen(call *dst.CallExpr) token.Position {
	astCall, ok := ap.dec.Ast.Nodes[call].(*goast.CallExpr)
	if !ok {
		return token.Position{}
	}
	return ap.fset.Position(astCall.Lparen)
}

// OriginalPosition returns the position that node has in the source file that
// Parse read. The second result is false when node is not from that source:
// code that was generated, cloned, or parsed from a snippet.
//
// The position is adjusted. It follows any "//line" directive of the source
// file, as the Go compiler does. The file name is relative to the directory of
// the source file when the directive gives a relative name; otherwise it is
// the base name of the parsed file.
func (ap *AstParser) OriginalPosition(node dst.Node) (token.Position, bool) {
	astNode := ap.dec.Ast.Nodes[node]
	if astNode == nil {
		return token.Position{}, false
	}
	return ap.originalPosition(astNode.Pos())
}

// Rbrace returns the position of the closing brace that block has in
// the source file that Parse read. The second result is false when block is
// not from that source. See OriginalPosition for the position rules.
func (ap *AstParser) Rbrace(block *dst.BlockStmt) (token.Position, bool) {
	astBlock, ok := ap.dec.Ast.Nodes[block].(*goast.BlockStmt)
	if !ok {
		return token.Position{}, false
	}
	return ap.originalPosition(astBlock.Rbrace)
}

// Parsed reports whether root is a file that Parse read with this parser. It
// is false for a file that ParseSource parsed, for a file that another parser
// read, and for a file that Parse read with the mode parser.PackageClauseOnly.
func (ap *AstParser) Parsed(root *dst.File) bool {
	astFile, ok := ap.dec.Ast.Nodes[root].(*goast.File)
	if !ok {
		return false
	}
	_, ok = ap.parsed[ap.fset.File(astFile.Package)]
	return ok
}

func (ap *AstParser) originalPosition(pos token.Pos) (token.Position, bool) {
	if !pos.IsValid() {
		return token.Position{}, false
	}
	if _, ok := ap.parsed[ap.fset.File(pos)]; !ok {
		return token.Position{}, false
	}
	return ap.fset.Position(pos), true
}

// PropagatePositions copies source positions from orig onto the matching
// nodes in cloned. It reports whether the two subtrees have the same
// shape, so positions could be propagated.
//
// orig and cloned must have the same shape.
func (ap *AstParser) PropagatePositions(orig, cloned dst.Node) bool {
	var origNodes, clonedNodes []dst.Node
	dst.Inspect(orig, func(n dst.Node) bool {
		origNodes = append(origNodes, n)
		return true
	})
	dst.Inspect(cloned, func(n dst.Node) bool {
		clonedNodes = append(clonedNodes, n)
		return true
	})
	if len(origNodes) != len(clonedNodes) {
		return false
	}
	for i, on := range origNodes {
		if astNode, ok := ap.dec.Ast.Nodes[on]; ok {
			ap.dec.Ast.Nodes[clonedNodes[i]] = astNode
		}
	}
	return true
}

// WriteFile writes the AST to a file.
func WriteFile(filePath string, root *dst.File) error {
	file, err := os.Create(filePath)
	if err != nil {
		return ex.Wrapf(err, "failed to create file %s", filePath)
	}
	return writeFile(file, filePath, root)
}

func writeFile(w io.WriteCloser, filePath string, root *dst.File) (retErr error) {
	// The deferred close runs on every return path, including a panic during the write.
	// The deferred close reports an error only when the write succeeds, so the write error takes priority.
	defer func() {
		if closeErr := w.Close(); closeErr != nil && retErr == nil {
			retErr = ex.Wrapf(closeErr, "failed to close file %s", filePath)
		}
	}()

	r := decorator.NewRestorer()
	if err := r.Fprint(w, root); err != nil {
		return ex.Wrapf(err, "failed to write to file %s", filePath)
	}
	return nil
}

// WriteFileAtomic writes the AST to a file atomically.
func WriteFileAtomic(filePath string, root *dst.File) error {
	buf, err := RenderFile(root)
	if err != nil {
		return ex.Wrapf(err, "writing file %s", filePath)
	}

	return util.WriteFileAtomic(filePath, buf)
}

// RenderFile restores root's AST back into Go source text, without writing
// it anywhere. Safe to call repeatedly against the same *dst.File as it is
// mutated, e.g. to snapshot it between successive rule applications.
func RenderFile(root *dst.File) ([]byte, error) {
	var buf bytes.Buffer
	r := decorator.NewRestorer()
	if err := r.Fprint(&buf, root); err != nil {
		return nil, ex.Wrapf(err, "failed to restore AST")
	}
	return buf.Bytes(), nil
}

// ParsePackageName parses only the package name from a file, skipping
// DST decoration for efficiency.
func ParsePackageName(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", ex.Wrapf(err, "failed to open file %s", filePath)
	}
	defer file.Close()

	fset := token.NewFileSet()
	astFile, err := parser.ParseFile(fset, filepath.Base(filePath), file, parser.PackageClauseOnly)
	if err != nil {
		return "", ex.Wrapf(err, "failed to parse file %s", filePath)
	}
	return astFile.Name.Name, nil
}

// ParseFileFast parses the AST from a file, including comments as node
// decorations. Use this version if you only need to read information from
// the AST without writing it back to a file.
func ParseFileFast(filePath string) (*dst.File, error) {
	return NewAstParser().Parse(filePath, parser.SkipObjectResolution|parser.ParseComments)
}

// ParseBytesFast parses Go source bytes into a dst.File with comments as node
// decorations, avoiding re-reading the file from disk when the caller already
// has its bytes.
func ParseBytesFast(filePath string, src []byte) (*dst.File, error) {
	return parseBytesFastMode(filePath, src, parser.SkipObjectResolution|parser.ParseComments)
}

// ParseBytesFastNoComments parses Go source bytes into a dst.File without
// comment decorations. Use only when the caller does not inspect directive
// comments on the resulting tree.
func ParseBytesFastNoComments(filePath string, src []byte) (*dst.File, error) {
	return parseBytesFastMode(filePath, src, parser.SkipObjectResolution)
}

func parseBytesFastMode(filePath string, src []byte, mode parser.Mode) (*dst.File, error) {
	ap := NewAstParser()
	astFile, err := parser.ParseFile(ap.fset, filepath.Base(filePath), src, mode)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to parse file %s", filePath)
	}
	dstFile, err := ap.dec.DecorateFile(astFile)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to decorate file %s", filePath)
	}
	return dstFile, nil
}

// ParseFile parses the AST from a file. Use this standard version if you need to
// write the AST back to a file, otherwise use ParseFileFast for better performance.
func ParseFile(filePath string) (*dst.File, error) {
	return NewAstParser().Parse(filePath, parser.ParseComments)
}
