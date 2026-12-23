package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

const loopbackDialTimeout = 10 * time.Second

// spliceLoopback joins a browser's stream for localhost:<port> to the same port inside the session's
// sandbox; it never starts a stopped sandbox.
func (m *Manager) spliceLoopback(ctx context.Context, id string, raw json.RawMessage, c net.Conn) {
	// A page reaching the sandbox's egress listener would pass as the sandbox's traffic and skip the browser rule.
	args, ok := dialArgs(raw)
	if !ok {
		refuse(c, args.Port)
		return
	}
	st, err := m.dialSandbox(ctx, id, args.Port)
	if err != nil {
		refuse(c, args.Port)
		return
	}
	if err := wire.Reply(c, nil, nil); err != nil {
		st.Close()
		return
	}
	wire.Splice(c, st)
}

// dialArgs refuses the egress listener's port: every container of a session has its own.
func dialArgs(raw json.RawMessage) (args wire.DialArgs, ok bool) {
	err := json.Unmarshal(raw, &args)
	return args, err == nil && args.Port >= 1 && args.Port <= 65535 && args.Port != wire.EgressPort
}

func (m *Manager) dialSandbox(ctx context.Context, id string, port int) (*yamux.Stream, error) {
	ctx, cancel := context.WithTimeout(ctx, loopbackDialTimeout)
	defer cancel()
	var st *yamux.Stream
	err := m.do(ctx, id, wire.OpDial, func(s *yamux.Session) error {
		var err error
		st, err = wire.Open(ctx, s, wire.OpDial, wire.DialArgs{Port: port})
		return err
	})
	return st, err
}

func refuse(c net.Conn, port int) {
	_ = wire.Reply(c, nil, &wire.RemoteError{Code: wire.CodeRefused, Message: fmt.Sprintf("nothing reachable on port %d", port)})
}
