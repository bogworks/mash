package testenv

import (
	"bytes"
	"net"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
)

// The client library writes only header blocks of the usual form. RawHeader lets a test write any lines: they stand in
// the value of a header with other bytes for the line ends, and a RawHeaderConn sends the real ones.

// RawHeader is s for the value of a header a RawHeaderConn sends.
func RawHeader(s string) string { return strings.NewReplacer("\r", "\x01", "\n", "\x02").Replace(s) }

type rawHeaderConn struct{ net.Conn }

func (c rawHeaderConn) Write(b []byte) (int, error) {
	return c.Conn.Write(bytes.ReplaceAll(bytes.ReplaceAll(b, []byte{1}, []byte("\r")), []byte{2}, []byte("\n")))
}

type rawHeaderDialer struct{}

func (rawHeaderDialer) Dial(network, addr string) (net.Conn, error) {
	c, err := net.Dial(network, addr)
	if err != nil {
		return nil, err
	}
	return rawHeaderConn{c}, nil
}

// RawHeaderConn is ConnAs for a test that stores such a header.
func (e *Env) RawHeaderConn(t *testing.T, creds, name string) *nats.Conn {
	t.Helper()
	a, err := sap.AddressFromFlat(name)
	if err != nil {
		t.Fatal(err)
	}
	nc, err := nats.Connect(e.URL, append(natsauth.TLSOptions(e.CAFile, e.ClientCert, e.ClientKey), natsauth.UserCredentials(creds),
		nats.CustomInboxPrefix(a.InboxPrefix()), nats.Timeout(connectTimeout), nats.SetCustomDialer(rawHeaderDialer{}))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}
