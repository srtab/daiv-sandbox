package node

import (
	"fmt"
	"slices"
)

func ResolveRuntime(requested string, registered []string) (runtime, warning string, err error) {
	has := slices.Contains(registered, "runsc")
	switch requested {
	case "auto":
		if has {
			return "runsc", "", nil
		}
		return "runc", "runsc is not registered with Docker; sessions run without gVisor", nil
	case "runsc":
		if !has {
			return "", "", fmt.Errorf("DAIV_SANDBOX_RUNTIME=runsc but runsc is not registered with Docker (registered: %v)", registered)
		}
		return "runsc", "", nil
	case "runc":
		return "runc", "", nil
	}
	return "", "", fmt.Errorf("unknown runtime %q", requested)
}
