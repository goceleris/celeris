package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// betaListFile is the one list of beta packages, relative to the repository
// root: an import path below the root module per line ("driver/redis"), blank
// lines and #-comments ignored. GOVERNANCE.md's "Today that is ..." sentence
// names the same packages, and TestBetaListMatchesGovernance fails when the
// two disagree. It does not end in .txt, so apidump -w leaves it alone.
const betaListFile = "api/beta.list"

// readBetaList returns the packages of betaListFile, sorted.
func readBetaList(root string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(betaListFile)))
	if err != nil {
		return nil, err
	}
	var list []string
	for _, line := range strings.Split(string(b), "\n") {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line != "" {
			list = append(list, line)
		}
	}
	sort.Strings(list)
	return list, nil
}

// gitOut runs git in root; the tests replace it, since a throwaway
// repository would need a committer identity.
var gitOut = func(root string, args ...string) ([]byte, error) {
	return exec.Command("git", append([]string{"-C", root}, args...)...).Output()
}

// betaReport writes to w the changes to the golden files of the beta
// packages between ref (a commit, tag or branch) and the working tree: the
// API changes the release notes list. It reports; the caller does not fail
// on a change. It reads committed files only, so run it after the check that
// api/ is not stale. On GitHub Actions it also writes the report to the job
// summary.
func betaReport(w io.Writer, root, ref string) error {
	list, err := readBetaList(root)
	if err != nil {
		return err
	}
	if _, err := gitOut(root, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		return fmt.Errorf("%s is not a commit in %s", ref, root)
	}
	var diffs strings.Builder
	for _, pkg := range list {
		name := apiDir + "/" + pkg + ".txt"
		now, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			return fmt.Errorf("%s lists %s, which has no golden file: %w", betaListFile, pkg, err)
		}
		// A package that is new since ref has no file there: nil, a new file.
		old, _ := gitOut(root, "show", ref+":"+name)
		if string(old) != string(now) {
			if len(old) == 0 {
				old = nil
			}
			diffs.WriteString(unifiedDiff(name, old, now))
		}
	}
	text := "no API change"
	if diffs.Len() > 0 {
		text = "```diff\n" + diffs.String() + "```"
	}
	head := fmt.Sprintf("Beta packages (%s): API changes since %s, reported and not gated", strings.Join(list, ", "), ref)
	if _, err := fmt.Fprintf(w, "apidump: %s\n%s\n", head, text); err != nil {
		return err
	}
	if p := os.Getenv("GITHUB_STEP_SUMMARY"); os.Getenv("GITHUB_ACTIONS") == "true" && p != "" {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(f, "### %s\n\n%s\n", head, text); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}
	return nil
}
