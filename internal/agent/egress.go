package agent

import (
	"io"
	"net"
	"time"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

func (a *Agent) forwardEgress(c net.Conn) {
	defer c.Close()
	sess := a.newestAttach()
	if sess == nil {
		return
	}
	st, err := sess.OpenStream()
	if err != nil {
		return
	}
	defer st.Close()
	if err := wire.WriteMsg(st, wire.Request{Op: wire.OpEgress}); err != nil {
		return
	}
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(st, c)
		st.Close()
		done <- err
	}()
	go func() {
		_, err := io.Copy(c, st)
		if cw, ok := c.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- err
	}()
	for range 2 {
		if err := <-done; err != nil {
			c.Close()
			_ = st.SetDeadline(time.Now())
		}
	}
}
