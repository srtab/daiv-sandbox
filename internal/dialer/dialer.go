package dialer

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/srtab/daiv-sandbox/internal/obs"
)

const (
	maxRequestLine = 512
	requestTimeout = 10 * time.Second
	maxErrMessage  = 400
)

var (
	upstreamBufs = bufPool(256 << 10)
	linkBufs     = bufPool(32 << 10)
)

type closeWriter interface{ CloseWrite() error }

func bufPool(size int) *sync.Pool {
	return &sync.Pool{New: func() any {
		b := make([]byte, size) //nolint:gocritic // a constant at both callers
		return &b
	}}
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
	obs.Go("dialer upstream pipe", func() { pipe(&wg, up, c, linkBufs) })
	obs.Go("dialer client pipe", func() { pipe(&wg, c, up, upstreamBufs) })
	wg.Wait()
}

func pipe(wg *sync.WaitGroup, dst, src net.Conn, bufs *sync.Pool) {
	defer wg.Done()
	for {
		awaitData(src)
		buf := bufs.Get().(*[]byte)
		n, err := src.Read(*buf)
		var werr error
		if n > 0 {
			_, werr = dst.Write((*buf)[:n])
		}
		bufs.Put(buf)
		if werr != nil {
			src.Close()
			return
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

// awaitData waits until c has bytes or an error to read, so an idle connection holds no buffer from the pool;
// a zero-length Read returns at once in Go, hence the peek.
func awaitData(c net.Conn) {
	sc, ok := c.(syscall.Conn)
	if !ok {
		return
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return
	}
	var b [1]byte
	_ = rc.Read(func(fd uintptr) bool {
		_, _, err := syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		return err != syscall.EAGAIN
	})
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
