package agent

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/srtab/daiv-sandbox/poc/internal/wire"
)

const (
	socksVersion       = 5
	socksCmdConnect    = 1
	socksAtypIPv4      = 1
	socksAtypDomain    = 3
	socksAtypIPv6      = 4
	socksSucceeded     = 0
	socksGeneralFail   = 1
	socksNotAllowed    = 2
	socksRefused       = 5
	socksCmdNotSupport = 7
	socksAtypNotSupp   = 8
)

func (a *Agent) acceptSocks(ctx context.Context, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("accept socks: %v", err)
			pause(ctx)
			continue
		}
		select {
		case a.egressSlots <- struct{}{}:
			go func() {
				defer func() { <-a.egressSlots }()
				a.serveSocks(c)
			}()
		default:
			c.Close()
		}
	}
}

func (a *Agent) serveSocks(conn net.Conn) {
	defer conn.Close()
	host, port, err := socksHandshake(conn)
	if err != nil {
		return
	}
	if !validDomain(host) {
		socksReply(conn, socksGeneralFail)
		return
	}
	sess := a.newestAttach()
	if sess == nil {
		socksReply(conn, socksGeneralFail)
		return
	}
	if isLoopback(host) {
		st, err := wire.Open(context.Background(), sess, wire.OpLoopback, wire.DialArgs{Port: int(port)})
		if err != nil {
			code := byte(socksGeneralFail)
			var re *wire.RemoteError
			if errors.As(err, &re) {
				code = socksRefused
			}
			socksReply(conn, code)
			return
		}
		socksReply(conn, socksSucceeded)
		wire.Splice(conn, st)
		return
	}
	st, err := sess.OpenStream()
	if err != nil {
		socksReply(conn, socksGeneralFail)
		return
	}
	defer st.Close()
	if err := wire.WriteMsg(st, wire.Request{Op: wire.OpEgress}); err != nil {
		socksReply(conn, socksGeneralFail)
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))
	if _, err := fmt.Fprintf(st, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		socksReply(conn, socksGeneralFail)
		return
	}
	br := bufio.NewReader(st)
	code, err := readConnectReply(br)
	if err != nil || code != 200 {
		socksReply(conn, socksNotAllowed)
		return
	}
	socksReply(conn, socksSucceeded)
	if n := br.Buffered(); n > 0 {
		buffered, _ := br.Peek(n)
		if _, err := conn.Write(buffered); err != nil {
			return
		}
	}
	wire.Splice(conn, st)
}

func isLoopback(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func validDomain(host string) bool {
	if len(host) < 1 || len(host) > 255 {
		return false
	}
	for i := 0; i < len(host); i++ {
		if host[i] <= ' ' || host[i] > '~' {
			return false
		}
	}
	return true
}

// readConnectReply returns the proxy's CONNECT status code. Not http.ReadResponse: net/http would bloat the agent binary.
func readConnectReply(br *bufio.Reader) (int, error) {
	tp := textproto.NewReader(br)
	line, err := tp.ReadLine()
	if err != nil {
		return 0, err
	}
	proto, rest, _ := strings.Cut(line, " ")
	codeText, _, _ := strings.Cut(rest, " ")
	code, err := strconv.Atoi(codeText)
	if err != nil || len(codeText) != 3 || !strings.HasPrefix(proto, "HTTP/1.") {
		return 0, fmt.Errorf("malformed CONNECT reply %q", line)
	}
	if _, err := tp.ReadMIMEHeader(); err != nil {
		return 0, err
	}
	return code, nil
}

func socksHandshake(conn net.Conn) (string, uint16, error) {
	var head [2]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return "", 0, err
	}
	if head[0] != socksVersion {
		return "", 0, fmt.Errorf("unsupported SOCKS version %d", head[0])
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(conn, methods); err != nil {
		return "", 0, err
	}
	if _, err := conn.Write([]byte{socksVersion, 0}); err != nil {
		return "", 0, err
	}
	var req [4]byte
	if _, err := io.ReadFull(conn, req[:]); err != nil {
		return "", 0, err
	}
	if req[1] != socksCmdConnect {
		socksReply(conn, socksCmdNotSupport)
		return "", 0, fmt.Errorf("unsupported SOCKS command %d", req[1])
	}
	var host string
	switch req[3] {
	case socksAtypIPv4:
		addr := make([]byte, 4)
		if _, err := io.ReadFull(conn, addr); err != nil {
			return "", 0, err
		}
		host = net.IP(addr).String()
	case socksAtypIPv6:
		addr := make([]byte, 16)
		if _, err := io.ReadFull(conn, addr); err != nil {
			return "", 0, err
		}
		host = net.IP(addr).String()
	case socksAtypDomain:
		var size [1]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return "", 0, err
		}
		name := make([]byte, size[0])
		if _, err := io.ReadFull(conn, name); err != nil {
			return "", 0, err
		}
		host = string(name)
	default:
		socksReply(conn, socksAtypNotSupp)
		return "", 0, fmt.Errorf("unsupported SOCKS address type %d", req[3])
	}
	var portBytes [2]byte
	if _, err := io.ReadFull(conn, portBytes[:]); err != nil {
		return "", 0, err
	}
	return host, binary.BigEndian.Uint16(portBytes[:]), nil
}

func socksReply(conn net.Conn, code byte) {
	_, _ = conn.Write([]byte{socksVersion, code, 0, socksAtypIPv4, 0, 0, 0, 0, 0, 0})
}
