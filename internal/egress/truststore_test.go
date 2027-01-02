package egress

import (
	"bytes"
	"encoding/pem"
	"testing"

	"software.sslmate.com/src/go-pkcs12"
)

func TestJavaTrustStoreHoldsEveryCertificate(t *testing.T) {
	one := newCA(t, "one").certPEM
	two, key := newCA(t, "two").certPEM, []byte("# noise")
	store, err := JavaTrustStore(bytes.Join([][]byte{one, key, two}, []byte("\n")))
	if err != nil {
		t.Fatal(err)
	}
	certs, err := pkcs12.DecodeTrustStore(store, "")
	if err != nil || len(certs) != 2 {
		t.Fatalf("decoded %d certificates, %v", len(certs), err)
	}
	for i, want := range [][]byte{one, two} {
		if b, _ := pem.Decode(want); !bytes.Equal(certs[i].Raw, b.Bytes) {
			t.Errorf("certificate %d differs", i)
		}
	}
	if _, err := JavaTrustStore([]byte("nothing")); err == nil {
		t.Error("an empty bundle made a trust store")
	}
}
