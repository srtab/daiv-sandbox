package agent

import (
	"runtime"
	"sync"
)

const reservedThreads = 64

// ReserveThreads makes the runtime start n OS threads now and keep them idle for reuse: once commands fill the
// sandbox's process cap, a thread the runtime starts later fails with EAGAIN, which is fatal to the agent.
func ReserveThreads(n int) {
	var locked sync.WaitGroup
	release := make(chan struct{})
	locked.Add(n)
	for range n {
		go func() {
			runtime.LockOSThread()
			locked.Done()
			<-release
			runtime.UnlockOSThread()
		}()
	}
	locked.Wait()
	close(release)
}
