package cmdplan

import (
	"fmt"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// ControlledProgram uses the same literal AST and restricted filters as read-only analysis.
// Mutation permission is supplied separately by the platform execution ledger.
func ControlledProgram(command string) (Program, error) {
	if len(command) == 0 || len(command) > 4096 {
		return Program{}, fmt.Errorf("invalid command size")
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return Program{}, err
	}
	b := builder{allowMutation: true}
	for _, stmt := range file.Stmts {
		if err := b.cmd(stmt); err != nil {
			return Program{}, err
		}
	}
	if b.programEmpty() {
		return Program{}, errUnsupported
	}
	for i := range b.program.Commands {
		for j := range b.program.Commands[i].Stages {
			stage := &b.program.Commands[i].Stages[j]
			if stage.Kind != StageKubectl {
				continue
			}
			deleting := false
			for _, arg := range stage.Argv {
				if arg == "delete" {
					deleting = true
					break
				}
			}
			if deleting {
				filtered := stage.Argv[:0]
				for k := 0; k < len(stage.Argv); k++ {
					key, _, assigned := strings.Cut(stage.Argv[k], "=")
					if key == "--wait" {
						if !assigned && k+1 < len(stage.Argv) && (stage.Argv[k+1] == "true" || stage.Argv[k+1] == "false") {
							k++
						}
						continue
					}
					filtered = append(filtered, stage.Argv[k])
				}
				stage.Argv = append(filtered, "--wait=false")
			}
		}
	}
	return b.program, nil
}

func validateMutationArgv(argv []string) error {
	verb := ""
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		key, _, _ := strings.Cut(arg, "=")
		if verb == "" && (key == "-n" || key == "--namespace") {
			if !strings.Contains(arg, "=") {
				i++
			}
			continue
		}
		if verb == "" && !strings.HasPrefix(arg, "-") {
			verb = arg
		}
		switch key {
		case "--dry-run", "-f", "--filename", "-k", "--kustomize", "--patch-file", "--template-file", "--template", "--kuberc", "--cache-dir", "--profile", "--profile-output", "--context", "--cluster", "--user", "--server", "-s", "--kubeconfig", "--as", "--as-group", "--token", "--certificate-authority", "--client-certificate", "--client-key", "--insecure-skip-tls-verify", "--raw", "--log-file", "--log-dir", "--v", "-v":
			return fmt.Errorf("local files and identity overrides are unavailable")
		}
		if strings.HasPrefix(arg, "-f") && arg != "--force" || strings.HasPrefix(arg, "-k") || strings.HasPrefix(arg, "-v") || strings.HasPrefix(key, "--as-") {
			return errUnsupported
		}
		if strings.HasPrefix(key, "--from-file") || strings.HasPrefix(key, "--v=") || strings.HasPrefix(key, "--log") {
			return errUnsupported
		}
	}
	switch verb {
	case "patch", "label", "annotate", "rollout", "set", "cordon", "uncordon", "taint", "delete", "scale":
		return nil
	}
	return fmt.Errorf("unsupported controlled mutation")
}
