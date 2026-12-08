package dialer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/srtab/daiv-sandbox/poc/internal/obs"
)

const (
	maxRequestLine = 512
	requestTimeout = 10 * time.Second
	maxErrMessage  = 400
)

type closeWriter interface{ CloseWrite() error }

func Serve(ln net.Listener, dialTimeout time.Duration) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		obs.Go("dialer connection", func() { handle(c, dialTimeout) })
	}
}

func readRequest(c net.Conn) (string, error) {
	c.SetReadDeadline(time.Now().Add(requestTimeout))
	defer c.SetReadDeadline(time.Time{})
	line := make([]byte, 0, 64)
	one := make([]byte, 1)
	for {
		if _, err := c.Read(one); err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return string(line), nil
		}
		if len(line) >= maxRequestLine {
			return "", errors.New("request too long")
		}
		line = append(line, one[0])
	}
}

func validTarget(target string) error {
	host, port, err := net.SplitHostPort(target)
	if err != nil || host == "" {
		return errors.New("want host:port")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("invalid port")
	}
	return nil
}

func reply(c net.Conn, msg string) {
	msg = strings.NewReplacer("\n", " ", "\r", " ").Replace(msg)
	if len(msg) > maxErrMessage {
		msg = msg[:maxErrMessage]
	}
	c.Write([]byte("ERR " + msg + "\n"))
}

func handle(c net.Conn, dialTimeout time.Duration) {
	defer c.Close()
	target, err := readRequest(c)
	if err != nil {
		return
	}
	if err := validTarget(target); err != nil {
		reply(c, err.Error())
		return
	}
	slog.Debug("dial", "target", target)
	up, err := (&net.Dialer{Timeout: dialTimeout}).Dial("tcp", target)
	if err != nil {
		slog.Warn("dial failed", "target", target, "error", err)
		reply(c, err.Error())
		return
	}
	defer up.Close()
	if _, err := c.Write([]byte("OK\n")); err != nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	obs.Go("dialer upstream pipe", func() { pipe(&wg, up, c) })
	obs.Go("dialer client pipe", func() { pipe(&wg, c, up) })
	wg.Wait()
}

func pipe(wg *sync.WaitGroup, dst, src net.Conn) {
	defer wg.Done()
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				src.Close()
				return
			}
		}
		if err != nil {
			if cw, ok := dst.(closeWriter); ok {
				cw.CloseWrite()
			} else {
				dst.Close()
			}
			return
		}
	}
}

func Dial(ctx context.Context, socketPath, hostport string) (net.Conn, error) {
	if len(hostport) > maxRequestLine || strings.ContainsAny(hostport, "\r\n") {
		return nil, errors.New("dialer: invalid target")
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("dialer: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Unix(1, 0)) })
	err = handshake(c, hostport)
	if !stop() || err != nil {
		c.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("dialer: %w", ctxErr)
		}
		return nil, err
	}
	c.SetDeadline(time.Time{})
	return c, nil
}

func handshake(c net.Conn, hostport string) error {
	if _, err := c.Write([]byte(hostport + "\n")); err != nil {
		return fmt.Errorf("dialer: %w", err)
	}
	var line []byte
	one := make([]byte, 1)
	for len(line) <= maxRequestLine+16 {
		if _, err := c.Read(one); err != nil {
			return fmt.Errorf("dialer: %w", err)
		}
		if one[0] == '\n' {
			s := string(line)
			if s == "OK" {
				return nil
			}
			return fmt.Errorf("dialer: %s", s)
		}
		line = append(line, one[0])
	}
	return errors.New("dialer: response too long")
}
