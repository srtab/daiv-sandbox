package egress

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	maxCachedLeaves = 1024
	leafLifetime    = 24 * time.Hour
	leafRenewBefore = time.Hour
)

type leafCache struct {
	ca    *x509.Certificate
	caKey crypto.Signer
	key   *ecdsa.PrivateKey

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
}

func newLeafCache(caCertPEM, caKeyPEM []byte) (*leafCache, error) {
	pair, err := tls.X509KeyPair(caCertPEM, caKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("egress: CA: %w", err)
	}
	ca, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("egress: CA: %w", err)
	}
	if !ca.IsCA {
		return nil, errors.New("egress: CA certificate is not a CA")
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, errors.New("egress: CA key cannot sign")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return &leafCache{ca: ca, caKey: signer, key: key, leaves: map[string]*tls.Certificate{}}, nil
}

func (c *leafCache) get(name string) (*tls.Certificate, error) {
	name = strings.ToLower(name)
	now := time.Now()
	c.mu.Lock()
	leaf, ok := c.leaves[name]
	c.mu.Unlock()
	if ok && now.Add(leafRenewBefore).Before(leaf.Leaf.NotAfter) {
		return leaf, nil
	}
	leaf, err := c.mint(name, now)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.leaves[name]; !ok && len(c.leaves) >= maxCachedLeaves {
		for k := range c.leaves {
			delete(c.leaves, k)
			break
		}
	}
	c.leaves[name] = leaf
	return leaf, nil
}

func (c *leafCache) mint(name string, now time.Time) (*tls.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	notAfter := now.Add(leafLifetime)
	if c.ca.NotAfter.Before(notAfter) {
		notAfter = c.ca.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if ip, err := netip.ParseAddr(name); err == nil {
		tmpl.IPAddresses = []net.IP{ip.AsSlice()}
	} else {
		tmpl.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.ca, &c.key.PublicKey, c.caKey)
	if err != nil {
		return nil, fmt.Errorf("egress: mint leaf for %q: %w", name, err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: c.key, Leaf: parsed}, nil
}

// serverTLS presents a leaf for the client's SNI, or for the CONNECT host when the SNI is
// absent or not a plain hostname (ruling R4: IP targets get an IP SAN).
func (c *leafCache) serverTLS(connectHost string) *tls.Config {
	return &tls.Config{
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := hello.ServerName
			if !validHost(name) {
				name = connectHost
			}
			return c.get(name)
		},
	}
}
