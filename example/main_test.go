package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bogworks/mash"
	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/testenv"
)

const (
	program = "alice.home.archive"
	sender  = "alice.home.design"
)

// TestMain is the example itself when the tests start this binary with asExample set.
func TestMain(m *testing.M) {
	if os.Getenv(asExample) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

const asExample = "TEST_AS_EXAMPLE"

// mesh is a server with the two endpoints; other is open as the sender.
type mesh struct {
	archive mash.Options
	other   *mash.Endpoint
}

func newMesh(t *testing.T) mesh {
	t.Helper()
	env := testenv.Start(t)
	adm, err := admin.New(env.Conn(t, env.AdminCreds), "alice", env.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := adm.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	add := func(address string) mash.Options {
		a, err := sap.ParseAddress(address)
		if err != nil {
			t.Fatal(err)
		}
		creds, user := env.Mint(t, a)
		if _, err := adm.Provision(context.Background(), a, user, env.Account, "", admin.Meta{}); err != nil {
			t.Fatal(err)
		}
		return mash.Options{Address: address, Servers: []string{env.URL}, Credentials: creds,
			DangerouslySkipEncryption: true}
	}
	return mesh{archive: add(program), other: open(t, add(sender))}
}

func open(t *testing.T, o mash.Options) *mash.Endpoint {
	t.Helper()
	e, err := mash.Open(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func (m mesh) send(t *testing.T, text string) {
	t.Helper()
	if _, err := m.other.Send(context.Background(), program, text, mash.SendOptions{}); err != nil {
		t.Fatal(err)
	}
}

// gate stands between the example and the server. It stops at the first confirm of a mail: that does not get through
// until open is closed. While down is set, it also lets no connection live.
type gate struct {
	url      string
	at, open chan struct{} // at is closed when the confirm has come
	down     atomic.Bool
}

func newGate(t *testing.T, server string) *gate {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	g := &gate{url: "nats://" + ln.Addr().String(), at: make(chan struct{}), open: make(chan struct{})}
	var came atomic.Bool
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			srv, err := net.Dial("tcp", strings.TrimPrefix(server, "nats://"))
			if err != nil || g.down.Load() {
				_ = client.Close()
				if err == nil {
					_ = srv.Close()
				}
				continue
			}
			pass := func(to, from net.Conn, hold bool) {
				defer to.Close()
				defer from.Close()
				buf := make([]byte, 64<<10)
				var seen []byte // this read, after the end of the last one: a confirm can come in two reads
				for {
					n, err := from.Read(buf)
					seen = append(seen[max(0, len(seen)-len("+ACK")+1):], buf[:n]...)
					if hold && bytes.Contains(seen, []byte("+ACK")) && !came.Swap(true) {
						close(g.at)
						<-g.open
					}
					if err != nil || g.down.Load() {
						return
					}
					if _, err := to.Write(buf[:n]); err != nil {
						return
					}
				}
			}
			go pass(srv, client, true)
			go pass(client, srv, false)
		}
	}()
	return g
}

// wait returns when the first confirm has come.
func (g *gate) wait(t *testing.T, r *running) {
	t.Helper()
	select {
	case <-g.at:
	case <-time.After(30 * time.Second):
		t.Fatalf("no confirm within 30 seconds; the program printed:\n%s", r.printed(t))
	}
}

// eventually waits until ok, at most 30 seconds.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 30 seconds: %s", what)
		}
	}
}

// running is the example as a process of its own.
type running struct {
	cmd *exec.Cmd
	out string // the file with what it prints
}

func (r *running) printed(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(r.out)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (r *running) stop(t *testing.T) {
	t.Helper()
	if err := r.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}

func (m mesh) start(t *testing.T, folder string, env ...string) *running {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	r := &running{cmd: exec.CommandContext(ctx, self, folder), out: filepath.Join(t.TempDir(), "out")}
	r.cmd.Env = append([]string{asExample + "=1", "HOME=" + t.TempDir(), "MASH_ENDPOINT=" + program,
		"MASH_CREDS=" + m.archive.Credentials, "MASH_SERVER=" + m.archive.Servers[0],
		"MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION=1"}, env...)
	out, err := os.Create(r.out)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	r.cmd.Stdout, r.cmd.Stderr = out, out
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = r.cmd.Wait() })
	return r
}

func (r *running) end(t *testing.T, wantCode int) {
	t.Helper()
	_ = r.cmd.Wait()
	if code := r.cmd.ProcessState.ExitCode(); code != wantCode {
		t.Fatalf("exit code %d, want %d:\n%s", code, wantCode, r.printed(t))
	}
}

