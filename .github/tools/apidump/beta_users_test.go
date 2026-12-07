package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// betaUsers returns the supported packages (every golden file under api/ but
// those of the beta packages) whose exported API names a type of a beta
// package. A golden file qualifies a type of another package by its full
// import path, so a line that holds "github.com/goceleris/celeris/<beta>.Name"
// names one; the file's own header lines are not read.
func betaUsers(t *testing.T, root string, beta []string) []string {
	t.Helper()
	quoted := make([]string, len(beta))
	for i, b := range beta {
		quoted[i] = regexp.QuoteMeta(b)
	}
	named := regexp.MustCompile(`github\.com/goceleris/celeris/(?:` + strings.Join(quoted, "|") + `)\.[A-Za-z_]`)
	var users []string
	base := filepath.Join(root, apiDir)
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".txt") {
			return err
		}
		pkg := strings.TrimSuffix(filepath.ToSlash(strings.TrimPrefix(p, base+string(filepath.Separator))), ".txt")
		if slices.Contains(beta, pkg) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if !strings.HasPrefix(line, "#") && named.MatchString(line) {
				users = append(users, pkg)
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(users)
	return users
}

// governanceBetaUsers returns the packages GOVERNANCE.md's bullet "A supported
// identifier whose type is beta" names, in "today that is a, b and c, where
// they take ...".
func governanceBetaUsers(t *testing.T, doc string) []string {
	t.Helper()
	i := strings.Index(doc, "- **A supported identifier whose type is beta**")
	if i < 0 {
		t.Fatal("GOVERNANCE.md has no bullet that starts with \"- **A supported identifier whose type is beta**\"")
	}
	bullet := doc[i+1:]
	if j := strings.Index(bullet, "\n- "); j >= 0 {
		bullet = bullet[:j]
	}
	text := strings.ReplaceAll(strings.Join(strings.Fields(bullet), " "), "`", "")
	m := regexp.MustCompile(`today that is (.+?), where they take`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("the bullet has no sentence \"today that is ..., where they take ...\": %s", text)
	}
	return slices.Sorted(slices.Values(strings.FieldsFunc(strings.ReplaceAll(m[1], " and ", ", "), func(r rune) bool { return r == ',' || r == ' ' })))
}

// TestBetaUsersMatchGovernance fails when the supported packages whose
// exported API names a type of a beta package (read from the golden files)
// are not exactly the ones GOVERNANCE.md lists.
func TestBetaUsersMatchGovernance(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	doc, err := os.ReadFile(filepath.Join(root, "GOVERNANCE.md"))
	if err != nil {
		t.Fatal(err)
	}
	beta, err := readBetaList(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := governanceBetaUsers(t, string(doc)), betaUsers(t, root, beta); !reflect.DeepEqual(got, want) {
		t.Errorf("GOVERNANCE.md lists %v as supported packages that take a beta package's type, the golden files under %s/ say %v: change them together", got, apiDir, want)
	}
}

// TestBetaUsersScan runs the scan on a small tree: a beta package's own file,
// a header line, a prefix of a longer path and a plain use do not count; a
// parameter, a field and a result do.
func TestBetaUsersScan(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"b/beta.txt":     "# github.com/goceleris/celeris/b/beta\nfunc New() github.com/goceleris/celeris/b/beta.T\n",
		"s/param.txt":    "# x\nfunc New(*github.com/goceleris/celeris/b/beta.T) int\n",
		"s/field.txt":    "type C struct, Client github.com/goceleris/celeris/b/beta.T\n",
		"s/result.txt":   "func F() (github.com/goceleris/celeris/b/beta.T, error)\n",
		"s/longer.txt":   "func F(github.com/goceleris/celeris/b/betaX.T)\n",
		"s/subpkg.txt":   "func F(github.com/goceleris/celeris/b/beta/sub.T)\n",
		"s/plain.txt":    "func F(int) string\n",
		"s/header.txt":   "# github.com/goceleris/celeris/b/beta.T\nfunc F()\n",
		"s/nested/a.txt": "func G(github.com/goceleris/celeris/b/beta.T)\n",
	}
	for name, body := range files {
		p := filepath.Join(root, apiDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"s/field", "s/nested/a", "s/param", "s/result"}
	if got := betaUsers(t, root, []string{"b/beta"}); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestGovernanceBetaUsersParse(t *testing.T) {
	doc := "- **Other** today that is `x`, where they take.\n- **A supported identifier whose type is beta** follows the beta level: today\n  that is `a/b`, c/d\n  and `e/f`, where they take a beta package's type.\n- **Next**\n"
	if got, want := governanceBetaUsers(t, doc), []string{"a/b", "c/d", "e/f"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
