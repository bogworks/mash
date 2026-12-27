package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/mash"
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

// running is the example as a process of its own.
type running struct {
	cmd *exec.Cmd
	out bytes.Buffer // to read after end
}

func (m mesh) start(t *testing.T, folder string) *running {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	r := &running{cmd: exec.CommandContext(ctx, self, folder)}
	r.cmd.Env = []string{asExample + "=1", "HOME=" + t.TempDir(), "MASH_ENDPOINT=" + program,
		"MASH_CREDS=" + m.archive.Credentials, "MASH_SERVER=" + m.archive.Servers[0],
		"MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION=1"}
	r.cmd.Stdout, r.cmd.Stderr = &r.out, &r.out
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
		t.Fatalf("exit code %d, want %d:\n%s", code, wantCode, &r.out)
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
	m, folder := newMesh(t), t.TempDir()
	m.send(t, "sent before it runs")
	r := m.start(t, folder)
	m.send(t, "sent while it runs")

	// Asked again until both are saved: until the program takes prompts, Ask fails.
	const want = "2 saved"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		answer, err := m.other.Ask(ctx, program, "how many?")
		if err == nil && answer == want {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("answer %q, want %q: %v", answer, want, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := r.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	r.end(t, 0)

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
	if left := m.inMailbox(t); len(left) != 1 || left[0] != "keep me" {
		t.Errorf("in the mailbox: %q\n%s", left, &r.out)
	}
}
