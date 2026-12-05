package postgres

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// textResultTypesFile is the list of types that come back as the server's text
// on the cached and prepared paths, for the types page of the documentation
// site. It is generated from the code's own list (binaryOnlyTypes, filtered by
// needsTextResult, the function the Bind uses), so the page and the code cannot
// drift: TestTextResultTypesList fails when the file differs from the code.
//
// Regenerate after a change to the list or to the codecs:
//
//	CELERIS_UPDATE_TYPE_LISTS=1 go test -run '^TestTextResultTypesList$' ./driver/postgres/
const textResultTypesFile = "testdata/text_result_types.json"

type textResultType struct {
	OID   uint32 `json:"oid"`
	Name  string `json:"name"`
	Array bool   `json:"array"`
}

type textResultTypes struct {
	Version    int              `json:"version"`
	Rule       string           `json:"rule"`
	Regenerate string           `json:"regenerate"`
	Types      []textResultType `json:"types"`
}

func buildTextResultTypes() textResultTypes {
	out := textResultTypes{
		Version: 1,
		Rule: "On the cached path (a query with arguments) and for a prepared statement, a column of one of these built-in types, " +
			"for which the driver has no binary decoder, comes back as the server's text. Every other type, extension and " +
			"user-defined types included, comes back in the binary form it always had. " +
			"With auto_cache_statements=false every type is binary.",
		Regenerate: "CELERIS_UPDATE_TYPE_LISTS=1 go test -run '^TestTextResultTypesList$' ./driver/postgres/",
		Types:      []textResultType{},
	}
	for oid, name := range binaryOnlyTypes {
		if needsTextResult(oid) {
			out.Types = append(out.Types, textResultType{OID: oid, Name: name, Array: strings.HasSuffix(name, "[]")})
		}
	}
	slices.SortFunc(out.Types, func(a, b textResultType) int { return int(a.OID) - int(b.OID) })
	return out
}

func TestTextResultTypesList(t *testing.T) {
	got, err := json.MarshalIndent(buildTextResultTypes(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if os.Getenv("CELERIS_UPDATE_TYPE_LISTS") == "1" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(textResultTypesFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(textResultTypesFile)
	if err != nil {
		t.Fatalf("%v: generate it with CELERIS_UPDATE_TYPE_LISTS=1 go test -run '^TestTextResultTypesList$' ./driver/postgres/", err)
	}
	// A checkout with core.autocrlf=true gives the file CRLF line endings; the content is what counts.
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from the code's list of types read as text (binaryOnlyTypes with no binary decoder); regenerate it:\n"+
			"  CELERIS_UPDATE_TYPE_LISTS=1 go test -run '^TestTextResultTypesList$' ./driver/postgres/", textResultTypesFile)
	}
}

// Every type on the page is asked for in text by the Bind, and no other type of
// the built-in list is left out: the file lists exactly the OIDs for which
// resultFormatsFor chooses text.
func TestTextResultTypesListMatchesTheBind(t *testing.T) {
	var onPage []uint32
	for _, ty := range buildTextResultTypes().Types {
		onPage = append(onPage, ty.OID)
	}
	var asked []uint32
	for oid := range binaryOnlyTypes {
		if f := resultFormatsFor(cols1(oid)); len(f) == 1 && f[0] == 0 {
			asked = append(asked, oid)
		}
	}
	slices.Sort(asked)
	if !slices.Equal(onPage, asked) {
		t.Errorf("the list has %d types, the Bind asks text for %d", len(onPage), len(asked))
	}
}
