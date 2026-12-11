package logs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The file half of log retrieval opens and reads a file. It is meant to do
// that and nothing else: no helper is shelled out to, no reader is driven by
// a child process, and the source is handed no executer it could start one
// with. Nothing enforced that. Every behavioural test here drives the file
// source directly, so a change that read a file by starting a process would
// have returned the same bytes and passed all of them.
//
// What these guards establish is bounded, and the bound is the point. They
// read the source files of the file-retrieval path and say that those files
// cannot start a process directly, because they do not import the package
// that starts one and do not name the two syscalls that would do it another
// way. They say nothing about what a package those files import may do on
// their behalf, and nothing about any behaviour at run time. The recorded
// executer in the link package covers the complementary half: that a
// dispatched file request does not reach the one process seam the agent is
// given.

// fileRetrievalSources are the files a file retrieval is made of: admission
// and the finite read, the follow loop, text classification and decoding, and
// the shared windowing primitives.
var fileRetrievalSources = []string{
	"file.go",
	"follow.go",
	"text.go",
	"logs.go",
}

// journalRetrievalSources are the rest of the package: the journal half,
// which reads through journalctl and is not guarded.
var journalRetrievalSources = []string{
	"journal.go",
	"journalfollow.go",
}

// processStartingSources are the files that legitimately start a process.
// They are the control: a guard that passed because it was pointed at the
// wrong files, or at files that no longer do what they are named for, would
// pass too, and this list is what stops it.
var processStartingSources = []string{
	"journalfollow.go",
}

// processStartingImport is the only import in this package's tree that starts
// a process.
const processStartingImport = "os/exec"

// processStartingCalls are the two ways a file could replace its own image or
// fork one without importing os/exec. Both are reachable through packages
// file.go already imports for unrelated reasons, so naming the calls is more
// precise than denying the packages.
var processStartingCalls = map[string][]string{
	"syscall": {"Exec", "ForkExec", "StartProcess"},
	"unix":    {"Exec", "ForkExec"},
}

func TestFileRetrievalSourcesCannotStartAProcess(t *testing.T) {
	for _, name := range fileRetrievalSources {
		t.Run("When "+name+" is read it should neither import nor name a way to start a process", func(t *testing.T) {
			require := require.New(t)
			file, fset := parseSource(t, name)

			for _, spec := range file.Imports {
				path, err := strconv.Unquote(spec.Path.Value)
				require.NoError(err)
				require.NotEqual(processStartingImport, path,
					"%s imports %s, so it can start a process", name, path)
			}

			ast.Inspect(file, func(n ast.Node) bool {
				selector, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := selector.X.(*ast.Ident)
				if !ok {
					return true
				}
				for _, call := range processStartingCalls[pkg.Name] {
					require.NotEqual(call, selector.Sel.Name,
						"%s names %s.%s at %s, which starts a process",
						name, pkg.Name, selector.Sel.Name, fset.Position(selector.Pos()))
				}
				return true
			})
		})
	}
}

// TestProcessStartingSourcesStillDoSo is the control for the guard above. The
// journal half does start a process, deliberately, and if it stopped doing so
// -- or were renamed, or split -- the guard would be checking a set of files
// that no longer contains the thing it is meant to exclude.
func TestProcessStartingSourcesStillDoSo(t *testing.T) {
	for _, name := range processStartingSources {
		t.Run("When "+name+" is read it should still import the way to start a process", func(t *testing.T) {
			require := require.New(t)
			file, _ := parseSource(t, name)

			var imports []string
			for _, spec := range file.Imports {
				path, err := strconv.Unquote(spec.Path.Value)
				require.NoError(err)
				imports = append(imports, path)
			}
			require.Contains(imports, processStartingImport,
				"%s is listed as a file that starts a process but no longer imports %s",
				name, processStartingImport)
		})
	}
}

// TestTheCallGuardReachesTheDeniedPackages is the control for the half of
// the guard that reads names rather than imports.
//
// A walk that visited nothing would report no denied call just as readily as
// a file that makes none. The file source uses both of the packages whose
// calls are denied, for flags and for an fcntl, so finding selectors on them
// shows the walk arrives where it would have to arrive to catch one.
func TestTheCallGuardReachesTheDeniedPackages(t *testing.T) {
	require := require.New(t)
	file, _ := parseSource(t, "file.go")

	reached := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		selector, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := selector.X.(*ast.Ident); ok {
			if _, denied := processStartingCalls[pkg.Name]; denied {
				reached[pkg.Name] = true
			}
		}
		return true
	})

	for pkg := range processStartingCalls {
		require.True(reached[pkg],
			"the walk never reached a %s selector, so it would not have caught a denied call on one", pkg)
	}
}

// TestEveryPackageSourceIsClassified keeps the guard honest as the package
// grows. A new file belongs to the file path or to the journal path, and
// saying which is a deliberate act; a file in neither list would otherwise be
// unguarded without anyone choosing that.
func TestEveryPackageSourceIsClassified(t *testing.T) {
	require := require.New(t)

	classified := make(map[string]bool, len(fileRetrievalSources)+len(journalRetrievalSources))
	for _, name := range append(append([]string{}, fileRetrievalSources...), journalRetrievalSources...) {
		require.False(classified[name], "%s is listed as both a file source and a journal source", name)
		classified[name] = true
	}
	for _, name := range processStartingSources {
		require.True(classified[name], "%s starts a process but is in neither path", name)
	}

	entries, err := os.ReadDir(".")
	require.NoError(err)

	var unclassified []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if !classified[name] {
			unclassified = append(unclassified, name)
		}
	}
	require.Empty(unclassified,
		"every source in this package belongs either to the file path or to the journal path; classify %v",
		unclassified)
}

// parseSource reads one of this package's own source files. Imports alone are
// not enough: the guard also looks at what the file names.
func parseSource(t *testing.T, name string) (*ast.File, *token.FileSet) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.SkipObjectResolution)
	require.NoError(t, err, "reading %s", name)
	return file, fset
}
