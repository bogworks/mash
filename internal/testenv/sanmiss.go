package testenv

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"
)

// SANMissServer starts a server that answers like NATS and offers TLS with a certificate that lists only dns (no IP
// address; no name at all when dns is empty), signed by a CA it makes. It returns the address a client dials,
// tls://127.0.0.1:PORT (a name the certificate does not cover), and the PEM file of the CA, so the CA is trusted
// and the one thing wrong is the name. It stops with the test.
func SANMissServer(t *testing.T, dns ...string) (url, caFile string) {
	t.Helper()
	p, err := newPKI()
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "mash test leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSNames: dns}
	der, err := x509.CreateCertificate(rand.Reader, tpl, p.cert, &key.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	caFile, err = writePEM(t.TempDir(), "ca.pem", p.pem)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	conf := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				fmt.Fprint(c, `INFO {"server_id":"x","version":"2.10.0","proto":1,"max_payload":1048576,"tls_required":true}`+"\r\n")
				tc := tls.Server(c, conf)
				_ = tc.Handshake() // the client refuses the certificate: the handshake fails, which is the test
				tc.Close()
			}()
		}
	}()
	return "tls://" + ln.Addr().String(), caFile
}
