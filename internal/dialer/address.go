package dialer

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"
)

var (
	// The single addresses are cloud metadata services outside link-local: Azure, Alibaba, AWS, Google Cloud, Scaleway.
	reservedNets = mustPrefixes("0.0.0.0/8,127.0.0.0/8,169.254.0.0/16,192.0.0.0/24,224.0.0.0/4,255.255.255.255/32," +
		"168.63.129.16/32,100.100.100.200/32,fd00:ec2::/32,fd20:ce::254/128,fd00:42::42/128,2001::/32,2002::/16")
	privateNets = mustPrefixes("10.0.0.0/8,100.64.0.0/10,172.16.0.0/12,192.168.0.0/16,198.18.0.0/15,240.0.0.0/4,fc00::/7")
	unicastIPv6 = mustPrefixes("2000::/3,fc00::/7")
	nat64       = netip.MustParsePrefix("64:ff9b::/96")
)

type Filter struct {
	Internal []netip.Prefix // treated as private: the host's own addresses and the operator's ranges
	Allow    []netip.Prefix // reachable under any policy
}

func (f Filter) Flags() []string {
	return []string{"-internal=" + joinPrefixes(f.Internal), "-allow=" + joinPrefixes(f.Allow)}
}

func joinPrefixes(ps []netip.Prefix) string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.String()
	}
	return strings.Join(out, ",")
}

func ParsePrefixes(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if a, aerr := netip.ParseAddr(part); aerr == nil && a.Zone() == "" {
			p, err = netip.PrefixFrom(a, a.BitLen()), nil
		}
		if err != nil || p.Addr().Is4In6() {
			return nil, fmt.Errorf("%q is not a CIDR range", part)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func mustPrefixes(s string) []netip.Prefix {
	ps, err := ParsePrefixes(s)
	if err != nil {
		panic(err)
	}
	return ps
}

func contains(ps []netip.Prefix, ip netip.Addr) bool {
	return slices.ContainsFunc(ps, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// check decides on ip, the address host resolved to; named means a policy rule names host itself.
func (f Filter) check(host string, named bool, ip netip.Addr) error {
	ip = ip.Unmap().WithZone("")
	if nat64.Contains(ip) {
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte(b[12:]))
	}
	if contains(f.Allow, ip) {
		return nil
	}
	if _, err := netip.ParseAddr(host); named && err == nil {
		return nil
	}
	if contains(reservedNets, ip) || ip.Is6() && !contains(unicastIPv6, ip) {
		return fmt.Errorf("refused: %s is a loopback, link-local, metadata or reserved address", ip)
	}
	if !named && (contains(privateNets, ip) || contains(f.Internal, ip)) {
		return fmt.Errorf("refused: %s is a private or host address and no rule names the host exactly; "+
			"DAIV_SANDBOX_EGRESS_ALLOW_PRIVATE_CIDRS can allow its range", ip)
	}
	return nil
}

// dialer checks each address as it is connected to, so a name that resolves differently a second time gains nothing.
func (f Filter) dialer(target string, named bool, timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(target)
		if err != nil {
			return err
		}
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		return f.check(host, named, ap.Addr())
	}}
}

// HostNetworks lists the machine's own addresses, an IPv6 one as its /64 because privacy extensions rotate the rest.
func HostNetworks() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil {
			return nil, err
		}
		bits := 32
		if p.Addr().Is6() {
			bits = 64
		}
		if p, err = p.Addr().Prefix(bits); err != nil {
			return nil, err
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}
