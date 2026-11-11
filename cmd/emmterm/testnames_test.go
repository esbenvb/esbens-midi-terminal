package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Comments and the docs name the test that guards a behaviour, so that a
// maintainer who is about to change it can find the safety net. A test that is
// renamed or deleted leaves such a pointer dangling (three did, in the last
// round, and the search for them found nothing), and a `-test.run` pattern whose
// test is gone runs nothing and passes. This fails when a name that is cited is
// not the name of a test that exists, anywhere in the repository.

var (
	// A cited name, optionally ending in * or an ellipsis: then it is a family.
	citedName = regexp.MustCompile(`\b((?:Test|Fuzz|Benchmark)[A-Z]\w*)(\*|…)?`)
	// What a name that is no pointer, but a piece of history, comes after.
	history = regexp.MustCompile(`(?i)\b(old|former|formerly|previous)\s+$`)
	// A declaration of one, in any file whatever its build constraints.
	declaredTest = regexp.MustCompile(`(?m)^func ((?:Test|Fuzz|Benchmark)[A-Z]\w*)\(`)
)

// missingCitations returns "file:line: Name" for every cited test name that no
// file declares. files maps a path to its text. In Go files only comments are
// read, and code only where it is a -run pattern (a child test process is started
// with one); other files are read whole. In a line that is a -run pattern, or when
// a name ends in * or an ellipsis, the name may be the start of the names of
// several tests. A name introduced as "old" or "former" is history, as in "the old
// X asserted that", not a pointer to a test.
func missingCitations(files map[string]string) []string {
	var declared []string
	for path, text := range files {
		if strings.HasSuffix(path, ".go") {
			for _, m := range declaredTest.FindAllStringSubmatch(text, -1) {
				declared = append(declared, m[1])
			}
		}
	}
	exists := func(name string, prefix bool) bool {
		for _, d := range declared {
			if d == name || prefix && strings.HasPrefix(d, name) {
				return true
			}
		}
		return false
	}

	var missing []string
	for path, text := range files {
		for i, line := range strings.Split(text, "\n") {
			isRun := strings.Contains(line, "-run") || strings.Contains(line, "test.run")
			if strings.HasSuffix(path, ".go") && !isRun {
				at := strings.Index(line, "//")
				if at < 0 {
					continue
				}
				line = line[at:]
			}
			for _, loc := range citedName.FindAllStringSubmatchIndex(line, -1) {
				name := line[loc[2]:loc[3]]
				family := loc[4] >= 0
				if strings.HasPrefix(strings.TrimSpace(line), "func "+name+"(") || history.MatchString(line[:loc[0]]) {
					continue
				}
				if !exists(name, isRun || family) {
					missing = append(missing, path+":"+strconv.Itoa(i+1)+": "+name)
				}
			}
		}
	}
	sort.Strings(missing)
	return missing
}

// notOurs says whether a directory below the repository root is not the
// project's own text: tools' and builds' output, dependencies, fixtures (a
// vendored x/net has tests of its own, and its comments cite names that are no
// concern of ours), and another module that happens to be checked out inside
// (the go tool leaves those out of the module too).
func notOurs(root, path string, d fs.DirEntry) bool {
	switch d.Name() {
	case ".git", "bin", "dist", "node_modules", "vendor", "testdata":
		return true
	}
	if path == root {
		return false
	}
	_, err := os.Stat(filepath.Join(path, "go.mod"))
	return err == nil
}

// projectFiles reads the files of the project that may cite a test: its Go
// sources, Markdown, shell scripts and Makefiles, by slash-separated path.
func projectFiles(root string) (map[string]string, error) {
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if notOurs(root, path, d) {
				return filepath.SkipDir
			}
			return nil
		}
		switch ext := filepath.Ext(path); {
		case ext == ".go", ext == ".md", ext == ".sh", d.Name() == "Makefile":
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[filepath.ToSlash(path)] = string(b)
		}
		return nil
	})
	return files, err
}

func TestCitedTestNamesExist(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Skip("not run from inside the repository")
	}
	files, err := projectFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 10 {
		t.Fatalf("read only %d files: is the walk wrong?", len(files))
	}
	for _, m := range missingCitations(files) {
		t.Errorf("%s is cited but no test of that name exists (renamed or deleted? update the comment)", m)
	}
}

// 'go mod vendor' puts the dependencies' sources, with their own comments and
// tests, inside the repository: their citations are not ours to keep true, and
// the check failed on them. The same for fixtures and for other modules checked
// out below the root, while our own directories are still read.
func TestProjectFilesLeavesOutWhatIsNotTheProjects(t *testing.T) {
	dangling := "// see T~OnlyTheirsKnowsThis\n"
	tree := map[string]string{
		"go.mod":          "module example\n",
		"main.go":         "package main\n" + dangling + "func T~Ours(t *testing.T) {}\n",
		"internal/x/x.go": "package x\n" + dangling,
		"vendor/golang.org/x/net/bpf/constants.go": "package bpf\n" + dangling,
		"internal/x/vendor/y/y.go":                 "package y\n" + dangling,
		"internal/x/testdata/fixture.go":           "package fixture\n" + dangling,
		"node_modules/z/z.md":                      dangling,
		"worktree/go.mod":                          "module other\n",
		"worktree/w.go":                            "package w\n" + dangling,
	}
	root := t.TempDir()
	for path, text := range tree {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(strings.ReplaceAll(text, "T~", "Test")), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, err := projectFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range missingCitations(files) {
		got = append(got, strings.TrimPrefix(m, filepath.ToSlash(root)+"/"))
	}
	if want := []string{"internal/x/x.go:2: TestOnlyTheirsKnowsThis", "main.go:2: TestOnlyTheirsKnowsThis"}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("dangling citations found:\n%s\nwant exactly the project's own:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMissingCitationsFindsADanglingOne(t *testing.T) {
	// "T~" stands for the prefix of a test name, so that the names below are not
	// citations in the eyes of TestCitedTestNamesExist, which reads this file too.
	files := map[string]string{
		"a_test.go": "func T~Real(t *testing.T) {}\nfunc T~RealToo(t *testing.T) {}\n" +
			"// see T~Real, and T~Gone, and the T~Real* family and T~Nothing* too\n" +
			"var x = \"-test.run=^T~AlsoGone$\" // and -run T~RealT\n" +
			"var y = T~NotACommentOrAPattern\n" +
			"// the old T~Replaced asserted that, and the Former T~Deleted too, but not T~Dangling\n",
		"doc.md":   "Covered by T~Real; Makefile target T~MissingInTheDocs.\n",
		"Makefile": "go test -run T~Real\n",
	}
	for path, text := range files {
		files[path] = strings.ReplaceAll(text, "T~", "Test")
	}
	got := strings.Join(missingCitations(files), "\n")
	want := strings.Join([]string{
		"a_test.go:3: TestGone",
		"a_test.go:3: TestNothing",
		"a_test.go:4: TestAlsoGone",
		"a_test.go:6: TestDangling",
		"doc.md:1: TestMissingInTheDocs",
	}, "\n")
	if got != want {
		t.Errorf("found:\n%s\nwant:\n%s", got, want)
	}
}
