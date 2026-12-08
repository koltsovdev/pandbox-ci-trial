package mattermost

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
)

func TestMattermostCopyUsesPandbox(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	oldName := regexp.MustCompile(`\bV1\b`)
	positions := token.NewFileSet()
	for _, filename := range files {
		if strings.HasSuffix(filename, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(positions, filename, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		// Check literals before posts, controls, and errors assemble them into
		// responses. Ignore imports, struct tags, and structured log calls.
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.ImportSpec, *ast.Field:
				return false
			case *ast.CallExpr:
				if method, ok := node.Fun.(*ast.SelectorExpr); ok {
					if receiver, ok := method.X.(*ast.SelectorExpr); ok && receiver.Sel.Name == "Logger" {
						return false
					}
				}
			case *ast.BasicLit:
				if node.Kind == token.STRING {
					value, err := strconv.Unquote(node.Value)
					if err != nil {
						t.Fatal(err)
					}
					if oldName.MatchString(value) {
						t.Errorf("%s: use Pandbox in %q", positions.Position(node.Pos()), value)
					}
				}
			}
			return true
		})
	}
}

func TestStateLabelFormatsNewStates(t *testing.T) {
	for state, want := range map[string]string{
		"stopping": "Stopping", "waiting_for_tool": "Waiting for tool", "": "Unknown",
	} {
		if got := chatintegrations.StateLabel(state); got != want {
			t.Errorf("chatintegrations.StateLabel(%q) = %q, want %q", state, got, want)
		}
	}
}
