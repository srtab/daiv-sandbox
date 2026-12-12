// Command clockrepro arms many Go timers while other threads stay busy, and prints one line when each
// timer is armed and when it fires. The host stamps the lines (docker logs --timestamps), so a timer
// that fires early by the host's clock shows up even though the sandbox's own clock says it was on time.
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"
)

func main() {
	busy := flag.Int("busy", 16, "busy goroutines")
	timers := flag.Int("timers", 64, "timer goroutines")
	d := flag.Duration("d", 10*time.Second, "timer duration")
	run := flag.Duration("run", 3*time.Minute, "total run time")
	flag.Parse()

	stop := make(chan struct{})
	for range *busy {
		go func() {
			x := 0
			for {
				select {
				case <-stop:
					return
				default:
				}
				for i := range 200000 {
					x += i
				}
				runtime.Gosched()
				time.Sleep(time.Millisecond)
			}
		}()
	}
	var mu sync.Mutex
	out := func(format string, a ...any) {
		mu.Lock()
		fmt.Fprintf(os.Stdout, format+"\n", a...)
		mu.Unlock()
	}
	var wg sync.WaitGroup
	deadline := time.Now().Add(*run)
	for g := range *timers {
		wg.Go(func() {
			time.Sleep(time.Duration(g) * *d / time.Duration(*timers))
			for seq := 0; time.Now().Before(deadline); seq++ {
				armed := time.Now()
				out("arm g=%d seq=%d", g, seq)
				<-time.After(*d)
				out("fire g=%d seq=%d inner=%.3f", g, seq, time.Since(armed).Seconds())
			}
		})
	}
	wg.Wait()
	close(stop)
}
