package celeris

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// configFieldDoc returns the doc comment of the Config field name in
// config.go, with its whitespace normalised so a sentence may wrap anywhere.
func configFieldDoc(t *testing.T, name string) string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "config.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, sp := range gd.Specs {
			ts := sp.(*ast.TypeSpec)
			st, ok := ts.Type.(*ast.StructType)
			if ts.Name.Name != "Config" || !ok {
				continue
			}
			for _, fl := range st.Fields.List {
				for _, n := range fl.Names {
					if n.Name == name && fl.Doc != nil {
						return strings.Join(strings.Fields(fl.Doc.Text()), " ")
					}
				}
			}
		}
	}
	t.Fatalf("positive control: config.go has no documented Config.%s", name)
	return ""
}

// documentedDefault is the number in the "(default N)" of a field's godoc,
// with an optional unit: KiB and MiB are 1<<10 and 1<<20, and MB is read as
// 1<<20 as well, which is what Config.MaxHeaderBytes documents.
var documentedDefault = regexp.MustCompile(`\(default (\d+)(?: (KiB|MiB|MB))?[,)]`)

func parseDocumentedDefault(t *testing.T, field, doc string) uint64 {
	t.Helper()
	m := documentedDefault.FindStringSubmatch(doc)
	if m == nil {
		t.Fatalf("Config.%s: godoc states no \"(default N)\": %q", field, doc)
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	switch m[2] {
	case "KiB":
		n <<= 10
	case "MiB", "MB":
		n <<= 20
	}
	return n
}

// TestH2DocumentedDefaultsMatchResolved fails when the default that the godoc
// of an HTTP/2 Config field states differs from the value the server resolves
// for a zero Config. The resolved value is the one the engines are given:
// Config.toResourceConfig followed by resource.Config.WithDefaults.
func TestH2DocumentedDefaultsMatchResolved(t *testing.T) {
	rc := Config{}.toResourceConfig().WithDefaults()
	fields := []struct {
		name string
		real uint64
	}{
		{"MaxConcurrentStreams", uint64(rc.MaxConcurrentStreams)},
		{"MaxFrameSize", uint64(rc.MaxFrameSize)},
		{"InitialWindowSize", uint64(rc.InitialWindowSize)},
		{"MaxHeaderBytes", uint64(rc.MaxHeaderBytes)},
	}
	for _, f := range fields {
		t.Run(f.name, func(t *testing.T) {
			if f.real == 0 {
				t.Fatalf("positive control: Config{} resolves %s to 0", f.name)
			}
			doc := configFieldDoc(t, f.name)
			if got := parseDocumentedDefault(t, f.name, doc); got != f.real {
				t.Errorf("Config.%s godoc says default %d, a zero Config resolves to %d: %q",
					f.name, got, f.real, doc)
			}
		})
	}
}
