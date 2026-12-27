package node

import (
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	// No container dies with the fake's sandboxes, so a command a test left running keeps its two goroutines.
	const execs = "github.com/srtab/daiv-sandbox/internal/agent.(*Execs)."
	goleak.VerifyTestMain(m, goleak.IgnoreAnyFunction(execs+"waitOne"), goleak.IgnoreAnyFunction(execs+"collect"))
}
