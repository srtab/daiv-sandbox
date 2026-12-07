package agent

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func threadCount(t *testing.T) int {
	t.Helper()
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(status), "\n") {
		if v, ok := strings.CutPrefix(line, "Threads:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatal("no Threads line in /proc/self/status")
	return 0
}

func TestReserveThreadsKeepsThemForReuse(t *testing.T) {
	const n = 96
	if before := threadCount(t); before >= n {
		t.Skipf("the test process already has %d threads", before)
	}
	ReserveThreads(n)
	runtime.GC()
	time.Sleep(200 * time.Millisecond)
	if got := threadCount(t); got < n {
		t.Errorf("%d threads after reserving %d", got, n)
	}
}
