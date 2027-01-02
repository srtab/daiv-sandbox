package egress

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"

	"software.sslmate.com/src/go-pkcs12"
)

// JavaTrustStore packs the PEM certificates into a trust store that Java 8 and later open without a password.
func JavaTrustStore(bundle []byte) ([]byte, error) {
	var entries []pkcs12.TrustStoreEntry
	for {
		var block *pem.Block
		if block, bundle = pem.Decode(bundle); block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		// Go refuses a few old roots that public bundles still carry.
		if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
			entries = append(entries, pkcs12.TrustStoreEntry{Cert: cert, FriendlyName: fmt.Sprintf("ca-%d", len(entries))})
		}
	}
	if len(entries) == 0 {
		return nil, errors.New("egress: the CA bundle holds no certificate")
	}
	return pkcs12.Passwordless.EncodeTrustStoreEntries(entries, "")
}
