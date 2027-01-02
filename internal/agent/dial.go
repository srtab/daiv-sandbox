package agent

import (
	"encoding/json"
	"net"
	"strconv"

	"github.com/srtab/daiv-sandbox/internal/wire"
)

func dialOp(raw json.RawMessage, st net.Conn) { dialPort(raw, st, st) }

func dockerDialOp(raw json.RawMessage, st net.Conn) { dialPort(raw, st, wire.NewDuplex(st)) }

func dialPort(raw json.RawMessage, st, data net.Conn) {
	args, err := decode[wire.DialArgs](raw)
	if err == nil && (args.Port < 1 || args.Port > 65535) {
		err = &wire.RemoteError{Code: wire.CodeBadRequest, Message: "port out of range"}
	}
	if err != nil {
		_ = wire.Reply(st, nil, err)
		return
	}
	c, err := dialLoopback(args.Port)
	if err != nil {
		_ = wire.Reply(st, nil, &wire.RemoteError{Code: wire.CodeRefused, Message: err.Error()})
		return
	}
	if err := wire.Reply(st, nil, nil); err != nil {
		c.Close()
		return
	}
	wire.Splice(data, c)
}

func dialLoopback(port int) (net.Conn, error) {
	p := strconv.Itoa(port)
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", p))
	if err == nil {
		return c, nil
	}
	if c, err6 := net.Dial("tcp", net.JoinHostPort("::1", p)); err6 == nil {
		return c, nil
	}
	return nil, err
}
