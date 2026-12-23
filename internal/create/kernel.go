package create

import (
	"fmt"
	"slices"
	"strings"
)

const DefaultKernel = "lts"

var kernelVariants = [...]string{DefaultKernel, "virt", "stable"}

func ValidateKernel(kernel string) error {
	if !slices.Contains(kernelVariants[:], kernel) {
		return fmt.Errorf("unsupported kernel %q (choose %s)", kernel, strings.Join(kernelVariants[:], ", "))
	}

	return nil
}
