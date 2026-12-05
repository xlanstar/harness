package harness_test

import (
	"os/exec"
	"strings"
	"testing"
)

const module = "github.com/xlanstar/harness/"

// forbidden maps a package prefix (relative to the module) to import
// prefixes it must not use. Only non-test imports are checked.
var forbidden = map[string][]string{
	// Dependencies flow downward only: extension → session → agent → ai.
	"ai":      {module + "agent", module + "session", module + "extension"},
	"agent":   {module + "session", module + "extension"},
	"session": {module + "extension"},
}

// kernelBanned are standard-library imports the kernel (agent, session) must
// not use: no I/O except through Store, no reflection. Only the two packages
// themselves are the kernel; their subpackages (agent/tool, session/memstore,
// session/filestore) may use these but still follow their layer's rule above.
var kernelBanned = []string{"reflect", "unsafe", "os", "net", "io/fs", "io/ioutil", "log"}

// modules are the directories of this repository's modules. ai is a
// separate module so services can use it without the rest of the framework.
var modules = []string{".", "ai"}

func TestLayering(t *testing.T) {
	var out []byte
	const importsFormat = `{{.ImportPath}}{{range .Imports}} {{.}}{{end}}`
	for _, dir := range modules {
		cmd := exec.CommandContext(t.Context(), "go", "list", "-f", importsFormat, "./...")
		cmd.Dir = dir
		list, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list in %s: %v\n%s", dir, err, list)
		}
		out = append(out, list...)
	}
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		pkg, imports := strings.TrimPrefix(fields[0], module), fields[1:]
		layer, _, _ := strings.Cut(pkg, "/")
		isKernel := pkg == "agent" || pkg == "session"
		for _, imp := range imports {
			// examples are leaves: runnable programs nothing may depend on.
			if layer != "examples" && hasPathPrefix(imp, module+"examples") {
				t.Errorf("%s must not import %s", pkg, imp)
			}
			for _, bad := range forbidden[layer] {
				if hasPathPrefix(imp, bad) {
					t.Errorf("%s must not import %s", pkg, imp)
				}
			}
			if isKernel {
				for _, bad := range kernelBanned {
					if hasPathPrefix(imp, bad) {
						t.Errorf("kernel package %s must not import %s", pkg, imp)
					}
				}
			}
		}
	}
}

// TestAIModule checks that the ai module stands alone: it must not
// require the framework module that depends on it.
func TestAIModule(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-m", "all")
	cmd.Dir = "ai"
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -m: %v\n%s", err, out)
	}
	framework := strings.TrimSuffix(module, "/")
	for line := range strings.Lines(string(out)) {
		if path, _, _ := strings.Cut(strings.TrimSpace(line), " "); path == framework {
			t.Errorf("ai module must not require %s", path)
		}
	}
}

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}
