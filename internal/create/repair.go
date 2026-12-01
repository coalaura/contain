package create

import (
	_ "embed"
	"strings"
)

//go:embed repair.sh
var repairScript string

func AppendRepair(path, repository, marker string, yes bool) error {
	mode := "-p"

	if yes {
		mode = "-y"
	}

	script := strings.ReplaceAll(repairScript, "\r\n", "\n")
	script = strings.ReplaceAll(script, "@STATUS_MARKER@", marker)
	script = strings.ReplaceAll(script, "@REPAIR_MODE@", mode)

	files := []initramfsEntry{
		{name: "contain-repair.sh", mode: 0100755, body: script},
		{name: "etc/apk/repositories", mode: 0100644, body: repository + "/main\n"},
	}

	return appendInitramfs(path, files)
}
