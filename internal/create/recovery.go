package create

import (
	_ "embed"
	"strconv"
	"strings"
)

//go:embed recovery.sh
var recoveryScript string

//go:embed repair.sh
var repairScript string

//go:embed resize.sh
var resizeScript string

func AppendRepair(path, repository, marker string, yes bool) error {
	mode := "-p"

	if yes {
		mode = "-y"
	}

	action := strings.ReplaceAll(repairScript, "@REPAIR_MODE@", mode)

	return appendRecovery(path, repository, marker, "contain-repair.sh", "e2fsprogs", action)
}

func AppendResize(path, repository, marker string, size int64) error {
	action := strings.ReplaceAll(resizeScript, "@SIZE_KIB@", strconv.FormatInt(size/1024, 10))

	return appendRecovery(path, repository, marker, "contain-resize.sh", "e2fsprogs e2fsprogs-extra", action)
}

func appendRecovery(path, repository, marker, name, packages, action string) error {
	script := strings.ReplaceAll(recoveryScript, "@STATUS_MARKER@", marker)
	script = strings.ReplaceAll(script, "@PACKAGES@", packages)
	script = strings.ReplaceAll(script, "@ACTION@", action)
	script = strings.ReplaceAll(script, "\r\n", "\n")

	files := []initramfsEntry{
		{name: name, mode: 0100755, body: script},
		{name: "etc/apk/repositories", mode: 0100644, body: repository + "/main\n"},
	}

	return appendInitramfs(path, files)
}
