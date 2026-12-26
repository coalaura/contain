package create

import (
	"fmt"
	"slices"
	"strings"
)

const DefaultKernel = "lts"

type Installation struct {
	Kernel string
	Tools  bool
	Agents []string
}

var (
	kernelVariants = [...]string{DefaultKernel, "virt", "stable"}
	agentNames     = [...]string{"opencode", "codex", "claude", "pi"}
)

func (install Installation) Validate() error {
	if !slices.Contains(kernelVariants[:], install.Kernel) {
		return fmt.Errorf("--kernel: unsupported kernel %q (choose %s)", install.Kernel, strings.Join(kernelVariants[:], ", "))
	}

	for index, name := range install.Agents {
		if !slices.Contains(agentNames[:], name) {
			return fmt.Errorf("--agents: unsupported agent %q (choose %s)", name, strings.Join(agentNames[:], ", "))
		}

		if slices.Contains(install.Agents[:index], name) {
			return fmt.Errorf("--agents: duplicate agent %q", name)
		}
	}

	return nil
}