// inMailbox is the text of the mail that a next program would get.
func (m mesh) inMailbox(t *testing.T) (texts []string) {
	t.Helper()
	e := open(t, m.archive)
	if err := e.Hold(context.Background()); err != nil {
		t.Fatal(err)
	}
	mails, err := e.Fetch(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range mails {
		texts = append(texts, m.Text)
	}
	return texts
}

func savedTexts(t *testing.T, folder string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(folder, "*"))
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v, want 0600", f, info.Mode())
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var m mash.Mail
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if m.From != sender || m.Trust != mash.TrustVerified {
			t.Errorf("%s: from %q, trust %q", f, m.From, m.Trust)
		}
		texts = append(texts, m.Text)
	}
	return strings.Join(texts, ",")
}

func TestExampleSavesConfirmsAndAnswers(t *testing.T) {
	m, base := newMesh(t), t.TempDir()
	folder := filepath.Join(base, "a", "saved")
	for _, dir := range []string{folder, filepath.Join(base, "a", "b"), filepath.Join(base, "saved")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join("a", "b"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	m.send(t, "sent before it runs")
	r := m.start(t, base+"/link/../saved") // this is folder, not base/saved
	// Asked again until it is right: until the program takes prompts, Ask fails.
	answers := func(want string) {
		t.Helper()
		eventually(t, want, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			answer, err := m.other.Ask(ctx, program, "how many?")
			return err == nil && answer == want
		})
	}
	answers("1 saved")
	other := filepath.Join(folder, "notes.txt") // not a mail, so not counted
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.send(t, "sent while it runs")
	answers("2 saved")
	r.stop(t)
	r.end(t, 0)
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}

	if got, want := savedTexts(t, folder), "sent before it runs,sent while it runs"; got != want {
		t.Errorf("saved %q, want %q", got, want)
	}
	if left := m.inMailbox(t); len(left) != 0 {
		t.Errorf("not confirmed: %q", left)
	}
}

// A mail that cannot be saved is not confirmed: it is saved by the next run.
func TestExampleConfirmsOnlyWhatIsSaved(t *testing.T) {
	m := newMesh(t)
	m.send(t, "keep me")
	r := m.start(t, filepath.Join(t.TempDir(), "missing"))
	r.end(t, 1)
	if out := r.printed(t); !strings.Contains(out, "missing/.saving-") {
		t.Errorf("it did not end at saving the mail:\n%s", out)
	}
	if left := m.inMailbox(t); len(left) != 1 || left[0] != "keep me" {
		t.Errorf("in the mailbox: %q\n%s", left, r.printed(t))
	}
}

// A stop that comes while a mail is being confirmed does not lose the confirm.
func TestExampleStoppedDuringConfirm(t *testing.T) {
	m, folder := newMesh(t), t.TempDir()
	g := newGate(t, m.archive.Servers[0])
	m.send(t, "keep me once")
	r := m.start(t, folder, "MASH_SERVER="+g.url)
	g.wait(t, r)
	r.stop(t)
	time.Sleep(500 * time.Millisecond) // a program that gives the confirm up has done so by then
	close(g.open)
	r.end(t, 0)
	// The mailbox cannot show it: the gate passes the confirm on also after the program gave it up.
	if out := r.printed(t); !strings.Contains(out, "saved mail 1 from "+sender) {
		t.Errorf("the program did not see its confirm through:\n%s", out)
	}
	if got := savedTexts(t, folder); got != "keep me once" {
		t.Errorf("saved %q", got)
	}
	if left := m.inMailbox(t); len(left) != 0 {
		t.Errorf("not confirmed: %q", left)
	}
}

// A server that is away for longer than a call waits does not end the program.
func TestExampleGoesOnAfterTheServerWasAway(t *testing.T) {
	m, folder := newMesh(t), t.TempDir()
	g := newGate(t, m.archive.Servers[0])
	m.send(t, "before")
	r := m.start(t, folder, "MASH_SERVER="+g.url, "MASH_CALL_TIMEOUT=1s")
	g.wait(t, r)
	g.down.Store(true)
	close(g.open)
	eventually(t, "it tries again", func() bool { return strings.Contains(r.printed(t), "trying again") })
	g.down.Store(false)
	m.send(t, "after")
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("it printed:\n%s", r.printed(t))
		}
	})
	eventually(t, "both are confirmed", func() bool { return strings.Count(r.printed(t), "saved mail") == 2 })
	r.stop(t)
	r.end(t, 0)
	if got := savedTexts(t, folder); got != "before,after" {
		t.Errorf("saved %q", got)
	}
	if left := m.inMailbox(t); len(left) != 0 {
		t.Errorf("not confirmed: %q", left)
	}
}
