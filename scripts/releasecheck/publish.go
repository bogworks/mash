package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// release-check publish: the whole path as one resumable command (docs/decisions/0001). It reads the world, resumes at
// the state it finds, and re-checks every step's precondition, so a rerun is judged exactly as a fresh run.

const (
	defaultWait  = 45 * time.Minute
	pollInterval = 15 * time.Second
)

// Release states, as found through gh.
const (
	relNone      = "none"
	relDraft     = "draft"
	relPublished = "published"
)

// world holds every effect of publish, so the state machine is tested against a fake.
type world interface {
	// RemoteTag looks the tag up in the release repository: whether it exists and the commit it leads to.
	RemoteTag(tag string) (exists bool, commit string, err error)
	// Release is the state of the GitHub release of the tag: relNone, relDraft or relPublished.
	Release(tag string) (string, error)
	// WorkflowFailed reports whether release.yml's latest run for the tag ended without success.
	WorkflowFailed(tag string) (bool, error)
	// MacOSGate refuses unless `test (macos)` has succeeded on the tag's latest tag-push run of release.yml and that run
	// is on the candidate commit (ADR 0245); a run from another commit the tag once pointed to does not count. A refusal
	// is exit 3; not being able to read the run is a failure (exit 4). With notRunOK (--macos-not-run) it also passes when
	// the job never started on a runner in any attempt of the run, and returns that run's address (ADR 0323); the address
	// is empty when the job succeeded.
	MacOSGate(tag, commit string, notRunOK bool) (string, error)
	// PreTag runs the pre-tag gate (check).
	PreTag() error
	// CreateTag makes the signed tag at x and pushes it; it verifies the remote tag leads to x.
	CreateTag(tag, x string) error
	// Assets runs the --assets gate (checkAssets), which is read-only.
	Assets() error
	// Order re-runs the ordering checks of the pre-tag gate (the version is strictly above the latest published
	// release; every earlier release is published or recorded as skipped), without the rest of the gate.
	Order(x string) error
	// Keyless is the cutover version recorded at x and whether tag is at or above it: such a tag is pushed by the
	// minting service, never made here.
	Keyless(tag, x string) (cutover string, keyless bool, err error)
	// Publish turns the draft into a published release. It reads test (macos) once more, last, and returns what that
	// reading says, as MacOSGate does, also when a check after the release edit fails.
	Publish(tag string) (string, error)
	// VerifyNotLatest reads the release list back: the published tag must be listed and not marked latest.
	VerifyNotLatest(tag string) error
	// VerifyLatest reads the release list back: the published tag must be the one marked latest.
	VerifyLatest(tag string) error
	// VerifyLatestDownloads resolves every latest-download address of the release and holds each file to the same
	// asset of the tagged release by digest, and the attested source commit (REQ-034, AT-13). Only the latest path runs it.
	VerifyLatestDownloads(tag string) error
	Now() time.Time
	Sleep(d time.Duration)
}

// publish runs release-check publish for real.
func publish(ctx context.Context, o Options) error {
	if err := o.defaults(); err != nil {
		return err
	}
	x, err := git(o.Repo, "rev-parse", "--verify", o.X+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolving %s: %w", o.X, err)
	}
	if o.Wait <= 0 {
		o.Wait = defaultWait
	}
	return runPublish(o, realWorld{ctx: ctx, o: o, gate: &gateRecord{}}, x)
}

// failed marks an error as the command itself failing (exit 4, resumable) rather than a refusal (exit 3).
func failed(err error) error {
	if err == nil {
		return nil
	}
	var g gateError
	if errors.As(err, &g) {
		return err
	}
	return gateError{err}
}

// stepErr keeps a gate's own classification (a refusal is 3, could not decide is 4) and makes anything else a failure.
func stepErr(err error) error {
	if err == nil {
		return nil
	}
	var oe opError
	if errors.As(err, &oe) {
		return failed(err)
	}
	return err
}

