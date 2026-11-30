package delivery_test

import (
	"io/fs"
	"os"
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
