package engine

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const modulePath = "github.com/qxtaiba/okdctl/internal/"

func internalImports(t *testing.T) map[string][]string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`, modulePath+"...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	imports := map[string][]string{}
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		pkg := strings.TrimPrefix(fields[0], modulePath)
		imports[pkg] = nil
		for _, imp := range fields[1:] {
			if rest, ok := strings.CutPrefix(imp, modulePath); ok {
				imports[pkg] = append(imports[pkg], rest)
			}
		}
	}
	return imports
}

func TestImportRules(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	imports := internalImports(t)
	// config and model sit at the netutil tier: nothing heavier than the leaf helpers.
	heavy := []string{"proxmox", "agent", "cluster", "engine", "steps", "cli", "tui", "handoff", "executor", "download"}
	forbids := map[string][]string{
		"config":  heavy,
		"model":   heavy,
		"agent":   {"cluster", "proxmox"},
		"cluster": {"agent", "proxmox"},
		"proxmox": {"agent", "cluster"},
		"handoff": {"agent", "proxmox"},
	}
	for pkg, banned := range forbids {
		for _, imp := range imports[pkg] {
			if slices.Contains(banned, imp) {
				t.Errorf("%s imports %s", pkg, imp)
			}
		}
	}
	requires := map[string][]string{
		"cli":     {"engine"},
		"engine":  {"agent", "cluster", "proxmox", "steps"},
		"handoff": {"cluster"},
	}
	for pkg, wanted := range requires {
		for _, imp := range wanted {
			if !slices.Contains(imports[pkg], imp) {
				t.Errorf("%s does not import %s", pkg, imp)
			}
		}
	}
	// render is the third presentation package beside cli and tui.
	mayImportTUI := func(pkg string) bool { return pkg == "cli" || pkg == "render" || strings.HasPrefix(pkg, "tui") }
	for pkg, imps := range imports {
		if slices.Contains(imps, "cli") {
			t.Errorf("%s imports cli", pkg)
		}
		if !mayImportTUI(pkg) && slices.ContainsFunc(imps, func(i string) bool { return strings.HasPrefix(i, "tui") }) {
			t.Errorf("%s imports tui", pkg)
		}
	}
}
