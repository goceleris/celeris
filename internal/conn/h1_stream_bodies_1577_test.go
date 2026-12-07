package conn

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"testing"
)

// WriteHeader, Write, Flush and Close carry their body twice (see the stream gate in
// response.go): after the test of gateSwapped, for the detached side, and in the
// counted function of the pre-Detach side; Write's is there a third time in
// streamChunk, for the pieces of a chunk over maxChunkData. A change made to one
// copy and not to the others would make a StreamWriter behave one way before
// Detach and another after it, so the copies are compared here, statement by
// statement as gofmt prints them.
func TestStreamBodiesAreOneCopy1577(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "response.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	methods := map[string]*ast.BlockStmt{}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || len(fd.Recv.List) != 1 {
			continue
		}
		if star, ok := fd.Recv.List[0].Type.(*ast.StarExpr); ok {
			if id, ok := star.X.(*ast.Ident); ok && id.Name == "h1ResponseAdapter" {
				methods[fd.Name.Name] = fd.Body
			}
		}
	}
	// body prints the statements of fn from the skip'th on.
	body := func(fn string, skip int) string {
		b := methods[fn]
		if b == nil || len(b.List) <= skip {
			t.Fatalf("(*h1ResponseAdapter).%s is missing or has no body after its first %d statement(s)", fn, skip)
		}
		var out bytes.Buffer
		for _, st := range b.List[skip:] {
			if err := printer.Fprint(&out, fset, st); err != nil {
				t.Fatal(err)
			}
			out.WriteByte('\n')
		}
		return out.String()
	}
	for _, c := range []struct{ public, counted, plain string }{
		{"WriteHeader", "countedHeader", ""},
		{"Write", "countedChunk", "streamChunk"},
		{"Flush", "countedFlush", ""},
		{"Close", "countedClose", ""},
	} {
		// The public method's first statement is the test of gateSwapped, the
		// counted one's the count; what follows is the body.
		want := body(c.public, 1)
		if got := body(c.counted, 1); got != want {
			t.Errorf("the body of %s differs from that of %s:\n%s\n----\n%s", c.counted, c.public, got, want)
		}
		if c.plain != "" {
			if got := body(c.plain, 0); got != want {
				t.Errorf("the body of %s differs from that of %s:\n%s\n----\n%s", c.plain, c.public, got, want)
			}
		}
	}
}
