package node

import (
	"fmt"
	"os"
	"strings"
)

const clocksourcePath = "/sys/devices/system/clocksource/clocksource0/current_clocksource"

func checkClock(path, runtime string) (source, warning string) {
	b, err := os.ReadFile(path)
	if err != nil {
		if runtime == "runsc" {
			return "", fmt.Sprintf("cannot read the host clocksource: %v", err)
		}
		return "", ""
	}
	source = strings.TrimSpace(string(b))
	if runtime == "runsc" && source != "tsc" {
		warning = fmt.Sprintf("runsc reads the TSC, but the host clocksource is %q; sandbox timers may fire early or late", source)
	}
	return source, warning
}

func CheckClock(runtime string) (source, warning string) {
	return checkClock(clocksourcePath, runtime)
}