// runPublish is the state machine. x is the resolved candidate commit.
func runPublish(o Options, w world, x string) error {
	out := o.Out
	if out == nil {
		out = io.Discard
	}
	say := func(format string, a ...any) { fmt.Fprintf(out, "publish: "+format+"\n", a...) }
	tag := "v" + o.Version
	wait := o.Wait
	if wait <= 0 {
		wait = defaultWait
	}

	gated := false // the pre-tag gate runs once per run, before the tag or before a draft is published
	exists, at, err := w.RemoteTag(tag)
	if err != nil {
		return failed(err)
	}
	if exists && at != x {
		return fmt.Errorf("refused: tag %s is at %s, not the candidate %s; nothing was changed", tag, at, x)
	}
	if !exists {
		cv, kl, err := w.Keyless(tag, x)
		if err != nil {
			return stepErr(err)
		}
		if kl {
			return fmt.Errorf("refused: %s is at or above the cutover %s: its tag is pushed by the minting service, not made here; nothing was changed", tag, cv)
		}
		say("no tag %s: running the pre-tag gate", tag)
		// A release without its tag is not a state this command made: refuse rather than guess.
		st, err := w.Release(tag)
		if err != nil {
			return failed(err)
		}
		if st != relNone {
			return fmt.Errorf("refused: %s has a %s release but no tag in the release repository; nothing was changed", tag, st)
		}
		if err := w.PreTag(); err != nil {
			return stepErr(err)
		}
		gated = true
		// The precondition is re-checked right before the tag is made: the remote may have changed during the gate.
		exists, at, err = w.RemoteTag(tag)
		if err != nil {
			return failed(err)
		}
		if exists {
			return fmt.Errorf("refused: tag %s appeared during the gate (at %s); rerun to resume from it", tag, at)
		}
		say("tagging %s at %s", tag, x)
		if err := w.CreateTag(tag, x); err != nil {
			return stepErr(err)
		}
		if exists, at, err = w.RemoteTag(tag); err != nil {
			return failed(err)
		} else if !exists || at != x {
			return fmt.Errorf("refused: the remote tag %s is %q (exists %v), not the candidate %s after pushing", tag, at, exists, x)
		}
	} else {
		say("tag %s is at the candidate", tag)
	}

	publishedNow := false // this run called w.Publish
	st, err := w.Release(tag)
	if err != nil {
		return failed(err)
	}
	if st == relNone {
		say("waiting for release.yml's draft of %s (up to %s)", tag, wait)
		if st, err = waitForDraft(w, tag, wait); err != nil {
			return err
		}
	}

	if st == relDraft {
		// A tag that was pushed by hand is not covered by the gate that precedes tagging: run it before publishing.
		// It judges this version against the others only (earlier tags, published releases), so the tag and draft
		// of this very version do not count against it.
		if !gated {
			say("draft found at an existing tag: running the pre-tag gate")
			if err := w.PreTag(); err != nil {
				return stepErr(err)
			}
		}
		say("checking test (macos) on the tag's run")
		if _, err := w.MacOSGate(tag, x, o.MacOSNotRun); err != nil {
			return stepErr(err)
		}
		say("running the --assets gate")
		if err := w.Assets(); err != nil {
			return stepErr(err)
		}
		// Re-check before the one irreversible step: the tag is still X and the release is still a draft.
		if exists, at, err = w.RemoteTag(tag); err != nil {
			return failed(err)
		} else if !exists || at != x {
			return fmt.Errorf("refused: tag %s is now %q, not the candidate %s; not publishing", tag, at, x)
		}
		if st, err = w.Release(tag); err != nil {
			return failed(err)
		}
		if st == relDraft {
			// Another version may have been published during the gates: judge the order again, right before the
			// irreversible step. Publishing across versions is not locked; this narrows the window (ADR 0001).
			if err := w.Order(x); err != nil {
				return stepErr(err)
			}
			say("publishing %s", tag)
			notRun, err := w.Publish(tag)
			if notRun != "" {
				say("the macOS tests did not run on %s: %s", tag, notRun)
			}
			if err != nil {
				return stepErr(err) // no verifying SHA256SUMS.sig is a refusal (3); gh failing is not
			}
			publishedNow = true
		}
	}

	st, err = w.Release(tag)
	if err != nil {
		return failed(err)
	}
	if st != relPublished {
		return failed(fmt.Errorf("%s is %s after publishing, not published", tag, st))
	}
	say("verifying the published release (read-only)")
	verify := w.VerifyLatest
	if o.NotLatest {
		verify = w.VerifyNotLatest
	}
	if err := verify(tag); err != nil {
		// The release is already published: a failed check is not a refusal, so it is exit 4.
		// A re-verify cannot tell the newest release from an older one, so it names both fixes.
		hint := fmt.Sprintf("gh release edit %s --latest", tag)
		if o.NotLatest {
			hint = fmt.Sprintf("gh release edit %s --latest=false", tag)
		} else if !publishedNow {
			hint = fmt.Sprintf("if this is the newest release: gh release edit %s --latest; if it is older: rerun with --not-latest", tag)
		}
		return stepErr(op(fmt.Errorf("%s is published; rerun to re-verify, or %s: %w", tag, hint, err)))
	}
	if !o.NotLatest {
		// The marker can be right while the address people download from is not. Judged like the marker: the release
		// is published, so a failure is exit 4. No hint: no command fixes a mismatch.
		if err := w.VerifyLatestDownloads(tag); err != nil {
			return stepErr(op(fmt.Errorf("%s is published, but its latest-download addresses do not match it: %w", tag, err)))
		}
	}
	if err := w.Assets(); err != nil {
		return stepErr(err)
	}
	say("%s is published and verified", tag)
	return nil
}

