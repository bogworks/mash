package rig

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"time"
)

// The validity of the run's certificates: from a little before now, for a container whose clock is behind.
const (
	certBackdate = time.Hour
	certValidity = 24 * time.Hour
)

// certs is the certificate authority of one run and its one server certificate. The authority's key is dropped as soon
// as the server certificate is signed; the server's key goes to the server container only.
type certs struct {
	CA, Cert, Key []byte // PEM
}

func newCerts(serverIP string, now time.Time) (certs, error) {
	var out certs
	ip := net.ParseIP(serverIP)
	if ip == nil {
		return out, fmt.Errorf("the server's address %q is not an IP address", serverIP)
	}
	template := func(cn string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		sn, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
		if err != nil {
			return nil, nil, err
		}
		return &x509.Certificate{SerialNumber: sn, Subject: pkix.Name{CommonName: cn},
			NotBefore: now.Add(-certBackdate), NotAfter: now.Add(certValidity)}, key, nil
	}
	ca, caKey, err := template("mash scale test CA")
	if err != nil {
		return out, err
	}
	ca.IsCA, ca.BasicConstraintsValid, ca.MaxPathLenZero = true, true, true
	ca.KeyUsage = x509.KeyUsageCertSign
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return out, err
	}
	leaf, key, err := template("mash scale test server")
	if err != nil {
		return out, err
	}
	leaf.KeyUsage = x509.KeyUsageDigitalSignature
	leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	leaf.IPAddresses = []net.IP{ip, net.IPv4(127, 0, 0, 1)}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return out, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return out, err
	}
	block := func(t string, b []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: t, Bytes: b}) }
	out = certs{CA: block("CERTIFICATE", caDER), Cert: block("CERTIFICATE", leafDER), Key: block("PRIVATE KEY", keyDER)}
	return out, nil
}
