package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// governanceBeta returns the packages GOVERNANCE.md's beta bullet names in
// its "Today that is ..." sentence.
func governanceBeta(t *testing.T, doc string) []string {
	t.Helper()
	i := strings.Index(doc, "- **Packages marked beta**")
	if i < 0 {
		t.Fatal("GOVERNANCE.md has no bullet that starts with \"- **Packages marked beta**\"")
	}
	bullet := doc[i+1:]
	if j := strings.Index(bullet, "\n- "); j >= 0 {
		bullet = bullet[:j]
	}
	text := strings.ReplaceAll(strings.Join(strings.Fields(bullet), " "), "`", "")
	m := regexp.MustCompile(`Today that is (.+?)\. `).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("the beta bullet has no sentence \"Today that is ...\": %s", text)
	}
	return strings.FieldsFunc(strings.ReplaceAll(m[1], " and ", ", "), func(r rune) bool { return r == ',' || r == ' ' })
}

// TestBetaListMatchesGovernance fails when api/beta.list and GOVERNANCE.md
// disagree on which packages are beta, or the list names a package that has
// no golden file.
func TestBetaListMatchesGovernance(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	doc, err := os.ReadFile(filepath.Join(root, "GOVERNANCE.md"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := readBetaList(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := governanceBeta(t, string(doc)); !reflect.DeepEqual(list, slices.Sorted(slices.Values(got))) {
		t.Errorf("GOVERNANCE.md says the beta packages are %v, %s says %v: change them together", got, betaListFile, list)
	}
	for _, pkg := range list {
		if _, err := os.Stat(filepath.Join(root, apiDir, filepath.FromSlash(pkg)+".txt")); err != nil {
			t.Errorf("%s lists %s: %v", betaListFile, pkg, err)
		}
	}
}

func TestGovernanceBetaParse(t *testing.T) {
	doc := "- **Other** text. Today that is `x`.\n- **Packages marked beta** in docs are\n  tested. Today that is a/b, `c/d`\n  and e/f. A package leaves.\n- **Next**\n"
	if got, want := governanceBeta(t, doc), []string{"a/b", "c/d", "e/f"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestBetaReport runs the report against a fake git: a changed beta file is
// shown, an unchanged one is not, and neither is an error.
func TestBetaReport(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := gitOut
	t.Cleanup(func() { gitOut = old })
	gitOut = func(_ string, args ...string) ([]byte, error) {
		switch {
		case args[0] == "rev-parse" && args[len(args)-1] == "base^{commit}":
			return []byte("abc\n"), nil
		case args[0] == "show" && args[1] == "base:api/b/beta.txt":
			return []byte("func A()\n"), nil
		}
		return nil, os.ErrNotExist
	}
	write(betaListFile, "# comment\nb/beta  # trailing\n")
	write("api/b/beta.txt", "func A()\n")

	var out bytes.Buffer
	if err := betaReport(&out, root, "base"); err != nil || !strings.Contains(out.String(), "no API change") {
		t.Fatalf("unchanged: err %v, output %q", err, out.String())
	}
	write("api/b/beta.txt", "func A()\nfunc B()\n")
	out.Reset()
	if err := betaReport(&out, root, "base"); err != nil || !strings.Contains(out.String(), "+func B()") || !strings.Contains(out.String(), "reported and not gated") {
		t.Fatalf("changed: err %v, output %q", err, out.String())
	}
	if err := betaReport(&out, root, "no-such-ref"); err == nil {
		t.Error("an unknown ref is not an error")
	}
	write(betaListFile, "b/beta\nb/missing\n")
	if err := betaReport(&out, root, "base"); err == nil {
		t.Error("a listed package with no golden file is not an error")
	}
}
