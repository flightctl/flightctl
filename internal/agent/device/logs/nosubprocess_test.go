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

// Every behavioural test drives the file source directly, so an implementation
// that read a file by starting a process would return the same bytes and pass
// all of them. These checks read the package's own sources instead and make
// such an implementation a build failure.

var fileRetrievalSources = []string{"file.go", "follow.go", "text.go", "logs.go"}

var journalRetrievalSources = []string{"journal.go", "journalfollow.go"}

var processStartingSources = []string{"journalfollow.go"}

const processStartingImport = "os/exec"

// Naming the calls is more precise than denying the packages: file.go already
// imports both for open flags and an fcntl.
var processStartingCalls = map[string][]string{
	"syscall": {"Exec", "ForkExec", "StartProcess"},
	"unix":    {"Exec", "ForkExec"},
}

func parseSource(t *testing.T, name string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(".", name), nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	return file
}

func imports(file *ast.File) []string {
	var out []string
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		out = append(out, path)
	}
	return out
}

func TestFileRetrievalSourcesCannotStartAProcess(t *testing.T) {
	for _, name := range fileRetrievalSources {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			file := parseSource(t, name)

			require.NotContains(imports(file), processStartingImport,
				"when a file retrieval source imports a process starter it should be a build failure")

			ast.Inspect(file, func(n ast.Node) bool {
				selector, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := selector.X.(*ast.Ident)
				if !ok {
					return true
				}
				for _, denied := range processStartingCalls[pkg.Name] {
					require.NotEqual(denied, selector.Sel.Name,
						"when a file retrieval source calls %s.%s it should be a build failure", pkg.Name, denied)
				}
				return true
			})
		})
	}
}

func TestProcessStartingSourcesStillDoSo(t *testing.T) {
	// A control for the exclusion: if the journal half stopped starting a
	// process, the guard above would be checking a set that no longer contains
	// the thing it excludes.
	for _, name := range processStartingSources {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, imports(parseSource(t, name)), processStartingImport)
		})
	}
}

func TestTheCallGuardReachesTheDeniedPackages(t *testing.T) {
	// A control for the name half: the walk must arrive where it would have to
	// in order to catch a violation.
	require := require.New(t)
	seen := map[string]bool{}
	ast.Inspect(parseSource(t, "file.go"), func(n ast.Node) bool {
		if selector, ok := n.(*ast.SelectorExpr); ok {
			if pkg, ok := selector.X.(*ast.Ident); ok {
				if _, denied := processStartingCalls[pkg.Name]; denied {
					seen[pkg.Name] = true
				}
			}
		}
		return true
	})
	for pkg := range processStartingCalls {
		require.True(seen[pkg], "when the walk runs it should reach a %s selector", pkg)
	}
}

func TestEveryPackageSourceIsClassified(t *testing.T) {
	require := require.New(t)

	classified := map[string]int{}
	for _, name := range fileRetrievalSources {
		classified[name]++
	}
	for _, name := range journalRetrievalSources {
		classified[name]++
	}
	for name, count := range classified {
		require.Equal(1, count, "when %s is classified it should appear in exactly one list", name)
	}
	for _, name := range processStartingSources {
		require.Contains(classified, name, "when %s may start a process it should still be classified", name)
	}

	entries, err := os.ReadDir(".")
	require.NoError(err)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		require.Contains(classified, name, "when %s is added it should be classified by this guard", name)
	}
}

func TestPermittedFileRootsIsOneCompiledRoot(t *testing.T) {
	require := require.New(t)
	require.Equal([]string{"/var/log"}, permittedFileRoots,
		"when the permitted root changes it should be a deliberate edit, not a configuration value")
}