// waitForDraft polls until the release exists, the tag's workflow run failed, or the deadline passes.
func waitForDraft(w world, tag string, wait time.Duration) (string, error) {
	deadline := w.Now().Add(wait)
	for {
		st, err := w.Release(tag)
		if err != nil {
			return "", failed(err)
		}
		if st != relNone {
			return st, nil
		}
		bad, err := w.WorkflowFailed(tag)
		if err != nil {
			return "", failed(err)
		}
		if bad {
			return "", failed(fmt.Errorf("release.yml failed for %s and no draft exists; fix it and rerun to resume", tag))
		}
		if !w.Now().Before(deadline) {
			return "", failed(fmt.Errorf("no draft of %s after %s; rerun to keep waiting", tag, wait))
		}
		w.Sleep(pollInterval)
	}
}

// realWorld is the world through git and gh.
type realWorld struct {
	ctx   context.Context
	o     Options
	gitFn func(dir string, args ...string) (string, error) // nil: git
	gate  *gateRecord                                      // what this run's --assets gate established (shared by value copies)
}

func (r realWorld) git(args ...string) (string, error) {
	if r.gitFn != nil {
		return r.gitFn(r.o.Repo, args...)
	}
	return git(r.o.Repo, args...)
}

// resolveSigning picks the SSH key that signs the release tag (RELEASE_SIGNING_KEY, default ~/.ssh/id_ed25519.pub)
// and the allowed_signers file that verifies it (RELEASE_SIGNERS, default optSigners, the repository's
// docs/allowed_signers). A missing key file is a failure before any tag is made.
func resolveSigning(env func(string) string, home string, exists func(string) bool, optSigners string) (key, signers string, err error) {
	key = env("RELEASE_SIGNING_KEY")
	if key == "" {
		key = filepath.Join(home, ".ssh", "id_ed25519.pub")
	}
	if !exists(key) {
		return "", "", failed(fmt.Errorf("the signing key %s does not exist: set RELEASE_SIGNING_KEY to the release SSH public key", key))
	}
	signers = env("RELEASE_SIGNERS")
	if signers == "" {
		signers = optSigners
	}
	return key, signers, nil
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func (r realWorld) RemoteTag(tag string) (bool, string, error) {
	out, err := git(r.o.Repo, "ls-remote", r.o.Remote, "refs/tags/"+tag)
	if err != nil {
		return false, "", err
	}
	if strings.TrimSpace(out) == "" {
		return false, "", nil
	}
	_, c, err := tagRefs(r.o.Repo, r.o.Remote, tag)
	if err != nil {
		return false, "", err
	}
	return true, c, nil
}

func (r realWorld) Keyless(tag, x string) (string, bool, error) { return cutoverMode(r.o, x, tag) }

func (r realWorld) Release(tag string) (string, error) {
	b, err := gh(r.o, "release", "view", tag, "--repo", r.o.GHRepo, "--json", "isDraft")
	if err != nil {
		if strings.Contains(err.Error(), "release not found") {
			return relNone, nil
		}
		return "", err
	}
	var v struct {
		IsDraft bool `json:"isDraft"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return "", fmt.Errorf("reading the release of %s: %w", tag, err)
	}
	if v.IsDraft {
		return relDraft, nil
	}
	return relPublished, nil
}

func (r realWorld) WorkflowFailed(tag string) (bool, error) {
	b, err := gh(r.o, "run", "list", "--repo", r.o.GHRepo, "--workflow", "release.yml", "--branch", tag, "--json", "status,conclusion")
	if err != nil {
		return false, err
	}
	return runFailed(b)
}

// runFailed reads `gh run list --json status,conclusion` (newest first): the latest run is complete and not a success.
func runFailed(b []byte) (bool, error) {
	var runs []struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	}
	if err := json.Unmarshal(b, &runs); err != nil {
		return false, fmt.Errorf("reading gh run list: %w", err)
	}
	if len(runs) == 0 {
		return false, nil
	}
	return runs[0].Status == "completed" && runs[0].Conclusion != "success", nil
}

// macosJob is the job of release.yml that runs the tests on macOS (ADR 0079, ADR 0245).
const macosJob = "test (macos)"

func (r realWorld) MacOSGate(tag, commit string, notRunOK bool) (string, error) {
	b, err := gh(r.o, "run", "list", "--repo", r.o.GHRepo, "--workflow", "release.yml", "--branch", tag, "--event", "push", "--json", "databaseId,url,headSha")
	if err != nil {
		return "", op(err)
	}
	id, url, err := macosRunFor(tag, commit, b)
	if err != nil {
		return "", err
	}
	jobs, err := gh(r.o, "run", "view", fmt.Sprint(id), "--repo", r.o.GHRepo, "--json", "jobs")
	if err != nil {
		return "", op(err)
	}
	refusal := macosJobRefusal(url, jobs) // the latest attempt
	var oe opError
	if refusal == nil || !notRunOK || errors.As(refusal, &oe) || !macosJobMayNotHaveStarted(jobs) {
		return "", refusal
	}
	// --macos-not-run: gh run view has no runner fields and shows one attempt, so read every record of the run.
	all, err := gh(r.o, "api", "--paginate", fmt.Sprintf("repos/%s/actions/runs/%d/jobs?filter=all&per_page=100", r.o.GHRepo, id))
	if err != nil {
		return "", op(err)
	}
	notRun, err := macosNeverStarted(all)
	if err != nil {
		return "", err
	}
	if !notRun {
		return "", refusal
	}
	return url, nil
}

// macosJobMayNotHaveStarted reads `gh run view --json jobs`: whether the latest attempt has a `test (macos)` job that is
// queued, or completed as cancelled. Only then may --macos-not-run overturn the refusal; a missing job holds (ADR 0323).
func macosJobMayNotHaveStarted(jobsJSON []byte) bool {
	var v struct {
		Jobs []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(jobsJSON, &v); err != nil {
		return false
	}
	for _, j := range v.Jobs {
		if j.Name == macosJob {
			return j.Status == "queued" || j.Status == "completed" && j.Conclusion == "cancelled"
		}
	}
	return false
}

// macosNeverStarted reads `gh api --paginate .../actions/runs/<id>/jobs?filter=all` (one object per page, every attempt):
// whether there is a `test (macos)` record and none of them ever started on a runner. Such a record is queued, or
// completed as cancelled, with no runner id, no runner name and no steps. Unreadable JSON is a failure (op).
func macosNeverStarted(pagesJSON []byte) (bool, error) {
	found, started, pages := false, false, 0
	dec := json.NewDecoder(bytes.NewReader(pagesJSON))
	for {
		var page struct {
			Jobs []struct {
				Name       string            `json:"name"`
				Status     string            `json:"status"`
				Conclusion string            `json:"conclusion"`
				RunnerID   int64             `json:"runner_id"`
				RunnerName string            `json:"runner_name"`
				Steps      []json.RawMessage `json:"steps"`
			} `json:"jobs"`
		}
		err := dec.Decode(&page)
		if err == io.EOF && pages > 0 {
			return found && !started, nil
		}
		if err != nil {
			return false, op(fmt.Errorf("reading the jobs of the run: %w", err))
		}
		pages++
		for _, j := range page.Jobs {
			if j.Name != macosJob {
				continue
			}
			found = true
			unfinished := j.Status == "queued" || j.Status == "completed" && j.Conclusion == "cancelled"
			if !unfinished || j.RunnerID != 0 || j.RunnerName != "" || len(j.Steps) > 0 {
				started = true
			}
		}
	}
}

// macosRunFor picks the tag's latest tag-push run of release.yml from `gh run list --event push --json
// databaseId,url,headSha` (newest first) and refuses unless it is on the candidate commit: the tag may once have pointed
// elsewhere. Unparseable JSON is a failure (op).
func macosRunFor(tag, commit string, runListJSON []byte) (id int64, url string, err error) {
	var runs []struct {
		ID      int64  `json:"databaseId"`
		URL     string `json:"url"`
		HeadSha string `json:"headSha"`
	}
	if err := json.Unmarshal(runListJSON, &runs); err != nil {
		return 0, "", op(fmt.Errorf("reading gh run list: %w", err))
	}
	if len(runs) == 0 {
		return 0, "", fmt.Errorf("refused: release.yml has no run for %s, so there is no %s result; not publishing", tag, macosJob)
	}
	if runs[0].HeadSha != commit {
		return 0, "", fmt.Errorf("refused: the latest release.yml run for %s is on %s, not the candidate %s; no %s result for it; not publishing", tag, runs[0].HeadSha, commit, macosJob)
	}
	return runs[0].ID, runs[0].URL, nil
}

// macosJobRefusal reads `gh run view --json jobs` for the tag's latest release.yml run (url names it) and refuses unless its
// `test (macos)` job succeeded (MacOSGate may still pass it with --macos-not-run). A job that is not finished is refused too, with the words "still running"; a missing job is refused.
func macosJobRefusal(url string, jobsJSON []byte) error {
	var v struct {
		Jobs []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(jobsJSON, &v); err != nil {
		return op(fmt.Errorf("reading gh run view: %w", err))
	}
	for _, j := range v.Jobs {
		if j.Name != macosJob {
			continue
		}
		switch {
		case j.Status != "completed":
			return fmt.Errorf("refused: %s is still running (%s) on %s; rerun when it has finished (ADR 0245)", macosJob, j.Status, url)
		case j.Conclusion != "success":
			return fmt.Errorf("refused: %s ended %q on %s; not publishing (ADR 0245)", macosJob, j.Conclusion, url)
		}
		return nil
	}
	return fmt.Errorf("refused: %s has no %s job; not publishing (ADR 0245)", url, macosJob)
}

func (r realWorld) PreTag() error { return check(r.ctx, r.o) }

func (r realWorld) CreateTag(tag, x string) error {
	home, _ := os.UserHomeDir()
	key, signers, err := resolveSigning(os.Getenv, home, fileExists, r.o.Signers)
	if err != nil {
		return err
	}
	created := false
	// A local tag from an interrupted run is reused if it is at X; anywhere else it is refused.
	if c, err := r.git("rev-parse", "-q", "--verify", "refs/tags/"+tag+"^{commit}"); err == nil {
		if c != x {
			return fmt.Errorf("a local tag %s exists at %s, not the candidate %s: delete it and rerun", tag, c, x)
		}
	} else if _, err := r.git("-c", "gpg.format=ssh", "-c", "user.signingkey="+key, "tag", "-s", tag, "-m", "mash "+r.o.Version, x); err != nil {
		return failed(err)
	} else {
		created = true
	}
	// Verify before pushing, against the release signers and not this machine's git config.
	if _, err := r.git("-c", "gpg.format=ssh", "-c", "gpg.ssh.allowedSignersFile="+signers, "verify-tag", tag); err != nil {
		msg := fmt.Sprintf("refused: the local tag %s does not verify against %s; not pushing: %v", tag, signers, err)
		if created {
			if _, derr := r.git("tag", "-d", tag); derr != nil {
				msg += fmt.Sprintf(" (and deleting it failed: %v)", derr)
			}
		}
		return errors.New(msg)
	}
	if _, err := r.git("push", r.o.Remote, "refs/tags/"+tag+":refs/tags/"+tag); err != nil {
		return failed(err)
	}
	exists, c, err := r.RemoteTag(tag)
	if err != nil {
		return failed(err)
	}
	if !exists || c != x {
		return fmt.Errorf("the remote tag %s is %q after the push, not %s", tag, c, x)
	}
	return nil
}

func (r realWorld) Assets() error {
	return checkAssetsRecord(r.ctx, r.o, r.gate)
}

func (r realWorld) Order(x string) error {
	if err := aboveLatestPublished(r.o); err != nil {
		return err
	}
	if err := earlierReleases(r.o, x); err != nil {
		return err
	}
	_, err := pinsNamePrevious(r.o, x) // a release published during the gates makes the pins stale
	return err
}

func (r realWorld) Publish(tag string) (string, error) {
	// The one irreversible step needs a release that carries a SHA256SUMS.sig verifying against the signers file at X,
	// read back from the draft now, whatever the Assets gate before it concluded.
	x, err := git(r.o.Repo, "rev-parse", "--verify", r.o.X+"^{commit}")
	if err != nil {
		return "", err
	}
	// It also holds every attached asset to the signed sums by the digest GitHub reports now, so a binary changed
	// after the --assets gate is refused; the signature alone would still verify over the old checksums.
	// It is bound to this run's --assets gate: SHA256SUMS must be the bytes that gate compared with fresh builds of X, and
	// every binary must be that gate's build. With no gate result yet in this process the gate runs here, so nothing is
	// ever trusted from an earlier run.
	rec := r.gate
	if !rec.ok() {
		rec = &gateRecord{}
		if err := checkAssetsRecord(r.ctx, r.o, rec); err != nil {
			return "", err
		}
	}
	if err := verifyPublishable(r.o, tag, x, rec); err != nil {
		return "", fmt.Errorf("refused: not publishing %s: %w", tag, err)
	}
	// Provenance is checked again right before the irreversible step, as the gate may have run earlier in this process.
	if err := verifyAttestations(r.o, tag, x); err != nil {
		return "", fmt.Errorf("refused: not publishing %s: %w", tag, err)
	}
	if err := verifySupplyChain(r.o, tag, x); err != nil {
		return "", fmt.Errorf("refused: not publishing %s: %w", tag, err)
	}
	// test (macos) may have turned red while the checks above ran (a rerun of the job): read it again, last (ADR 0245).
	notRun, err := r.MacOSGate(tag, x, r.o.MacOSNotRun)
	if err != nil {
		return "", err
	}
	return notRun, publishRelease(r.o, tag, r.Sleep)
}

// publishRelease is the irreversible edit: the draft becomes the published release. With o.NotLatest the edit passes
// --latest=false, otherwise --latest; either way the release list is read back and the flag must have taken.
func publishRelease(o Options, tag string, sleep func(time.Duration)) error {
	args := []string{"release", "edit", tag, "--repo", o.GHRepo, "--draft=false"}
	if o.NotLatest {
		args = append(args, "--latest=false")
	} else {
		args = append(args, "--latest")
	}
	if _, err := gh(o, args...); err != nil {
		return op(err)
	}
	// The release is published now: a failed check is not a refusal, so it is exit 4.
	var verr error
	fix := "--latest"
	if o.NotLatest {
		fix = "--latest=false"
		verr = verifyNotLatest(o, tag, sleep)
	} else {
		verr = verifyLatest(o, tag, sleep)
	}
	if verr != nil {
		return op(fmt.Errorf("%s is published; rerun to re-verify, or gh release edit %s %s: %w", tag, tag, fix, verr))
	}
	return nil
}

// isLatest reads the release list back (gh release view has no isLatest field): whether the tag is marked latest.
// The tag must be listed.
func isLatest(o Options, tag string) (bool, error) {
	b, err := gh(o, "release", "list", "--repo", o.GHRepo, "--json", "tagName,isLatest", "--limit", "1000", "--exclude-drafts")
	if err != nil {
		return false, op(err)
	}
	var rows []struct {
		TagName  string `json:"tagName"`
		IsLatest bool   `json:"isLatest"`
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		return false, op(fmt.Errorf("reading the release list: %w", err))
	}
	for _, r := range rows {
		if r.TagName == tag {
			return r.IsLatest, nil
		}
	}
	return false, op(fmt.Errorf("%s not found in the release list after publishing: %w", tag, errNotListed))
}

const (
	latestReads    = 5
	latestInterval = 2 * time.Second
)

// verifyMarker polls isLatest up to latestReads times, latestInterval apart (through sleep), until it equals want.
// Only the wrong state and a tag not yet listed are retried; a gh failure is returned at once.
func verifyMarker(o Options, tag string, want bool, sleep func(time.Duration), wrong error) error {
	var last error
	for i := 0; i < latestReads; i++ {
		if i > 0 {
			sleep(latestInterval)
		}
		l, err := isLatest(o, tag)
		switch {
		case errors.Is(err, errNotListed):
			last = err
		case err != nil:
			return err
		case l == want:
			return nil
		default:
			last = wrong
		}
	}
	return last
}

var errNotListed = errors.New("not listed")

// verifyNotLatest: the tag must be listed and not marked latest. The publish step and the read-only verification of a
// published release both use it.
func verifyNotLatest(o Options, tag string, sleep func(time.Duration)) error {
	return verifyMarker(o, tag, false, sleep, fmt.Errorf("%s was published with --not-latest but is marked latest", tag))
}

// verifyLatest: the tag must be listed and be the one marked latest.
func verifyLatest(o Options, tag string, sleep func(time.Duration)) error {
	return verifyMarker(o, tag, true, sleep, fmt.Errorf("%s was published but is not marked Latest", tag))
}

func (r realWorld) VerifyLatest(tag string) error { return verifyLatest(r.o, tag, r.Sleep) }
func (r realWorld) VerifyLatestDownloads(tag string) error {
	exists, commit, err := r.RemoteTag(tag)
	if err != nil {
		return op(err)
	}
	if !exists {
		return op(fmt.Errorf("the remote tag %s does not exist", tag))
	}
	msg, err := verifyLatestDownloads(r.ctx, r.o, tag, commit, r.Sleep)
	if err != nil {
		return err
	}
	if r.o.Out != nil {
		fmt.Fprintln(r.o.Out, msg)
	}
	return nil
}
func (r realWorld) VerifyNotLatest(tag string) error { return verifyNotLatest(r.o, tag, r.Sleep) }

func (r realWorld) Now() time.Time        { return time.Now() }
func (r realWorld) Sleep(d time.Duration) { time.Sleep(d) }
