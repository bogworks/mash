package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// openConn is what these tests ask of the endpoint serve opened.
type openConn interface {
	ClientState() (up bool, reconnects uint64)
	Close()
}

// serveConn opens endpoint "a" as serve does (openEndpoint), through a relay that counts the connections made, with
// what the process writes to standard error in a file.
func serveConn(t *testing.T) (w *world, p *errProxy, ep openConn, cfg config.Config, stderr func() string) {
	t.Helper()
	w = newWorld(t, "a")
	p = startErrProxy(t, w.e.URL)
	env := envFrom(strictEnv(w, "a", map[string]string{"MASH_SERVER": "nats://" + p.l.Addr().String()}))
	cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = file
	t.Cleanup(func() { os.Stderr = was; _ = file.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	opened, err := openEndpoint(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ep = opened
	t.Cleanup(ep.Close)
	return w, p, ep, cfg, func() string {
		raw, err := os.ReadFile(file.Name())
		if err != nil {
			t.Error(err)
		}
		return string(raw)
	}
}

// rewriteCreds replaces the creds file with a JWT issued at iat for the key of seed (nil: the file's own key).
func rewriteCreds(t *testing.T, w *world, path string, iat int64, seed []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := jwt.ParseDecoratedUserNKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	if seed == nil {
		if seed, err = old.Seed(); err != nil {
			t.Fatal(err)
		}
	}
	tok := w.e.Reissue(t, path, tAddr("a").Flat(), iat)
	kp, err := nkeys.FromSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	if pub, err := kp.PublicKey(); err != nil {
		t.Fatal(err)
	} else if oldPub, _ := old.PublicKey(); pub != oldPub {
		uc, err := jwt.DecodeUserClaims(tok)
		if err != nil {
			t.Fatal(err)
		}
		uc.Subject = pub
		if tok, err = uc.Encode(w.e.SigningKey(t)); err != nil {
			t.Fatal(err)
		}
		tok = w.e.SetIssuedAt(t, tok, iat)
	}
	out, err := jwt.FormatUserConfig(tok, seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".new", out, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func userOfCreds(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	kp, err := jwt.ParseDecoratedUserNKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// #3240: the server refusing the same sign-in twice does not end serve's connection. It goes on trying, says so once,
// and says once that it is over.
func TestServeConnectionKeepsTryingWhileTheSignInIsRefused(t *testing.T) {
	w, p, ep, cfg, stderr := serveConn(t)
	before := p.dials()
	at := time.Now()
	w.e.RevokeAt(t, userOfCreds(t, cfg.Creds), at)
	// A fourth sign-in after the revocation, so three were refused: without the option the client closes at the second
	// or third.
	for deadline := time.Now().Add(testWait); p.dials()-before < 4; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d sign-ins after the revocation, then no further try; stderr:\n%s", p.dials()-before, stderr())
		}
	}
	rewriteCreds(t, w, cfg.Creds, at.Unix()+1, nil)
	for deadline := time.Now().Add(testWait); ; time.Sleep(50 * time.Millisecond) {
		if up, _ := ep.ClientState(); up && strings.Contains(stderr(), "accepts the sign-in again") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never connected again; stderr:\n%s", stderr())
		}
	}
	var refusals, over int
	for _, line := range strings.Split(stderr(), "\n") {
		switch {
		case strings.Contains(line, "authorization violation") || strings.Contains(line, "authentication revoked"):
			refusals++
		case strings.Contains(line, "accepts the sign-in again"):
			over++
		}
	}
	if refusals != 1 || over != 1 {
		t.Errorf("%d refusal lines and %d closing lines, want 1 and 1; stderr:\n%s", refusals, over, stderr())
	}
	// Closing the endpoint ourselves is not reported as a connection lost.
	ep.Close()
	time.Sleep(500 * time.Millisecond) // the client's callbacks run after Close returns
	if strings.Contains(stderr(), "the connection is closed") {
		t.Errorf("our own close is reported:\n%s", stderr())
	}
}

// #3240: serve signs its mail with the key it read at start. Once the creds file holds another key, a send from the
// session would be refused by its recipient, so the send tool fails and status says not ready. A renewed JWT for the
// same key changes nothing.
func TestServeRefusesToSendOnceItsKeyIsReplaced(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "a", "b")
	creds := w.env["a"]["MASH_CREDS"]
	s := startServe(t, strictEnv(w, "a", nil))
	s.initialize(t)
	id := 10
	call := func(tool, args string) (bool, string) {
		id++
		r := s.call(t, id, tool, args)
		return r["isError"] == true, resultText(r)
	}
	send := `{"address":"` + tTo("b") + `","message":"hello"}`
	works := func(when string) {
		t.Helper()
		deadline := time.Now().Add(testWait)
		for {
			failed, txt := call("send", send)
			sfailed, status := call("status", `{}`)
			if !failed && !sfailed && strings.Contains(status, "ready, online") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: send %q, status %q", when, txt, status)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	works("at start")

	// A renewal: the same key, a new JWT, and the one signed in with is cancelled.
	old := userOfCreds(t, creds)
	at := time.Now()
	rewriteCreds(t, w, creds, at.Unix()+1, nil)
	w.e.RevokeAt(t, old, at)
	works("after a renewal")

	// A reissue: another key, recorded in the directory, and the old one cancelled.
	ukp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := ukp.Seed()
	if err != nil {
		t.Fatal(err)
	}
	user, err := ukp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	adm, err := admin.New(w.e.Conn(t, w.e.AdminCreds), w.e.Owner, w.e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	rewriteCreds(t, w, creds, time.Now().Unix(), seed)
	if _, err := adm.SetUser(context.Background(), tAddr("a"), w.e.Account, old, user); err != nil {
		t.Fatal(err)
	}
	w.e.Revoke(t, old)

	const want = "this endpoint has new credentials; restart this session to send"
	// A send while the connection is still coming back may time out, so it is tried until it has an answer.
	for deadline := time.Now().Add(testWait); ; time.Sleep(200 * time.Millisecond) {
		failed, txt := call("send", send)
		if failed && strings.Contains(txt, want) {
			break
		}
		if !failed || time.Now().After(deadline) {
			t.Errorf("send after the reissue: error=%v %q", failed, txt)
			break
		}
	}
	// The connection may still be coming back with the new key; the reason stands either way once the checks pass.
	deadline := time.Now().Add(testWait)
	for {
		failed, status := call("status", `{}`)
		if failed && strings.Contains(status, "not ready: "+want) {
			// doctor does not name the replaced key, so status does not send anybody there
			if strings.Contains(status, "hint:") {
				t.Errorf("status has a hint: %q", status)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status after the reissue: error=%v %q", failed, status)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
