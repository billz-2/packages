package delivery_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// elision splits a README snippet into parts that each appear, line for line, in an example.
const elision = "// …"

var goBlock = regexp.MustCompile("(?s)```go\n(.*?)```")

// TestREADME_SnippetsAreCompiledExamples keeps every Go snippet of the README a copy of the code in an
// example_test.go of the module, which go vet and go test compile. The logger adapter imports the root
// module, which this module must not require: it is compiled in a scratch module instead (see the PR).
func TestREADME_SnippetsAreCompiledExamples(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	require.NoError(t, err)

	var examples [][]string
	require.NoError(t, filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.Name() != "example_test.go" {
			return walkErr
		}
		content, readErr := os.ReadFile(path)
		examples = append(examples, lines(string(content)))

		return readErr
	}))
	require.GreaterOrEqual(t, len(examples), 3)

	blocks := goBlock.FindAllStringSubmatch(string(readme), -1)
	require.GreaterOrEqual(t, len(blocks), 6)
	for _, block := range blocks {
		if strings.Contains(block[1], `"github.com/billz-2/packages/pkg/logger"`) {
			continue
		}
		for _, part := range parts(block[1]) {
			assert.Truef(t, inAny(examples, part), "the README snippet is not in an example_test.go:\n%s",
				strings.Join(part, "\n"))
		}
	}
}

// tagged is a snippet marked for the program that the README's steps make: its imports, its declarations
// (file) and the body of run, in that order.
var tagged = regexp.MustCompile("(?s)<!-- readme_test: (imports|file|run) -->\\s*```go\\n(.*?)```")

// TestREADME_TheStepsCompileInTheirOrder builds the README's snippets of steps 3–6 as one program, so that a
// name used before the step that declares it, or a method the steps' Logger does not have, fails here.
func TestREADME_TheStepsCompileInTheirOrder(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	require.NoError(t, err)

	var imports, decls, body strings.Builder
	for _, m := range tagged.FindAllStringSubmatch(string(readme), -1) {
		switch m[1] {
		case "imports":
			imports.WriteString(m[2])
		case "file":
			decls.WriteString(m[2] + "\n")
		case "run":
			body.WriteString(m[2] + "\n")
		}
	}
	require.NotZero(t, imports.Len(), "the README tags its imports")
	require.GreaterOrEqual(t, strings.Count(body.String(), "\n"), 100, "the README tags the steps of run")

	program := "package readme\n\n" + imports.String() + "\n" + decls.String() +
		"\nfunc run(cfg Config, log Logger) error {\n" + body.String() + "}\n"
	path := filepath.Join(t.TempDir(), "readme.go")
	require.NoError(t, os.WriteFile(path, []byte(program), 0o600))

	// the module's directory, so that the program builds against this module's packages
	out, err := exec.Command("go", "vet", path).CombinedOutput()
	require.NoError(t, err, "the README's steps do not compile in their order:\n%s", out)
}

// lines are the lines of code without their indentation, blank lines left out.
func lines(code string) []string {
	var out []string
	for _, line := range strings.Split(code, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}

	return out
}

// parts are the lines of a snippet, split at the elisions.
func parts(code string) [][]string {
	out := [][]string{nil}
	for _, line := range lines(code) {
		if line == elision {
			out = append(out, nil)

			continue
		}
		out[len(out)-1] = append(out[len(out)-1], line)
	}

	return out
}

func inAny(examples [][]string, want []string) bool {
	for _, example := range examples {
		for i := 0; i+len(want) <= len(example); i++ {
			if slices.Equal(example[i:i+len(want)], want) {
				return true
			}
		}
	}

	return false
}
