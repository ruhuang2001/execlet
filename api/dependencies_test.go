package api_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestProductionDependencyBoundaries(t *testing.T) {
	const project = "github.com/ruhuang2001/execlet/"
	const mcp = "github.com/modelcontextprotocol/go-sdk"
	for _, tc := range []struct {
		root   string
		denied []string
	}{
		{"../cmd/execletd", []string{mcp}},
		{"../sandbox-go", []string{mcp, project + "internal/daemon", project + "internal/dockerapi", project + "internal/dockerbackend"}},
		{"../internal/daemon", []string{project + "internal/dockerapi", project + "internal/dockerbackend"}},
	} {
		t.Run(tc.root, func(t *testing.T) {
			out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", tc.root).CombinedOutput()
			if err != nil {
				t.Fatalf("go list: %v\n%s", err, out)
			}
			for dep := range strings.FieldsSeq(string(out)) {
				for _, deny := range tc.denied {
					if dep == deny || strings.HasPrefix(dep, deny+"/") {
						t.Errorf("%s links %s", tc.root, dep)
					}
				}
			}
		})
	}
}
