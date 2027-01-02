package dialer

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func filterOf(t *testing.T, internal, allow string) Filter {
	t.Helper()
	var f Filter
	var err error
	if f.Internal, err = ParsePrefixes(internal); err != nil {
		t.Fatal(err)
	}
	if f.Allow, err = ParsePrefixes(allow); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFilterCheck(t *testing.T) {
	const always, namedOnly, never = "always", "named only", "never"
	f := filterOf(t, "203.0.113.7,2001:db8:1::/64", "10.9.0.0/16,169.254.7.7")
	for ip, want := range map[string]string{
		"93.184.215.14":          always,
		"203.0.113.8":            always,
		"2606:4700::1111":        always,
		"2001:db8:2::1":          always,
		"::ffff:93.184.215.14":   always,
		"64:ff9b::5db8:d70e":     always,
		"10.9.1.1":               always,
		"169.254.7.7":            always,
		"64:ff9b::a09:101":       always,
		"10.0.0.5":               namedOnly,
		"100.64.0.1":             namedOnly,
		"172.17.0.1":             namedOnly,
		"192.168.1.1":            namedOnly,
		"198.18.0.1":             namedOnly,
		"240.0.0.1":              namedOnly,
		"fd12:3456::1":           namedOnly,
		"::ffff:10.0.0.5":        namedOnly,
		"64:ff9b::a00:5":         namedOnly,
		"203.0.113.7":            namedOnly,
		"::ffff:203.0.113.7":     namedOnly,
		"2001:db8:1::abcd":       namedOnly,
		"0.0.0.0":                never,
		"127.0.0.1":              never,
		"169.254.169.254":        never,
		"192.0.0.192":            never,
		"224.0.0.1":              never,
		"255.255.255.255":        never,
		"168.63.129.16":          never,
		"100.100.100.200":        never,
		"::":                     never,
		"::1":                    never,
		"::a9fe:a9fe":            never,
		"::ffff:169.254.169.254": never,
		"64:ff9b::a9fe:a9fe":     never,
		"64:ff9b:1::1":           never,
		"fe80::1%eth0":           never,
		"ff02::1":                never,
		"fd00:ec2::254":          never,
		"fd20:ce::254":           never,
		"2002:a9fe:a9fe::1":      never,
		"2001:0:1::1":            never,
	} {
		addr := netip.MustParseAddr(ip)
		if err := f.check("site.example", false, addr); (err == nil) != (want == always) {
			t.Errorf("%s without a rule naming the host: %v, want reachable %s", ip, err, want)
		}
		if err := f.check("site.example", true, addr); (err == nil) != (want != never) {
			t.Errorf("%s for a rule naming the host: %v, want reachable %s", ip, err, want)
		}
		if err := f.check(ip, false, addr); (err == nil) != (want == always) {
			t.Errorf("%s as an unnamed literal: %v, want reachable %s", ip, err, want)
		}
		if err := f.check(ip, true, addr); err != nil {
			t.Errorf("%s for a rule naming the address: %v", ip, err)
		}
	}
}

// resolverTo answers every A query with ip from memory, so no test reaches a DNS server.
func resolverTo(ip string) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var size [2]byte
			for {
				if _, err := io.ReadFull(server, size[:]); err != nil {
					return
				}
				query := make([]byte, binary.BigEndian.Uint16(size[:]))
				if _, err := io.ReadFull(server, query); err != nil {
					return
				}
				question := 12
				for query[question] != 0 {
					question += int(query[question]) + 1
				}
				question += 5
				resp := slices.Concat(query[:2], []byte{0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, query[12:question])
				if binary.BigEndian.Uint16(query[question-4:]) == 1 {
					resp[7] = 1
					resp = append(resp, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
					resp = append(resp, netip.MustParseAddr(ip).AsSlice()...)
				}
				binary.BigEndian.PutUint16(size[:], uint16(len(resp)))
				if _, err := server.Write(append(size[:], resp...)); err != nil {
					return
				}
			}
		}()
		return client, nil
	}}
}

func TestDialerChecksTheResolvedAddress(t *testing.T) {
	errStubbed := errors.New("connect stubbed")
	for _, tc := range []struct {
		name, resolved string
		named, connect bool
	}{
		{"private address, host named", "10.0.0.5", true, true},
		{"private address, host not named", "10.0.0.5", false, false},
		{"host's own public address, host not named", "203.0.113.7", false, false},
		{"metadata address, host named", "169.254.169.254", true, false},
		{"metadata address, host not named", "169.254.169.254", false, false},
		{"public address, host not named", "93.184.215.14", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const target = "git.internal.example:443"
			d := filterOf(t, "203.0.113.7", "").dialer(target, tc.named, 5*time.Second)
			d.Resolver = resolverTo(tc.resolved)
			check, connects := d.Control, []string{}
			d.Control = func(network, address string, c syscall.RawConn) error {
				if err := check(network, address, c); err != nil {
					return err
				}
				connects = append(connects, address)
				return errStubbed
			}
			_, err := d.Dial("tcp", target)
			if tc.connect {
				if !errors.Is(err, errStubbed) || !slices.Equal(connects, []string{tc.resolved + ":443"}) {
					t.Fatalf("connects %v, err %v; want one to %s", connects, err, tc.resolved)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "refused: "+tc.resolved) || len(connects) != 0 {
				t.Fatalf("connects %v, err %v; want %s refused before the connect", connects, err, tc.resolved)
			}
		})
	}
}

func TestLinkCarriesTheMark(t *testing.T) {
	cl, upstream := linkClient(t), echoServer(t)
	if _, err := cl.Dial(context.Background(), upstream, false); err == nil || !strings.Contains(err.Error(), "refused: 127.0.0.1") {
		t.Fatalf("unnamed dial to loopback: %v, want it refused", err)
	}
	echoVia(t, cl, upstream)
	if _, err := cl.Dial(context.Background(), namedPrefix+upstream, false); err == nil || !strings.Contains(err.Error(), "invalid target") {
		t.Fatalf("a target spelling the mark: %v, want it rejected", err)
	}
}

func TestParsePrefixes(t *testing.T) {
	got, err := ParsePrefixes(" 10.1.2.3/16, 192.0.2.7 ,,2001:db8::1/64,2001:db8::1")
	want := []netip.Prefix{
		netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("192.0.2.7/32"),
		netip.MustParsePrefix("2001:db8::/64"), netip.MustParsePrefix("2001:db8::1/128"),
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
	for _, bad := range []string{"10.0.0.0/33", "intranet", "10.0.0.0/8 192.168.0.0/16", "::ffff:10.0.0.0/104", "fe80::1%eth0"} {
		if got, err := ParsePrefixes(bad); err == nil {
			t.Errorf("%q = %v, want an error", bad, got)
		}
	}
}

func TestHostNetworksHoldsLoopback(t *testing.T) {
	nets, err := HostNetworks()
	if err != nil || !slices.Contains(nets, netip.MustParsePrefix("127.0.0.1/32")) {
		t.Fatalf("got %v, %v; want 127.0.0.1/32 among them", nets, err)
	}
}
