// Command release-check is mash's release gate.
//
//	release-check <X> <version>            judge candidate X for release v<version>
//	release-check --assets <version> <X>   after CI drafted the release: is the tag right and are the assets ours?
//	release-check --consumer <checkout> <X> <version>   as the first form, plus the consumer's check run against X (maintainers only)
//	release-check [--receipts <dir>] <X> <version>   as the first form; --receipts holds the upgrade-proof receipts to the candidate (REQ-019), required from 0.6.0
//	release-check [--scale <file>] <X> <version>    as the first form; --scale holds the scale test's record to X, required from 0.7.1
//	release-check --compat <older> <newer> the published binary of each version reads the mail the other writes (REQ-014)
//	release-check --policy-tests           run the policy tests of REQ-020 alone (scripts/releasecheck/policytests.txt)
//	release-check publish [--wait <d>] [--not-latest] [--macos-not-run] [--receipts <dir>] [--scale <file>] <version> <X>     the whole path, resumable: gate, signed tag, draft, --assets gate, publish, verify
//
// It verifies the candidate is on main of the release repository; CI's check runs on X succeeded; X builds, from
// fresh clones in different directories, to identical bytes whose `version` line is exactly "mash v<version> (<first 7 characters of X>)".
// With --assets it verifies the remote tag v<version> is annotated, signed by a key this machine trusts and points at
// X, and that the draft release carries exactly the nine binaries (mash, mashctl and mash-mail), the two scripts and SHA256SUMS, each equal to our own build of X.
// It then signs SHA256SUMS (ssh-keygen -Y sign, namespace mash-release) after checking every line against those builds, verifies
// the signature against ci/release.allowed_signers at X and uploads SHA256SUMS.sig; RELEASE_SIGNING_KEY names the key (the one that signs the tag).
// With --consumer (maintainers only: needs a downstream consumer's checkout) it also runs that checkout's own check of mash against X, as its .mash-consumer-check manifest directs (docs/release.md): opt-in, as it can take 30+ minutes.
// It refuses a candidate that still has change-log fragments in changelog.d/ (other than README.md) or whose
// docs/decisions/INDEX.md differs from what the records at X generate (internal/adrindex), both read from git at X.
// It refuses to tag while an earlier vN.N.N tag has a release that is a draft or missing, unless docs/skipped-releases.txt
// at X records it with a reason, or while plugin/scripts/mash.pins at X does not name the newest release before it.
// It reports every problem, not the first. Exit 0 passed, 3 refused, 4 the gate could not decide, 2 usage.
// --compat is a deliberate exception: it exits 0 passed, 1 an unexpected error (a panic is recovered and exits 1, never
// Go's 2), 2 usage, 3 refused (a message the reader did not deliver exactly once), 4 could not decide (a binary
// could not be downloaded). It prints its results to stdout, and usage and could-not-decide to stderr (compat.go).
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/bogworks/mash/internal/release"
)

// Options configure a check. Repo, X and Version are required.
type Options struct {
	Repo    string // the repository holding X (its origin is not trusted: main is fetched from Remote)
	X       string
	Version string // N.N.N, without the leading v
	GH      string // the gh command; default $RELEASE_CHECK_GH, else gh
	GHRepo  string // the release repository (owner/name): default $RELEASE_CHECK_REPO, else origin of Repo when it is on github.com, else bogworks/mash
	Remote  string // the release repository, for main and the tag; default https://github.com/<GHRepo>.git
	NoFetch bool   // do not fetch main first (tests that supply their own origin/main)
	// ReleaseKeyFingerprint is the SHA256 fingerprint the mash-release key in Signers must have; empty: releaseKeyFingerprint.
	// Only tests set it.
	ReleaseKeyFingerprint string
	// Signers is the allowed_signers file a release tag must verify against: default docs/allowed_signers of Repo,
	// the checkout running the check. Never the machine's own git config, so the gate is the same for anyone who
	// runs it, and a key a machine happens to trust cannot pass a release.
	Signers string
	Out     io.Writer
	// Consumer is a consumer checkout: when set, check adds the step that runs the consumer's check against
	// the candidate (release-check --consumer). Empty: no such step.
	Consumer string
	// Receipts is a directory of upgrade-proof receipts (--receipts). From release.SwitchOnVersion the gate requires it;
	// below, the receipts are checked only when it is given (receipts_gate.go).
	Receipts string
	// Scale is the record file of a scale run (--scale). From scaleFrom the gate requires it; below, the record is
	// checked only when it is given (scale.go).
	Scale string
	// Publish selects `release-check publish`; Wait is how long it waits for release.yml's draft (default 45m).
	Publish bool
	Wait    time.Duration
	// NotLatest (publish --not-latest): the published release is not marked latest, and publish verifies it is not.
	NotLatest bool
	// MacOSNotRun (publish --macos-not-run): a patch release may be published when test (macos) never started on a
	// runner (ADR 0323).
	MacOSNotRun bool

	prevFetched *string // the tag already fetched into prevTagRef, so the plugin and render-contract steps fetch it once; nil: always fetch

	build           func(ctx context.Context, src, out, goos, goarch, version, commit string) (string, error) // test seam: default release.BuildCmd (for every program)
	afterAssets     func()                                                                                    // test seam: called after the release assets were read
	afterTagList    func()                                                                                    // test seam: called between listing the tag and fetching it
	prevBinary      func(ctx context.Context, tag, dir string) (string, error)                                // test seam: the previous release's binary for this host, in dir; default gh release download
	candBinary      func(ctx context.Context, dir string) (string, error)                                     // test seam: the candidate's binary for this host, in dir; default a fresh build of X
	measure         measureFunc                                                                               // test seam: the delivery-latency measurement of a binary; default measureLatencies
	consumer        consumerRun                                                                               // test seam: the consumer's script runner; default sh <manifest command> in a fresh clone
	consumerTimeout time.Duration                                                                             // test seam: the script's deadline; default consumerTimeout
	policyRun       policyRunner                                                                              // test seam: runs `go test -json` for one policy test; default the real go
	policyTests     func(ctx context.Context, o Options, x string) error                                      // test seam: the whole policy-tests step; default a fresh clone of X
	unlinked        func(ctx context.Context, o Options, x string) error                                      // test seam: the whole no-policy-package-linked step; default go list in a fresh clone of X
	expect          func(ctx context.Context, o Options, x string) (Expected, error)                          // test seam: what a receipt must say, from the gate's own builds of X; default realExpected
	scaleBuild      func(ctx context.Context, o Options, x string) (map[string]string, error)                 // test seam: the sha256, by name, of the gate's own linux/amd64 builds of X; default realScaleBuild
	hostGOOS        string                                                                                    // test seam: the host's GOOS, which decides whether the candidate's host build serves the linux container; default runtime.GOOS
}

var versionRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`) // no leading zeros: internal/release reads the version the same way

func main() { os.Exit(mainRun(os.Args[1:], os.Stdout)) }

// versionTimeout bounds the candidate's `version` run.
var versionTimeout = 30 * time.Second

// parseArgs reads the command line: the modes do not combine, and --assets and --consumer are only the first argument.
func parseArgs(args []string) (o Options, assets bool, err error) {
	o = Options{Repo: "."}
	if len(args) > 0 && args[0] == "publish" {
		o.Publish, o.Wait = true, defaultWait
		rest := args[1:]
		var pos []string
		for i := 0; i < len(rest); i++ {
			a := rest[i]
			switch {
			case a == "--assets" || a == "--consumer" || a == "publish":
				return o, false, errors.New("publish does not combine with other modes")
			case a == "--receipts":
				if i+1 >= len(rest) || rest[i+1] == "" || strings.HasPrefix(rest[i+1], "--") {
					return o, false, errors.New("--receipts needs a directory")
				}
				i++
				o.Receipts = rest[i]
			case strings.HasPrefix(a, "--receipts="):
				if o.Receipts = strings.TrimPrefix(a, "--receipts="); o.Receipts == "" {
					return o, false, errors.New("--receipts needs a directory")
				}
			case a == "--scale":
				if i+1 >= len(rest) || rest[i+1] == "" || strings.HasPrefix(rest[i+1], "--") {
					return o, false, errors.New("--scale needs a file")
				}
				i++
				o.Scale = rest[i]
			case strings.HasPrefix(a, "--scale="):
				if o.Scale = strings.TrimPrefix(a, "--scale="); o.Scale == "" {
					return o, false, errors.New("--scale needs a file")
				}
			case a == "--wait" || strings.HasPrefix(a, "--wait="):
				v := strings.TrimPrefix(a, "--wait=")
				if a == "--wait" {
					if i+1 >= len(rest) {
						return o, false, errors.New("--wait needs a duration")
					}
					i++
					v = rest[i]
				}
				d, derr := time.ParseDuration(v)
				if derr != nil || d <= 0 {
					return o, false, fmt.Errorf("--wait %q is not a positive duration", v)
				}
				o.Wait = d
			case a == "--not-latest":
				o.NotLatest = true
			case a == "--macos-not-run":
				o.MacOSNotRun = true
			case strings.HasPrefix(a, "-"):
				return o, false, fmt.Errorf("unknown flag %s", a)
			default:
				pos = append(pos, a)
			}
		}
		if len(pos) != 2 {
			return o, false, errors.New("usage: release-check publish [--wait <duration>] [--not-latest] [--macos-not-run] [--receipts <dir>] [--scale <file>] <version> <X>")
		}
		if o.MacOSNotRun && !patchRelease(pos[0]) {
			return o, false, fmt.Errorf("--macos-not-run is only for a patch release (X.Y.Z with Z above 0), not %q: a minor or major release needs test (macos) to succeed", pos[0])
		}
		return withArgs(o, pos[1], pos[0]), false, nil
	}
	for _, a := range args {
		if a == "--macos-not-run" {
			return o, false, errors.New("--macos-not-run is only for release-check publish")
		}
	}
	if len(args) > 0 && args[0] == "--assets" {
		for _, a := range args[1:] {
			if a == "--receipts" || strings.HasPrefix(a, "--receipts=") {
				return o, false, errors.New("--receipts does not combine with --assets")
			}
			if a == "--scale" || strings.HasPrefix(a, "--scale=") {
				return o, false, errors.New("--scale does not combine with --assets")
			}
		}
	}
	// --receipts <dir> and --scale <file> belong to the check forms (plain and --consumer) and may stand anywhere after the mode.
	if len(args) > 0 && args[0] != "--assets" {
		var rest []string
		for i := 0; i < len(args); i++ {
			a := args[i]
			switch {
			case a == "--receipts":
				if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "--") {
					return o, false, errors.New("--receipts needs a directory")
				}
				i++
				o.Receipts = args[i]
			case strings.HasPrefix(a, "--receipts="):
				if o.Receipts = strings.TrimPrefix(a, "--receipts="); o.Receipts == "" {
					return o, false, errors.New("--receipts needs a directory")
				}
			case a == "--scale":
				if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "--") {
					return o, false, errors.New("--scale needs a file")
				}
				i++
				o.Scale = args[i]
			case strings.HasPrefix(a, "--scale="):
				if o.Scale = strings.TrimPrefix(a, "--scale="); o.Scale == "" {
					return o, false, errors.New("--scale needs a file")
				}
			default:
				rest = append(rest, a)
			}
		}
		args = rest
	}
	if len(args) > 0 && (args[0] == "--assets" || args[0] == "--consumer") {
		for _, a := range args[1:] {
			if a == "--assets" || a == "--consumer" {
				return o, false, errors.New("--assets and --consumer do not combine")
			}
		}
	}
	switch {
	case len(args) > 0 && args[0] == "--assets":
		if len(args) != 3 {
			return o, false, errors.New("usage: release-check --assets <version> <X>")
		}
		return withArgs(o, args[2], args[1]), true, nil
	case len(args) > 0 && args[0] == "--consumer":
		if len(args) != 4 {
			return o, false, errors.New("usage: release-check --consumer <checkout> <X> <version>")
		}
		o.Consumer = args[1]
		return withArgs(o, args[2], args[3]), false, nil
	case len(args) != 2:
		return o, false, errors.New("usage: release-check [--receipts <dir>] [--scale <file>] <X> <version>")
	}
	return withArgs(o, args[0], args[1]), false, nil
}

// patchRelease reports whether version is X.Y.Z with Z above 0.
func patchRelease(version string) bool {
	m := versionRE.FindStringSubmatch(version)
	return m != nil && m[3] != "0"
}

func withArgs(o Options, x, version string) Options {
	o.X, o.Version = x, version
	return o
}

func mainRun(args []string, out io.Writer) int {
	if len(args) > 0 && args[0] == "--compat" {
		return compatMain(args[1:], CompatOptions{Out: out})
	}
	if len(args) == 1 && args[0] == "--policy-tests" {
		err := policyTestsAlone(context.Background(), out)
		if err != nil {
			fmt.Fprintln(os.Stderr, "release-check:", err)
		}
		return exitCode(err)
	}
	o, assets, err := parseArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	o.Out = out
	if !versionRE.MatchString(o.Version) {
		fmt.Fprintf(os.Stderr, "release-check: version %q is not N.N.N\n", o.Version)
		return 2
	}
	if o.Publish {
		err = publish(context.Background(), o)
	} else if assets {
		err = checkAssets(context.Background(), o)
	} else {
		err = check(context.Background(), o)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "release-check:", err)
	}
	return exitCode(err)
}

// gateError is a failure of the gate itself (staging the receipt, say) after every check had passed: nothing was
// refused, so it must not read as a refusal.
type gateError struct{ error }

func (g gateError) Unwrap() error { return g.error }

// exitCode: 0 passed, 3 the candidate was refused (a judgment the steps reported), 4 the gate itself failed.
func exitCode(err error) int {
	var g gateError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &g):
		return 4
	}
	return 3
}

// mainRef is where main of the release repository was fetched to.
func mainRef(o Options) string {
	if o.NoFetch {
		return "origin/main"
	}
	return "refs/mash/release-check/main"
}

func (o *Options) defaults() error {
	if o.Repo == "" {
		o.Repo = "."
	}
	o.resolveGH()
	if o.Signers == "" {
		o.Signers = filepath.Join(o.Repo, "docs", "allowed_signers")
	}
	if s, err := filepath.Abs(o.Signers); err == nil {
		o.Signers = s
	}
	if o.Remote == "" {
		o.Remote = "https://github.com/" + o.GHRepo + ".git"
	}
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.prevFetched == nil {
		o.prevFetched = new(string)
	}
	if o.X == "" || o.Version == "" {
		return errors.New("a commit and a version are required")
	}
	return nil
}

// resolveGH fills the gh command and the release repository: GH is $RELEASE_CHECK_GH, else gh; GHRepo is
// $RELEASE_CHECK_REPO, else origin of Repo when it is on github.com, else bogworks/mash. --compat shares it.
func (o *Options) resolveGH() {
	if o.GH == "" {
		o.GH = os.Getenv("RELEASE_CHECK_GH")
	}
	if o.GH == "" {
		o.GH = "gh"
	}
	if o.GHRepo == "" {
		o.GHRepo = os.Getenv("RELEASE_CHECK_REPO")
	}
	if o.GHRepo == "" {
		if u, err := git(o.Repo, "remote", "get-url", "origin"); err == nil {
			if r, ok := parseGitHubRepo(u); ok {
				o.GHRepo = r
			}
		}
	}
	if o.GHRepo == "" {
		o.GHRepo = "bogworks/mash"
	}
}

// parseGitHubRepo extracts owner/name from a github.com remote URL: https://github.com/o/n(.git),
// git@github.com:o/n(.git) or ssh://git@github.com/o/n(.git).
func parseGitHubRepo(u string) (string, bool) {
	u = strings.TrimSpace(u)
	var path string
	switch {
	case strings.HasPrefix(u, "git@github.com:"):
		path = strings.TrimPrefix(u, "git@github.com:")
	case strings.HasPrefix(u, "https://github.com/"):
		path = strings.TrimPrefix(u, "https://github.com/")
	case strings.HasPrefix(u, "ssh://git@github.com/"):
		path = strings.TrimPrefix(u, "ssh://git@github.com/")
	default:
		return "", false
	}
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	return parts[0] + "/" + parts[1], true
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func gh(o Options, args ...string) ([]byte, error) {
	cmd := exec.Command(o.GH, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", o.GH, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// opError is a failure to find something out (a fetch, gh, the release repository), as opposed to something found
// to be wrong with the candidate: the gate could not decide, which is not a refusal.
type opError struct{ error }

func (o opError) Unwrap() error { return o.error }

func op(err error) error {
	if err == nil {
		return nil
	}
	return opError{err}
}

type report struct {
	out      io.Writer
	problems []string
	refused  int // problems that are judgments about the candidate
}

func (r *report) step(name string, err error) bool {
	if err != nil {
		fmt.Fprintf(r.out, "FAIL  %s\n", name)
		r.problems = append(r.problems, fmt.Sprintf("%s: %v", name, err))
		var oe opError
		if !errors.As(err, &oe) {
			r.refused++
		}
		return false
	}
	fmt.Fprintf(r.out, "ok    %s\n", name)
	return true
}

// cite prints the check run accepted for each required check, under the CI step. These lines are neither steps nor problems.
func (r *report) cite(runs []release.CheckRun, at, x string, above int) {
	for _, c := range runs {
		line := fmt.Sprintf("      %s: check run %d", c.Name, c.ID)
		if c.HTMLURL != "" { // ADR 0180: with no URL the line is `check run <id>` alone
			line += " " + c.HTMLURL + " on " + at[:min(12, len(at))]
		}
		if at != x {
			line += fmt.Sprintf(" (tested ancestor of the docs-only candidate, %d docs-only commit(s) above it)", above)
		}
		fmt.Fprintln(r.out, line)
	}
}

// ok is whether every step so far passed.
func (r *report) ok() bool { return len(r.problems) == 0 }

func (r *report) result(title string) error {
	if len(r.problems) == 0 {
		return nil
	}
	err := fmt.Errorf("refused %s:\n  %s", title, strings.Join(r.problems, "\n  "))
	if r.refused == 0 { // nothing was found wrong: the gate could not find out
		return gateError{fmt.Errorf("could not decide %s:\n  %s", title, strings.Join(r.problems, "\n  "))}
	}
	return err
}

func check(ctx context.Context, o Options) error {
	if err := o.defaults(); err != nil {
		return err
	}
	x, err := git(o.Repo, "rev-parse", "--verify", o.X+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolving %s: %w", o.X, err)
	}
	r := &report{out: o.Out}
	fmt.Fprintf(o.Out, "candidate %s, release v%s\n", x, o.Version)

	// The candidate is on main of the release repository.
	var onMain error
	if !o.NoFetch {
		_, onMain = git(o.Repo, "fetch", "-q", o.Remote, "+refs/heads/main:refs/mash/release-check/main")
		onMain = op(onMain)
	}
	if onMain == nil {
		if _, err := git(o.Repo, "merge-base", "--is-ancestor", x, mainRef(o)); err != nil {
			onMain = errors.New("the candidate is not an ancestor of main")
		}
	}
	r.step("candidate is on main", onMain)

	// CI.
	// A docs-only candidate has its heavy jobs skipped: the gate then walks back along main's first parent to the newest
	// commit whose required checks passed, and accepts only if every commit above it is docs-only (release.CheckCIWalk).
	if runs, err := checkRuns(o, x); err != nil {
		r.step("CI check runs", op(err))
	} else if release.CheckCI(runs, x) == nil {
		r.step("CI check runs succeeded", nil)
		r.cite(release.CitedRuns(runs, x), x, x, 0)
	} else if chain, cerr := firstParentChain(o, x, release.MaxDocsWalk); cerr != nil {
		r.step("CI check runs succeeded", release.CheckCI(runs, x))
	} else {
		cited, at, above, werr := release.CheckCIWalkCited(x, chain, func(sha string) ([]release.CheckRun, error) {
			if sha == x {
				return runs, nil
			}
			return checkRuns(o, sha)
		})
		if r.step("CI check runs succeeded", werr) {
			r.cite(cited, at, x, above)
		}
	}

	// No earlier release was left a draft or unreleased.
	r.step("earlier releases are published or recorded as skipped", earlierReleases(o, x))
	// The plugin download was pinned to the previous release (docs/release.md step 8).
	pinned, perr := pinsNamePrevious(o, x)
	if r.step("the plugin downloads the previous release", perr) {
		if pinned == "" {
			fmt.Fprintf(o.Out, "note  no release tag below v%s was found: %s was not compared\n", o.Version, pluginPins)
		} else {
			fmt.Fprintf(o.Out, "note  %s names %s, the newest release tag before v%s\n", pluginPins, pinned, o.Version)
		}
	}
	// And this one is above the latest published release.
	r.step("the version is above the latest published release", aboveLatestPublished(o))

	r.step(ourToolchainStep, ourToolchain(o, x))
	// Reproducible: two fresh clones in different directories give the same bytes, and the binary says what it is.
	r.step("X builds reproducibly and reports its version", reproducible(ctx, o, x))
	// The plugin manifest, as committed at X, names the release: Claude Code updates an installed plugin only when
	// its version changes.
	var merr error
	for _, path := range release.PluginManifests {
		manifest, err := git(o.Repo, "show", x+":"+path)
		if err != nil {
			err = fmt.Errorf("%s is missing at the candidate: %w", path, err)
		} else {
			err = release.CheckManifestVersion(path, []byte(manifest), o.Version)
		}
		if err != nil {
			merr = err
			break
		}
	}
	r.step("the plugin manifests name the release version", merr)
	// The signed-from record at X is well-formed (ADR 0199), whatever the version: no later step reads it below 0.6.0.
	_, _, sferr := signedFromAt(o, x)
	r.step("the signed-from record at X is well-formed", sferr)
	// Release preparation ran: the change log fragments are assembled and the ADR index is regenerated (ADR 0068).
	r.step("the change log fragments are assembled", changelogAssembled(o, x))
	r.step("the ADR index is current", adrIndexFresh(o, x))
	r.step(docsRequiredName(o, x), docsRequired(o, x))
	// Below 0.5.7 the release notes are the change log section, and it opens with a Summary and an Upgrading section
	// (ADR 0105); from 0.5.7 the entry is judged against the rubric and the release notes file is its own document.
	r.step(changelogStepName(o.Version), changelogSectionOpens(o, x))
	// The candidate and the previous release's binaries are built and downloaded once, by the plugin step, and the
	// latency step reuses them.
	bins := &binaries{}
	defer bins.close(o.Out)
	bins.used(r.step("the plugin runs against the candidate and the previous release, and the previous plugin against the candidate", pluginCompat(ctx, o, x, bins)))
	r.step("the render contract is unchanged since the previous release, or the change is called out", renderContract(o, x))
	bins.used(r.step("fresh-session mail arrives no slower than the previous release", latencyStep(ctx, o, bins)))
	r.step("the policy tests pass (REQ-020)", policyTestsStep(ctx, o, x))
	r.step(unlinkedLabel, policyUnlinkedStep(ctx, o, x))
	if o.Consumer != "" { // opt-in: it takes 30+ minutes,
		bins.used(r.step("the consumer's check passes against the candidate", consumerStep(ctx, o, x, bins)))
	}
	// From 0.6.0 the upgrade proofs are required; below it they are checked when --receipts is given (REQ-019).
	receiptsStep(ctx, o, x, r)
	// From 0.7.1 a passing scale-test record is required; below it one is checked when --scale is given.
	scaleStep(ctx, o, x, r)
	if err := r.result(x); err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "release-check: %s passes for v%s\n", x, o.Version)
	fmt.Fprintf(o.Out, "version: %s commit: %s\n", o.Version, x)
	return nil
}

// freshClone clones the repository into its own temporary directory and checks out x.
func freshClone(repo, x string) (src, work string, err error) {
	work, err = os.MkdirTemp("", "release-check-")
	if err != nil {
		return "", "", op(err)
	}
	src = filepath.Join(work, "src")
	if out, err := exec.Command("git", "clone", "-q", "--no-hardlinks", repo, src).CombinedOutput(); err != nil {
		os.RemoveAll(work)
		return "", "", op(fmt.Errorf("clone: %w\n%s", err, out))
	}
	if _, err := git(src, "checkout", "-q", "--detach", x); err != nil {
		os.RemoveAll(work)
		return "", "", op(err)
	}
	return src, work, nil
}

// buildFresh builds x for the target from a fresh clone and returns the binary's hash (and keeps the binary at
// keep when it is not empty).
func buildFresh(ctx context.Context, o Options, x, program, goos, goarch, keep string) (string, error) {
	src, work, err := freshClone(o.Repo, x)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	bin := filepath.Join(work, "out", program)
	if err := release.CheckSource(src, x, bin); err != nil {
		var te *release.ToolError
		if errors.As(err, &te) {
			return "", op(err) // git failed: nothing was found out about the candidate
		}
		return "", err
	}
	build := o.build
	if build == nil {
		build = func(ctx context.Context, src, out, goos, goarch, version, commit string) (string, error) {
			return release.BuildCmd(ctx, src, out, goos, goarch, version, commit, program)
		}
	}
	sum, err := build(ctx, src, bin, goos, goarch, o.Version, x)
	if err != nil {
		return "", err
	}
	if keep != "" {
		b, err := os.ReadFile(bin)
		if err != nil {
			return "", op(err)
		}
		if err := os.WriteFile(keep, b, 0o755); err != nil {
			return "", op(err)
		}
	}
	return sum, nil
}

// reproducible builds x twice for the host in two different fresh clones: the hashes must match, and the binary's
// `version` must print exactly "mash v<version> (<first 7 characters of x>)".
func reproducible(ctx context.Context, o Options, x string) error {
	// A name nobody can predict, created exclusively (0600): a planted symlink at a guessable path would otherwise be
	// written through, and the file could be swapped between the write and the run.
	kf, err := os.CreateTemp("", "release-check-*-mash")
	if err != nil {
		return op(fmt.Errorf("a temporary file for the built binary: %w", err))
	}
	keep := kf.Name()
	if err := kf.Chmod(0o700); err != nil { // CreateTemp makes it 0600; it must be runnable by us, and only by us
		kf.Close()
		return op(err)
	}
	kf.Close()
	defer os.Remove(keep)
	a, err := buildFresh(ctx, o, x, "mash", "", "", keep)
	if err != nil {
		return err
	}
	b, err := buildFresh(ctx, o, x, "mash", "", "", "")
	if err != nil {
		return err
	}
	if a != b {
		return fmt.Errorf("not reproducible: two fresh builds of %s give %s and %s", x, a, b)
	}
	// The candidate is unvetted code: it gets a deadline, and a hang is a finding about it.
	runCtx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, keep, "version")
	cmd.WaitDelay = 2 * time.Second // a child that keeps the pipe open must not outlive the kill
	got, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		switch {
		case runCtx.Err() != nil && ctx.Err() == nil:
			return fmt.Errorf("the built binary's version did not finish within %v", versionTimeout)
		case errors.As(err, &ee):
			return fmt.Errorf("running the built binary: %w", err)
		case errors.Is(err, exec.ErrWaitDelay): // it exited, but left a process holding its output open
			return fmt.Errorf("the built binary's version left a process running: %w", err)
		default:
			return op(fmt.Errorf("starting the built binary: %w", err)) // could not run it: says nothing about it
		}
	}
	if want := fmt.Sprintf("mash v%s (%s)\n", o.Version, shortCommit(x)); string(got) != want {
		return fmt.Errorf("the binary prints %q, want exactly %q", got, want)
	}
	return nil
}

// firstParentChain lists x and up to max-1 of its first parents, newest first, each with the paths it changed against
// its first parent (git diff --no-renames --name-only, as scripts/ci-changes reads them).
func firstParentChain(o Options, x string, max int) ([]release.Commit, error) {
	out, err := git(o.Repo, "rev-list", "--first-parent", fmt.Sprintf("--max-count=%d", max+1), x)
	if err != nil {
		return nil, err
	}
	var chain []release.Commit
	for _, sha := range strings.Fields(out) {
		paths, err := git(o.Repo, "diff", "--no-renames", "--name-only", sha+"^", sha)
		if err != nil {
			// a root commit has no parent: its paths are unknown, so it counts as code
			chain = append(chain, release.Commit{SHA: sha, Paths: []string{"(unknown: no parent)"}})
			continue
		}
		var ps []string
		for _, l := range strings.Split(paths, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				ps = append(ps, strings.Trim(l, `"`))
			}
		}
		chain = append(chain, release.Commit{SHA: sha, Paths: ps})
	}
	return chain, nil
}

// checkRuns reads every page of the candidate's check runs. The response must be complete: it needs a
// total_count, pages must keep delivering until that many distinct runs have arrived, and a page that comes up
// empty early is a truncated listing, not the end.
func checkRuns(o Options, x string) ([]release.CheckRun, error) {
	const perPage = 100
	var all []release.CheckRun
	seen := map[int64]bool{}
	for page := 1; page <= 50; page++ {
		b, err := gh(o, "api", fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=%d&page=%d", o.GHRepo, x, perPage, page))
		if err != nil {
			return nil, err
		}
		var resp struct {
			Total     *int               `json:"total_count"`
			CheckRuns []release.CheckRun `json:"check_runs"`
		}
		if err := json.Unmarshal(b, &resp); err != nil {
			return nil, err
		}
		if resp.Total == nil || *resp.Total < 0 {
			return nil, errors.New("the response has no usable total_count")
		}
		if *resp.Total == 0 { // a complete, empty listing: CI has not run on this commit, which CheckCI refuses
			return nil, nil
		}
		for _, r := range resp.CheckRuns {
			if !seen[r.ID] {
				seen[r.ID] = true
			}
			all = append(all, r)
		}
		switch {
		case len(seen) >= *resp.Total:
			return all, nil
		case len(resp.CheckRuns) == 0:
			return nil, fmt.Errorf("truncated listing: %d of %d check runs arrived before an empty page", len(seen), *resp.Total)
		}
	}
	return nil, errors.New("more than 50 pages of check runs")
}

// tagRefs lists the tag in the release repository: the object the tag name points at (the tag object when it is
// annotated) and the commit it leads to.
func tagRefs(repo, remote, tag string) (object, commit string, err error) {
	out, err := git(repo, "ls-remote", remote, "refs/tags/"+tag, "refs/tags/"+tag+"^{}")
	if err != nil {
		return "", "", op(err)
	}
	var peeled string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		switch f[1] {
		case "refs/tags/" + tag:
			object = f[0]
		case "refs/tags/" + tag + "^{}":
			peeled = f[0]
		}
	}
	if object == "" {
		return "", "", fmt.Errorf("tag %s does not exist in %s", tag, remote)
	}
	if peeled == "" {
		peeled = object // a lightweight tag points at the commit itself
	}
	return object, peeled, nil
}

// verifyTag fetches exactly the tag object that was listed (object) and has git verify its signature against
// o.Signers (docs/allowed_signers): a lightweight tag has no signature, a signature by a key git does not trust fails, and a tag
// that was swapped after the listing is not the object that was listed. The signed object must lead to commit x.
// With keyless (the release is at or above the cutover) the tag carries no signature and none is checked: it must
// still be annotated, unchanged between listing and fetching, and lead to x. With tagSignedFrom (at or above the
// signed-from record, ADR 0199) it must also be SSH-signed by the release key, principal releaseSigner, and no other
// key in o.Signers counts: the old key stays in the file for old tags only.
func verifyTag(o Options, tag, object, x string, mode tagMode) error {
	keyless := mode != tagSigned
	ref := "refs/mash/release-check/tags/" + tag
	if _, err := git(o.Repo, "fetch", "-q", o.Remote, "+refs/tags/"+tag+":"+ref); err != nil {
		return op(err)
	}
	if got, err := git(o.Repo, "rev-parse", ref); err != nil || got != object {
		return fmt.Errorf("tag %s changed between listing and fetching it (listed %s, fetched %s %v)", tag, object, got, err)
	}
	if kind, err := git(o.Repo, "cat-file", "-t", object); err != nil || kind != "tag" {
		if keyless {
			return fmt.Errorf("tag %s is a %q, not an annotated tag (%v)", tag, kind, err)
		}
		return fmt.Errorf("tag %s is a %q, not an annotated tag, so it has no signature (%v)", tag, kind, err)
	}
	if c, err := git(o.Repo, "rev-parse", object+"^{commit}"); err != nil || c != x {
		return fmt.Errorf("the tag object %s leads to %s, not the candidate %s (%v)", object, c, x, err)
	}
	if mode == tagUnsigned {
		return nil
	}
	// allowedSignersFile governs SSH signatures only: git would verify a PGP or X.509 signature with this machine's
	// own keyrings, so only an SSH-signed tag is let through to verify-tag (codex H1 on #24).
	body, err := git(o.Repo, "cat-file", "tag", object)
	if err != nil {
		return op(err)
	}
	if !strings.Contains(body, "\n-----BEGIN SSH SIGNATURE-----\n") || strings.Contains(body, "-----BEGIN PGP SIGNATURE-----") ||
		strings.Contains(body, "-----BEGIN SIGNED MESSAGE-----") {
		return fmt.Errorf("tag %s has no valid signature from a trusted key: it is not SSH-signed, and only docs/allowed_signers' SSH keys sign releases", tag)
	}
	signers := o.Signers
	if mode == tagSignedFrom {
		fp := o.ReleaseKeyFingerprint
		if fp == "" {
			fp = releaseKeyFingerprint
		}
		f, err := releaseSignersFile(o.Signers, fp)
		if err != nil {
			return err
		}
		defer os.Remove(f)
		signers = f
	}
	if _, err := git(o.Repo, "-c", "gpg.ssh.allowedSignersFile="+signers, "verify-tag", object); err != nil {
		if mode == tagSignedFrom {
			return fmt.Errorf("tag %s is not signed by the release key: at or above signed-from only the %s key signs (%w)", tag, releaseSigner, err)
		}
		return fmt.Errorf("tag %s has no valid signature from a trusted key: %w", tag, err)
	}
	return nil
}

// tagMode is what the tag of a release must be: signed by a trusted key (below the cutover), annotated and unsigned
// (from the cutover), or annotated and signed by the release key (from signed-from, which is also keyless for the sums).
type tagMode int

const (
	tagSigned tagMode = iota
	tagUnsigned
	tagSignedFrom
)

// releaseSigner is the principal in docs/allowed_signers whose key signs the tags at or above signed-from.
const releaseSigner = "mash-release"

// releaseKeyFingerprint is the SHA256 fingerprint (as ssh-keygen -l prints it) of the one key that signs the tags at or
// above signed-from. releaseSignersFile refuses a mash-release line holding any other key.
const releaseKeyFingerprint = "SHA256:AtXzPvoOLeTfX05xeum8jJl6fvlmIB+BIFlun7qhQzA"

// keyFingerprint is the SHA256 fingerprint of the public key on an allowed_signers line: the field after the key type
// is the base64 key blob, hashed as ssh-keygen -l does.
func keyFingerprint(line string) (string, error) {
	f := strings.Fields(line)
	for i, w := range f {
		if strings.HasPrefix(w, "ssh-") || strings.HasPrefix(w, "sk-ssh-") || strings.HasPrefix(w, "ecdsa-") {
			if i+1 >= len(f) {
				break
			}
			blob, err := base64.StdEncoding.DecodeString(f[i+1])
			if err != nil {
				return "", fmt.Errorf("the key is not base64: %v", err)
			}
			sum := sha256.Sum256(blob)
			return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), nil
		}
	}
	return "", fmt.Errorf("no public key on the line")
}

// releaseSignersFile writes a temporary allowed-signers file holding only the releaseSigner line of signers, and returns
// its path; the caller removes it. Exactly one such line is required, and its key must have fingerprint fp: anything
// else fails closed.
func releaseSignersFile(signers, fp string) (string, error) {
	b, err := os.ReadFile(signers)
	if err != nil {
		return "", op(err)
	}
	var keep []string
	for _, ln := range strings.Split(string(b), "\n") {
		if f := strings.Fields(ln); len(f) > 0 && f[0] == releaseSigner {
			keep = append(keep, ln)
		}
	}
	if len(keep) == 0 {
		return "", fmt.Errorf("%s has no %s line, so no tag at or above signed-from can be verified", signers, releaseSigner)
	}
	if len(keep) != 1 {
		return "", fmt.Errorf("%s has %d %s lines, it must have exactly one", signers, len(keep), releaseSigner)
	}
	got, err := keyFingerprint(keep[0])
	if err != nil || got != fp {
		return "", fmt.Errorf("the %s key in %s is %q (%v), not the release key %s", releaseSigner, signers, got, err, fp)
	}
	f, err := os.CreateTemp(os.TempDir(), "mash-release-signers-*")
	if err != nil {
		return "", op(err)
	}
	_, werr := f.WriteString(strings.Join(keep, "\n") + "\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(f.Name())
		return "", op(werr)
	}
	return f.Name(), nil
}

// checkAssets verifies the draft release for v<version> belongs to X: the tag is annotated, signed by a trusted key and
// points at X (and still does after the assets were read), and the release carries exactly the nine binaries and
// SHA256SUMS, each equal to our own fresh build of X for that target. A published release is held to the binaries and
// toolchain X declares instead (asPublished).
func checkAssets(ctx context.Context, o Options) error { return checkAssetsRecord(ctx, o, nil) }

// checkAssetsRecord is checkAssets that also leaves what it established in rec (when not nil), for publish to bind to.
func checkAssetsRecord(ctx context.Context, o Options, rec *gateRecord) error {
	if rec != nil {
		*rec = gateRecord{} // only a gate that passes in full leaves a record
	}
	if err := o.defaults(); err != nil {
		return err
	}
	x, err := git(o.Repo, "rev-parse", "--verify", o.X+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolving %s: %w", o.X, err)
	}
	r := &report{out: o.Out}
	tag := "v" + o.Version
	cutover, kl, kerr := cutoverMode(o, x, tag)
	mode, sfrom := tagSigned, ""
	if kerr == nil { // the signed-from record is read whatever the version, so a malformed one fails closed everywhere
		var ok bool
		if sfrom, ok, kerr = signedFromAt(o, x); kerr == nil && kl {
			mode = tagUnsigned
			if t, _ := parseSemver(tag); ok && !semverLess(t, mustSemver(sfrom)) {
				mode = tagSignedFrom
			}
		}
	}
	if !r.step("the release cutover record at X", kerr) {
		return r.result("release " + tag + " assets")
	}
	tagObj, c, terr := tagRefs(o.Repo, o.Remote, tag)
	if terr != nil {
		r.step("tag "+tag+" exists in the release repository", terr)
	} else if c != x {
		r.step("tag "+tag+" points at the candidate", fmt.Errorf("it points at %s, not %s", c, x))
	} else {
		r.step("tag "+tag+" points at the candidate", nil)
	}
	if terr == nil {
		if o.afterTagList != nil {
			o.afterTagList()
		}
		switch mode {
		case tagSignedFrom:
			r.step("tag "+tag+" is annotated, SSH-signed by the release key "+releaseSigner+" and at X (signed-from "+sfrom+")", verifyTag(o, tag, tagObj, x, mode))
		case tagUnsigned:
			r.step("tag "+tag+" is annotated and at X (keyless: no signature, trust is the tag rulesets, cutover "+cutover+")", verifyTag(o, tag, tagObj, x, mode))
		default:
			r.step("tag "+tag+" is signed by a trusted key", verifyTag(o, tag, tagObj, x, mode))
		}
	}

	// A published release is held to its own toolchain and asset set, a candidate's draft to ours (published.go).
	restore, published, aerr := asPublished(o, x, tag)
	defer restore()
	if aerr != nil {
		r.step("the published release's toolchain and asset set are read from X", op(aerr))
		return r.result("release " + tag + " assets")
	}
	// Our own build of X for every target.
	hashes := map[release.Binary]string{}
	var berrs []error
	for _, t := range release.Binaries() {
		h, err := buildFresh(ctx, o, x, t.Program, t.GOOS, t.GOARCH, "")
		if err != nil {
			berrs = append(berrs, fmt.Errorf("%s %s/%s: %w", t.Program, t.GOOS, t.GOARCH, err))
			continue
		}
		hashes[t] = h
	}
	buildOK := r.step("fresh build of X for every target", errors.Join(berrs...))
	b, err := gh(o, "release", "view", tag, "--repo", o.GHRepo, "--json", "assets,isDraft")
	if !r.step("the release exists", op(err)) {
		return r.result("release " + tag + " assets")
	}
	var resp struct {
		IsDraft *bool `json:"isDraft"`
		Assets  []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		return gateError{fmt.Errorf("could not read the release's assets: %w", err)}
	}
	if resp.IsDraft == nil { // absent or null says neither: it must not read as published
		return gateError{fmt.Errorf("could not decide release %s assets: the read of its assets does not say whether it is published (isDraft is absent or null); run it again", tag)}
	}
	if published == *resp.IsDraft { // what we built to was chosen by the first read: the two must agree (published.go)
		return gateError{fmt.Errorf("could not decide release %s assets: the two reads of whether it is published do not agree (the first failed, or it changed during the gate); run it again", tag)}
	}
	if *resp.IsDraft { // a published release is re-verified with its own toolchain
		r.step(ourToolchainStep, ourToolchain(o, x))
	}
	// The notes: prose first, a compare link, no commit list, no placeholder; judged only above the cutover (notes.go).
	// From 0.5.7 a draft's body is docs/release-notes/<version>.md at X.
	r.step(releaseBodyStepName(o.Version, *resp.IsDraft), releaseBodyReads(o, x, tag, *resp.IsDraft))
	have := map[string]string{}
	for _, a := range resp.Assets {
		have[a.Name] = a.Digest
	}
	if o.afterAssets != nil {
		o.afterAssets()
	}
	// The tag must still be the verified object, leading to the same commit: it can be moved while we read.
	if terr == nil {
		obj, c, err := tagRefs(o.Repo, o.Remote, tag)
		switch {
		case err != nil: // keeps its classification: a lookup that failed is not a moved tag
			r.step("tag "+tag+" still is the verified object", err)
		case c != x || obj != tagObj:
			r.step("tag "+tag+" still is the verified object", fmt.Errorf("now %q -> %q", obj, c))
		}
	}
	r.step("the two release scripts are the repository's own files at X, byte for byte", scriptsAtX(o, x, have))
	if buildOK {
		if r.step("the release carries exactly our build of X", release.CheckAssets(o.Version, have, hashes, kl)) && terr == nil && r.ok() {
			// Not skippable: no flag reaches past it. Only a release whose tag, assets and builds all passed is signed.
			// Attestations, SBOMs and the build provenance are verified first, so no maintainer signature is ever made over
			// assets the gate rejected. They also cover a resumed or hand-made draft that release.yml's attest job never
			// saw, including one that already carries a verifying SHA256SUMS.sig.
			r.step("build provenance is attested for every binary", verifyAttestations(o, tag, x))
			if r.ok() {
				r.step("every binary has an attested CycloneDX SBOM and build provenance that verifies", verifySupplyChain(o, tag, x))
			}
			// The signature is made (or an attached one verified) only after all of the above passed.
			// A keyless release has none: its SHA256SUMS is an attested subject instead.
			if r.ok() {
				if kl {
					r.step("SHA256SUMS is checked against our builds, and its attestation verifies (keyless: no SHA256SUMS.sig)", signedSums(o, tag, x, *resp.IsDraft, true, have, hashes, rec))
				} else {
					r.step("SHA256SUMS is checked against our builds, and signed by a release signer", signedSums(o, tag, x, *resp.IsDraft, false, have, hashes, rec))
				}
			}
		}
	}
	return r.result("release " + tag + " assets")
}

// scriptsAtX holds the release's scripts (two, or three up to 0.5.9) to scripts/<name> as X carries it (release.CheckScripts).
func scriptsAtX(o Options, x string, have map[string]string) error {
	content := map[string][]byte{}
	for _, n := range release.ScriptNamesFor(o.Version) {
		if b, err := gitBytes(o.Repo, "show", x+":scripts/"+n); err == nil {
			content[n] = b
		}
	}
	return release.CheckScripts(o.Version, have, content)
}

// downloadPrevious fetches the release's binary for this host into dir with gh; a failure is the gate's, not the candidate's.
func downloadPrevious(o Options, tag, dir string) (string, error) {
	asset := "mash-" + runtime.GOOS + "-" + runtime.GOARCH
	if _, err := gh(o, "release", "download", tag, "--repo", o.GHRepo, "-p", asset, "-D", dir); err != nil {
		return "", op(err)
	}
	p := filepath.Join(dir, asset)
	if _, err := os.Stat(p); err != nil {
		return "", op(fmt.Errorf("release %s has no %s: %w", tag, asset, err))
	}
	return p, nil
}

// sample hook inputs, as Claude Code sends them on stdin.
var hookInputs = map[string]string{
	"PostToolUse":      `{"hook_event_name":"PostToolUse","session_id":"s","cwd":"/","tool_name":"Bash","tool_input":{"command":"true"},"tool_response":{}}`,
	"UserPromptSubmit": `{"hook_event_name":"UserPromptSubmit","session_id":"s","cwd":"/","prompt":"hello"}`,
}

// remoteTags lists the release repository's v* tags, not the checkout's: the release procedure fetches main only.
func remoteTags(o Options) ([]string, error) {
	listing, err := git(o.Repo, "ls-remote", "--tags", "--refs", o.Remote, "v*")
	if err != nil {
		return nil, op(err)
	}
	var tags []string
	for _, line := range strings.Split(listing, "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.HasPrefix(f[1], "refs/tags/") {
			tags = append(tags, strings.TrimPrefix(f[1], "refs/tags/"))
		}
	}
	return tags, nil
}

// skippedReleases is where a candidate records the earlier tags that were never published, one `vX.Y.Z reason` per line
// (# comments allowed; a line without a reason does not count); the file is read at X, so a skip is reviewed on main like any other change.
const skippedReleases = "docs/skipped-releases.txt"

// cutoverFile is where the repository records the first version released keyless: at X it holds one line, a version
// vMAJOR.MINOR.PATCH (blank lines and # comments allowed). A version below it keeps the SSH-signed tag and
// SHA256SUMS.sig; at or above it the tag is annotated and unsigned, there is no SHA256SUMS.sig, and SHA256SUMS is an
// attested subject. A file that is absent means no cutover.
const cutoverFile = "docs/release-cutover"

// cutoverAt is the cutover version recorded at x (ok false when X has no cutoverFile). The file must hold exactly one
// version line; anything else is an error, so a malformed record fails closed.
func cutoverAt(o Options, x string) (version string, ok bool, err error) {
	body, has, err := fileAt(o.Repo, x, cutoverFile)
	if err != nil {
		return "", false, err
	}
	if !has {
		return "", false, nil
	}
	var lines []string
	for _, ln := range strings.Split(body, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" && !strings.HasPrefix(ln, "#") && !isSignedFromLine(ln) {
			lines = append(lines, ln)
		}
	}
	if len(lines) != 1 {
		return "", false, fmt.Errorf("%s at %s must hold exactly one version line, it has %d", cutoverFile, x, len(lines))
	}
	if _, ok := parseSemver(lines[0]); !ok {
		return "", false, fmt.Errorf("%s at %s: %q is not a version vMAJOR.MINOR.PATCH", cutoverFile, x, lines[0])
	}
	return lines[0], true, nil
}

func isSignedFromLine(ln string) bool {
	f := strings.Fields(ln)
	return len(f) > 0 && f[0] == "signed-from"
}

func mustSemver(v string) [3]int { s, _ := parseSemver(v); return s }

// signedFromAt is the signed-from version recorded at x (ok false when the file has none, or is absent): the first
// version whose tag must be SSH-signed by the release key (ADR 0199). Besides the one cutover line the file may hold at
// most one `signed-from vN.N.N` line, at or above the cutover; anything else is an error, so a malformed record fails closed.
func signedFromAt(o Options, x string) (version string, ok bool, err error) {
	cutover, has, err := cutoverAt(o, x) // also refuses an unknown line
	if err != nil || !has {
		return "", false, err
	}
	body, _, err := fileAt(o.Repo, x, cutoverFile)
	if err != nil {
		return "", false, err
	}
	for _, ln := range strings.Split(body, "\n") {
		if ln = strings.TrimSpace(ln); !isSignedFromLine(ln) {
			continue
		}
		f := strings.Fields(ln)
		if len(f) != 2 {
			return "", false, fmt.Errorf("%s at %s: %q is not `signed-from vMAJOR.MINOR.PATCH`", cutoverFile, x, ln)
		}
		if _, good := parseSemver(f[1]); !good {
			return "", false, fmt.Errorf("%s at %s: %q is not `signed-from vMAJOR.MINOR.PATCH`", cutoverFile, x, ln)
		}
		if ok {
			return "", false, fmt.Errorf("%s at %s holds more than one signed-from line", cutoverFile, x)
		}
		version, ok = f[1], true
	}
	if ok && semverLess(mustSemver(version), mustSemver(cutover)) {
		return "", false, fmt.Errorf("%s at %s: signed-from %s is below the cutover %s", cutoverFile, x, version, cutover)
	}
	return version, ok, nil
}

// cutoverMode is the cutover version recorded at x and whether tag is at or above it (keyless). It also validates the
// signed-from record at x with signedFromAt, so every pre-tag caller fails closed on a malformed one before a tag is pushed.
func cutoverMode(o Options, x, tag string) (cutover string, keyless bool, err error) {
	cutover, ok, err := cutoverAt(o, x)
	if err != nil || !ok {
		return "", false, err
	}
	if _, _, err := signedFromAt(o, x); err != nil {
		return "", false, err
	}
	c, _ := parseSemver(cutover) // cutoverAt vouched for it
	t, ok := parseSemver(tag)
	if !ok {
		return "", false, fmt.Errorf("%q is not a release tag vMAJOR.MINOR.PATCH, so it cannot be held to the cutover %s", tag, cutover)
	}
	return cutover, !semverLess(t, c), nil
}

// keyless is whether tag is released keyless: x records a cutover and tag is at or above it.
func keyless(o Options, x, tag string) (bool, error) {
	_, kl, err := cutoverMode(o, x, tag)
	return kl, err
}

type releaseRow struct {
	TagName string `json:"tagName"`
	IsDraft bool   `json:"isDraft"`
}

// listReleases is `gh release list` of the release repository: every release, drafts included.
func listReleases(o Options) ([]releaseRow, error) {
	out, err := gh(o, "release", "list", "--repo", o.GHRepo, "--limit", "1000", "--json", "tagName,isDraft")
	if err != nil {
		return nil, op(err)
	}
	var releases []releaseRow
	if err := json.Unmarshal(out, &releases); err != nil {
		return nil, op(fmt.Errorf("reading gh release list: %w", err))
	}
	return releases, nil
}

// aboveLatestPublished is ordering rule (b): v<version> is refused unless <version> is strictly above the latest
// published (non-draft) release. Rule (a), no lower tag left unpublished, is earlierReleases.
func aboveLatestPublished(o Options) error {
	releases, err := listReleases(o)
	if err != nil {
		return err
	}
	return orderAbove(o.Version, releases)
}

// orderAbove is the pure part of rule (b). Non-semver tags are not releases here.
func orderAbove(version string, releases []releaseRow) error {
	cur, ok := parseSemver("v" + version)
	if !ok {
		return fmt.Errorf("version %q is not N.N.N", version)
	}
	var latest [3]int
	var latestTag string
	for _, r := range releases {
		v, ok := parseSemver(r.TagName)
		if r.IsDraft || !ok {
			continue
		}
		if latestTag == "" || semverLess(latest, v) {
			latest, latestTag = v, r.TagName
		}
	}
	if latestTag != "" && !semverLess(latest, cur) {
		return fmt.Errorf("v%s is not above the latest published release %s", version, latestTag)
	}
	return nil
}

// skippedAt reads skippedReleases at x: the tags recorded with a reason, and the tags whose line has none (those do not
// count as skipped). A file that is absent records nothing.
func skippedAt(o Options, x string) (skipped map[string]bool, noReason []string, err error) {
	body, has, err := fileAt(o.Repo, x, skippedReleases)
	if err != nil || !has {
		return map[string]bool{}, nil, err
	}
	skipped, noReason = release.ParseSkipped(body)
	return skipped, noReason, nil
}

// previousPublished is the previous release of the candidate: the highest vN.N.N tag below o.Version that is not recorded
// in skippedReleases at x, since a tag that was never published has no binary to download or compare with.
func previousPublished(o Options, x string, tags []string) (string, bool, error) {
	skipped, _, err := skippedAt(o, x)
	if err != nil {
		return "", false, err
	}
	var kept []string
	for _, t := range tags {
		if !skipped[t] {
			kept = append(kept, t)
		}
	}
	prev, ok := release.PreviousTag(kept, o.Version)
	return prev, ok, nil
}

// pluginPins is the file that names the release the plugin downloads; step 8 of docs/release.md writes it.
const pluginPins = "plugin/scripts/mash.pins"

// pinsVersion is the launcher's own reading of pluginPins (plugin/scripts/mash): the first line that is exactly
// version=<N...>. A line it would not read pins nothing.
var pinsVersion = regexp.MustCompile(`(?m)^version=([0-9][0-9A-Za-z.+-]*)$`)

// pinsNamePrevious refuses a release unless pluginPins at x names the newest release before it (issue #2680: 0.6.4 was
// published and never pinned). The tags are this clone's and the remote's together, so a clone that misses one does not
// pass on an older one; a remote that cannot be read is an error. It returns that release, "" when it found none.
func pinsNamePrevious(o Options, x string) (string, error) {
	listing, err := git(o.Repo, "tag", "-l", "v*")
	if err != nil {
		return "", op(err)
	}
	remote, err := remoteTags(o)
	if err != nil {
		return "", err // never compare with the clone's tags alone: it may miss the newest
	}
	prev, ok, err := previousPublished(o, x, append(strings.Fields(listing), remote...))
	if err != nil || !ok {
		return "", err // no earlier release: nothing to pin
	}
	body, _, err := fileAt(o.Repo, x, pluginPins)
	if err != nil {
		return prev, err
	}
	named := "no release"
	if found := pinsVersion.FindStringSubmatch(body); found != nil {
		named = "v" + found[1]
	}
	if named != prev {
		return prev, fmt.Errorf("%s names %s, and it should name %s, the newest release tag before v%s: run docs/release.md step 8 (pin the plugin) for %s", pluginPins, named, prev, o.Version, prev)
	}
	for _, t := range release.Targets { // the launcher refuses to download an asset it has no checksum for
		asset := "mash-" + t.GOOS + "-" + t.GOARCH
		if !regexp.MustCompile(`(?m)^[0-9a-f]{64}  ` + asset + `$`).MatchString(body) {
			return prev, fmt.Errorf("%s has no checksum for %s of %s: run docs/release.md step 8 (pin the plugin) for %s", pluginPins, asset, prev, prev)
		}
	}
	return prev, nil
}

// earlierReleases refuses a release while any earlier vN.N.N tag of the release repository has a release that is a
// draft or missing (v0.2.8 and v0.2.9 were tagged and never published, and v0.2.10 shipped) unless X's skippedReleases
// lists it with a reason. A published tag must not be skipped. Pre-release and non-semver tags are not releases; every offender is named.
func earlierReleases(o Options, x string) error {
	tags, err := remoteTags(o)
	if err != nil {
		return err
	}
	cur, ok := parseSemver("v" + o.Version)
	if !ok {
		return fmt.Errorf("version %q is not N.N.N", o.Version)
	}
	var earlier []string
	for _, t := range tags {
		if v, ok := parseSemver(t); ok && semverLess(v, cur) {
			earlier = append(earlier, t)
		}
	}
	if len(earlier) == 0 {
		return nil
	}
	skipped, noReason, err := skippedAt(o, x)
	if err != nil {
		return err
	}
	releases, err := listReleases(o)
	if err != nil {
		return err
	}
	published := map[string]bool{}
	for _, r := range releases {
		published[r.TagName] = !r.IsDraft
	}
	sort.Slice(earlier, func(i, j int) bool {
		a, _ := parseSemver(earlier[i])
		b, _ := parseSemver(earlier[j])
		return semverLess(a, b)
	})
	var bad, stale []string
	for _, t := range earlier {
		if published[t] && skipped[t] {
			stale = append(stale, t)
		}
		if !published[t] && !skipped[t] {
			state := "has no release"
			if _, drafted := published[t]; drafted {
				state = "is a draft"
			}
			if slices.Contains(noReason, t) {
				state += " and its line in " + skippedReleases + " is missing its reason"
			}
			bad = append(bad, t+" "+state)
		}
	}
	var problems []error
	if len(bad) > 0 {
		problems = append(problems, fmt.Errorf("earlier tags are not released: %s: publish it with scripts/release-check publish <version> <X> for that release, or record it in %s with a reason", strings.Join(bad, ", "), skippedReleases))
	}
	if len(stale) > 0 {
		problems = append(problems, fmt.Errorf("remove published tags from %s: %s", skippedReleases, strings.Join(stale, ", ")))
	}
	return errors.Join(problems...)
}

// pluginCompat runs the plugin of X (its hooks.json and .mcp.json as committed) against the candidate's binary and the
// previous release's, since an installed plugin at N runs against mash N and N-1 (see runPluginAgainst), and the
// previous release's plugin against the candidate's binary, since Claude Code updates an installed plugin only when
// its version changes, so users run an older plugin with a newer mash. No previous release: only the candidate.
func pluginCompat(ctx context.Context, o Options, x string, b *binaries) error {
	tags, err := remoteTags(o)
	if err != nil {
		return err
	}
	// The previous release is the previous published one: a tag in skippedReleases is passed over.
	prev, hasPrev, err := previousPublished(o, x, tags)
	if err != nil {
		return err
	}
	b.prevTag, b.hasPrev = prev, hasPrev
	hooks, herr := git(o.Repo, "show", x+":"+release.PluginHooks)
	if herr != nil {
		return fmt.Errorf("%s is missing at the candidate: %w", release.PluginHooks, herr)
	}
	cmds, err := release.HookCommands([]byte(hooks))
	if err != nil {
		return err
	}
	if err := release.CheckHookMatchers(cmds); err != nil {
		return err
	}
	mcp, merr := git(o.Repo, "show", x+":"+release.PluginMCP)
	if merr != nil {
		return fmt.Errorf("%s is missing at the candidate: %w", release.PluginMCP, merr)
	}
	mcpCmd, mcpArgs, mcpEnv, err := release.MCPServer([]byte(mcp))
	if err != nil {
		return err
	}
	if !release.AcceptedMCPCommand(mcpCmd) { // the plugin interface: bare mash, or the plugin's launcher script
		return fmt.Errorf("%s launches %q, not mash or %s: the plugin cannot be checked against a mash binary", release.PluginMCP, mcpCmd, release.LauncherCommand)
	}
	b.mcpArgs, b.mcpEnv = mcpArgs, mcpEnv
	spec := &serveSpec{Args: mcpArgs, Env: mcpEnv}

	work, err := os.MkdirTemp("", "release-check-prev-")
	if err != nil {
		return op(err)
	}
	b.work = work
	// A plugin that runs the launcher needs its own files: the plugin directory at the candidate commit.
	var candRoot string
	if needsPluginRoot(cmds, mcpCmd) {
		if candRoot, err = materializePlugin(o.Repo, x, filepath.Join(work, "cand-plugin")); err != nil {
			return err
		}
		if release.IsLauncherCommand(mcpCmd) {
			spec.Root = candRoot
			b.mcpRoot = candRoot
		}
	}

	// The candidate, built for this host the way reproducible() builds it.
	cdir := filepath.Join(work, "cand")
	if err := os.MkdirAll(cdir, 0o755); err != nil {
		return op(err)
	}
	var cgot string
	if o.candBinary != nil {
		cgot, err = o.candBinary(ctx, cdir)
	} else {
		cgot = filepath.Join(cdir, "built")
		_, err = buildFresh(ctx, o, x, "mash", "", "", cgot)
	}
	if err != nil {
		return err // a build failure is reported as reproducible() reports it
	}
	cbin, err := stageMash(work, "cand-bin", cgot)
	if err != nil {
		return err
	}
	b.cand = cbin
	problems := runPluginAgainst(ctx, cbin, "the candidate", true, false, cmds, spec, candRoot)

	if !hasPrev {
		fmt.Fprintf(o.Out, "note  no previous release below v%s: nothing more to run the plugin against\n", o.Version)
		return errors.Join(problems...)
	}
	pp, pspec, err := previousPluginAgainst(ctx, o, work, prev, cbin)
	b.prevSpec = pspec
	if err != nil {
		return err
	}
	problems = append(problems, pp...)
	dl := o.prevBinary
	if dl == nil {
		dl = func(_ context.Context, tag, dir string) (string, error) { return downloadPrevious(o, tag, dir) }
	}
	dlDir := filepath.Join(work, "dl")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		return op(err)
	}
	got, err := dl(ctx, prev, dlDir)
	if err != nil {
		b.prevErr = err
		return op(err)
	}
	bin, err := stageMash(work, "prev-bin", got)
	if err != nil {
		return err
	}
	b.prev = bin
	fmt.Fprintf(o.Out, "note  running the plugin against the previous release %s\n", prev)
	problems = append(problems, runPluginAgainst(ctx, bin, "the previous release "+prev, false, release.TagBelow(prev, release.HookSince), cmds, spec, candRoot)...)
	return errors.Join(problems...)
}

// previousPluginAgainst runs the previous release's plugin (hooks.json and .mcp.json at its tag) against the candidate's
// binary cbin, as strictly as the candidate's own plugin. What cannot be run is a note, not a finding: a shipped plugin
// cannot be fixed (a release before hooks has no hooks.json; an unreadable file, or a server that is not mash, is
// skipped). An error is the gate's. The serve spec it read is returned (nil when it could not be read), for the latency
// step to launch the candidate's serve as that plugin does.
func previousPluginAgainst(ctx context.Context, o Options, work, prev, cbin string) ([]error, *serveSpec, error) {
	ref, err := fetchPrevTag(o, prev)
	if err != nil {
		return nil, nil, err
	}
	rev := ref + "^{commit}"
	label := "the candidate, run by the previous release's plugin (" + prev + ")"
	note := func(format string, a ...any) {
		fmt.Fprintf(o.Out, "note  the previous release's plugin ("+prev+"): "+format+"\n", a...)
	}
	var cmds []release.HookCommand
	hooks, ok, err := fileAt(o.Repo, rev, release.PluginHooks)
	switch {
	case err != nil:
		return nil, nil, err
	case !ok:
		note("%s is absent (a release before hooks): running only its MCP server", release.PluginHooks)
	default:
		if cmds, err = release.HookCommands([]byte(hooks)); err != nil {
			note("%v: not running its hooks", err)
			cmds = nil
		}
	}
	var spec *serveSpec
	mcp, ok, err := fileAt(o.Repo, rev, release.PluginMCP)
	switch {
	case err != nil:
		return nil, nil, err
	case !ok:
		note("%s is absent: not running its MCP server", release.PluginMCP)
	default:
		cmd, args, env, merr := release.MCPServer([]byte(mcp))
		switch {
		case merr != nil:
			note("%v: not running its MCP server", merr)
		case !release.AcceptedMCPCommand(cmd):
			note("%s launches %q, not mash or %s: not running its MCP server", release.PluginMCP, cmd, release.LauncherCommand)
		default:
			spec = &serveSpec{Args: args, Env: env}
			if release.IsLauncherCommand(cmd) {
				if spec.Root, err = materializePlugin(o.Repo, rev, filepath.Join(work, "prev-plugin")); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	root := spec.rootOrEmpty()
	if root == "" && needsPluginRoot(cmds, "mash") {
		if root, err = materializePlugin(o.Repo, rev, filepath.Join(work, "prev-plugin")); err != nil {
			return nil, nil, err
		}
	}
	if len(cmds) == 0 && spec == nil {
		note("nothing to run against the candidate")
		return nil, spec, nil
	}
	fmt.Fprintf(o.Out, "note  running the previous release's plugin (%s) against the candidate\n", prev)
	return runPluginAgainst(ctx, cbin, label, true, false, cmds, spec, root), spec, nil
}

// binaries are the staged mash binaries (named mash in their own directories) the plugin step builds and downloads, and
// what the latency step reads from the plugin's .mcp.json; both steps share them so neither is built twice.
type binaries struct {
	work    string // removed by close, unless a step that used it failed
	failed  bool
	cand    string // the candidate's binary; empty until built
	prev    string // the previous release's binary; empty when there is none or it was not fetched
	prevTag string
	hasPrev bool  // a previous release exists, whether or not its binary was fetched
	prevErr error // why its binary was not fetched, when the download failed: the latency step has no baseline because of it (#1505)
	mcpArgs []string
	mcpEnv  map[string]string
	mcpRoot string // the candidate's plugin directory when its MCP command is the launcher; empty otherwise
	// prevSpec is how the previous release's plugin launches serve (its .mcp.json at its tag); nil when there is no
	// previous release or its .mcp.json could not be read (the plugin step said why).
	prevSpec *serveSpec
}

// used records the outcome of a step that used the work folder.
func (b *binaries) used(ok bool) { b.failed = b.failed || !ok }

// close removes the work folder when every step that used it passed. After a failure it is kept, to be looked at, and
// its path is printed.
func (b *binaries) close(out io.Writer) {
	switch {
	case b.work == "":
	case b.failed:
		fmt.Fprintf(out, "note  the previous-release check's work folder is kept: %s\n", b.work)
	default:
		if err := os.RemoveAll(b.work); err != nil {
			fmt.Fprintf(out, "note  the previous-release check's work folder %s could not be removed: %v\n", b.work, err)
		}
	}
}

// stageMash copies the binary at src to work/dir/mash, the name the plugin's commands find on PATH.
func stageMash(work, dir, src string) (string, error) {
	b, err := os.ReadFile(src)
	if err != nil {
		return "", op(err)
	}
	d := filepath.Join(work, dir)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return "", op(err)
	}
	bin := filepath.Join(d, "mash")
	// No process is forked while bin is open for writing: a child would hold the descriptor until its own exec, and
	// running bin would fail with "text file busy" (golang/go#22315).
	syscall.ForkLock.RLock()
	err = os.WriteFile(bin, b, 0o755)
	syscall.ForkLock.RUnlock()
	if err != nil {
		return "", op(err)
	}
	return bin, nil
}

// runPluginAgainst runs every hook command and the MCP command against bin (named mash, alone on PATH). Every hook
// command must exit 0 with empty stdout and leave the hook log empty, since the shipped hook command swallows `mash
// hook`'s failures into it; noHook (a release older than release.HookSince) may log `unknown command "hook"` and nothing
// else. strict (the candidate) also demands that `mash hook` itself exits 0 with nothing on either stream. The MCP
// command must answer an MCP initialize (mcpHandshake), launched with the plugin's env block; a nil mcp runs no MCP command. A failure to start anything is an op error, alone.
func runPluginAgainst(ctx context.Context, bin, label string, strict, noHook bool, hooks []release.HookCommand, mcp *serveSpec, pluginRoot string) []error {
	home, err := os.MkdirTemp("", "release-check-home-")
	if err != nil {
		return []error{op(err)}
	}
	defer os.RemoveAll(home)
	state := filepath.Join(home, "state")
	env := []string{"PATH=" + filepath.Dir(bin) + ":/usr/bin:/bin", "HOME=" + home, "XDG_STATE_HOME=" + state}
	if pluginRoot != "" { // the launcher form: Claude Code sets CLAUDE_PLUGIN_ROOT, and the gate points the launcher at the binary under test
		env = append(env, "CLAUDE_PLUGIN_ROOT="+pluginRoot, "MASH_BIN="+bin)
	}
	logPath := filepath.Join(state, "mash", "hook.log")
	var problems []error
	for _, h := range hooks {
		stdout, stderr, code, err := runBounded(ctx, "sh", []string{"-c", h.Command}, env, hookInputs[h.Event])
		if err != nil {
			return []error{op(err)}
		}
		if code != 0 || stdout != "" {
			problems = append(problems, fmt.Errorf("the %s hook %q ran against %s exits %d with stdout %q (stderr %q): it must exit 0 and print nothing", h.Event, h.Command, label, code, stdout, stderr))
		}
		log, _ := os.ReadFile(logPath)
		os.Remove(logPath)
		if len(log) != 0 && !(noHook && onlyUnknownHook(string(log))) {
			problems = append(problems, fmt.Errorf("the %s hook %q ran against %s left %q in its hook log: `mash hook` must not fail", h.Event, h.Command, label, log))
		}
		if strict && release.IsMashHook(h.Command) { // not the launcher's other subcommands (SessionStart __prefetch)
			stdout, stderr, code, err := runBounded(ctx, bin, []string{"hook"}, env, hookInputs[h.Event])
			if err != nil {
				return []error{op(err)}
			}
			if code != 0 || stdout != "" || stderr != "" {
				problems = append(problems, fmt.Errorf("`mash hook` of %s fed a %s input exits %d with stdout %q and stderr %q: it must exit 0 and print nothing", label, h.Event, code, stdout, stderr))
			}
		}
	}
	if mcp == nil { // no MCP server to run (a previous plugin without a usable .mcp.json)
		return problems
	}
	if err := mcpHandshake(ctx, bin, *mcp, label); err != nil {
		var oe opError
		if errors.As(err, &oe) {
			return []error{err}
		}
		problems = append(problems, err)
	}
	return problems
}

// runBounded runs cmd with exactly env and stdin, under the version deadline. A deadline is reported as code -1 with
// no error (a server that keeps running); an error is only a failure to start it.
func runBounded(ctx context.Context, name string, args, env []string, stdin string) (stdout, stderr string, code int, err error) {
	runCtx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	c := exec.CommandContext(runCtx, name, args...)
	c.Env = env
	c.WaitDelay = 2 * time.Second
	c.Stdin = strings.NewReader(stdin) // empty: closed at once
	var o, e bytes.Buffer
	c.Stdout, c.Stderr = &o, &e
	switch err := c.Run(); {
	case err == nil:
		return o.String(), e.String(), 0, nil
	case runCtx.Err() != nil && ctx.Err() == nil:
		return o.String(), e.String(), -1, nil
	default:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return o.String(), e.String(), ee.ExitCode(), nil
		}
		return "", "", 0, fmt.Errorf("starting %s: %w", name, err)
	}
}

// onlyUnknownHook reports whether every non-blank line of a hook log is a pre-`hook` mash's refusal of the command.
func onlyUnknownHook(log string) bool {
	for _, l := range strings.Split(log, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.Contains(l, `unknown command "hook"`) {
			return false
		}
	}
	return true
}

const mcpInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"release-check","version":"1"}}}` + "\n"

// mcpHandshake starts bin with spec.Args (serve, inert: no MASH_ENDPOINT) under a minimal environment plus the plugin's env
// block (which cannot replace PATH or HOME, the isolation), sends an MCP initialize
// and requires a valid answer within the deadline. A failure to start it is an op error; anything else is a finding.
func mcpHandshake(ctx context.Context, bin string, spec serveSpec, label string) error {
	args := spec.Args
	home, err := os.MkdirTemp("", "release-check-mcp-")
	if err != nil {
		return op(err)
	}
	defer os.RemoveAll(home)
	runCtx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	name0, extra := spec.launch(bin)
	c := exec.CommandContext(runCtx, name0, args...)
	c.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home}
	c.Env = append(c.Env, spec.envPairs()...)
	c.Env = append(c.Env, extra...)
	c.WaitDelay = 2 * time.Second
	in, err := c.StdinPipe()
	if err != nil {
		return op(err)
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return op(err)
	}
	if err := c.Start(); err != nil {
		return op(fmt.Errorf("starting %s: %w", bin, err))
	}
	defer func() { cancel(); c.Wait() }()
	io.WriteString(in, mcpInitialize) // a server that already exited is the "no response" below
	line, rerr := bufio.NewReader(out).ReadString('\n')
	in.Close()
	name := "the MCP command mash " + strings.Join(args, " ")
	if strings.TrimSpace(line) == "" {
		return fmt.Errorf("%s of %s sent no response to an MCP initialize (%v)", name, label, rerr)
	}
	if err := checkInitializeResponse(line); err != nil {
		return fmt.Errorf("%s of %s: %w", name, label, err)
	}
	return nil
}

// checkInitializeResponse requires one JSON-RPC line answering initialize id 1 from a server named mash.
func checkInitializeResponse(line string) error {
	var r struct {
		ID     json.RawMessage `json:"id"`
		Error  json.RawMessage `json:"error"`
		Result *struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &r); err != nil {
		return fmt.Errorf("answered with bad JSON %q: %v", strings.TrimSpace(line), err)
	}
	switch {
	case string(r.ID) != "1":
		return fmt.Errorf("answered id %s, not 1", r.ID)
	case len(r.Error) != 0 && string(r.Error) != "null":
		return fmt.Errorf("answered initialize with an error: %s", r.Error)
	case r.Result == nil || r.Result.ProtocolVersion == "":
		return fmt.Errorf("answered without a result carrying a protocolVersion")
	case r.Result.ServerInfo.Name != "mash":
		return fmt.Errorf("answered as server %q, not mash", r.Result.ServerInfo.Name)
	}
	return nil
}

// renderContractPath is the golden file pinning render.One and render.Line, which a downstream parser (for example another program) may depend on.
const renderContractPath = "internal/render/testdata/contract.txt"

// renderContractPrefix starts the subject of a commit that calls a render-contract change out; the subject lands in
// the release notes (release.yml builds them from the commit subjects).
const renderContractPrefix = "render-contract:"

// fileAt is path's content at rev, and whether rev has it; an error only when git could not say.
func fileAt(repo, rev, path string) (string, bool, error) {
	listed, err := git(repo, "ls-tree", "--name-only", rev, "--", path)
	if err != nil {
		return "", false, op(err)
	}
	if listed == "" {
		return "", false, nil
	}
	cmd := exec.Command("git", "-C", repo, "show", rev+":"+path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output() // untrimmed: the contract is compared byte for byte
	if err != nil {
		return "", false, op(fmt.Errorf("git show %s:%s: %w: %s", rev, path, err, strings.TrimSpace(stderr.String())))
	}
	return string(out), true, nil
}

// prevTagRef is where the previous release's tag is fetched to, for reading its files.
const prevTagRef = "refs/mash/release-check/prev-tag"

// fetchPrevTag fetches the tag from the release repository into prevTagRef (the checkout holds main only) and returns
// the ref; a tag already fetched by this check (Options.prevFetched) is not fetched again.
func fetchPrevTag(o Options, tag string) (string, error) {
	if o.prevFetched != nil && *o.prevFetched == tag {
		return prevTagRef, nil
	}
	if _, err := git(o.Repo, "fetch", "-q", "--no-tags", o.Remote, "+refs/tags/"+tag+":"+prevTagRef); err != nil {
		return "", op(err)
	}
	if o.prevFetched != nil {
		*o.prevFetched = tag
	}
	return prevTagRef, nil
}

// renderContract refuses a candidate whose render contract differs from the previous release's unless a commit since
// then calls the change out.
func renderContract(o Options, x string) error {
	cur, ok, err := fileAt(o.Repo, x, renderContractPath)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s is missing at the candidate", renderContractPath)
	}
	tags, err := remoteTags(o)
	if err != nil {
		return err
	}
	// The same previous release as pluginCompat's: the previous published one, a tag in skippedReleases passed over.
	prevTag, hasPrev, err := previousPublished(o, x, tags)
	if err != nil {
		return err
	}
	var prev *string
	var callouts []string
	if hasPrev {
		// The tag may not be in the checkout (main only is fetched): fetch it from the release repository.
		ref, err := fetchPrevTag(o, prevTag)
		if err != nil {
			return err
		}
		pc, ok, err := fileAt(o.Repo, ref+"^{commit}", renderContractPath)
		if err != nil {
			return err
		}
		if ok {
			prev = &pc
		}
		if prev != nil && pc != cur {
			log, err := git(o.Repo, "log", "--no-merges", "--format=%h %s", ref+"^{commit}.."+x)
			if err != nil {
				return op(err)
			}
			callouts = renderContractCallouts(strings.Split(log, "\n"))
		}
	}
	note, err := contractVerdict(&cur, prev, hasPrev, prevTag, callouts)
	if note != "" {
		fmt.Fprintf(o.Out, "note  %s\n", note)
	}
	return err
}

// renderContractCallouts keeps the "<hash> <subject>" lines whose subject starts with render-contract:.
func renderContractCallouts(lines []string) []string {
	var out []string
	for _, l := range lines {
		if _, subject, ok := strings.Cut(l, " "); ok && strings.HasPrefix(subject, renderContractPrefix) {
			out = append(out, l)
		}
	}
	return out
}

// contractVerdict decides the render-contract step. atX and atPrev are the file's content at the candidate and at the
// previous release (nil: absent); callouts are the "<hash> <subject>" lines of commits since the previous release
// whose subject starts with render-contract:. A note is for the gate's output; an error is a refusal.
func contractVerdict(atX, atPrev *string, hasPrev bool, prevTag string, callouts []string) (note string, err error) {
	switch {
	case atX == nil:
		return "", fmt.Errorf("%s is missing at the candidate", renderContractPath)
	case !hasPrev:
		return "no previous release: the render contract at the candidate is the first", nil
	case atPrev == nil:
		return fmt.Sprintf("%s has no %s: the render contract at the candidate is the first", prevTag, renderContractPath), nil
	case *atX == *atPrev:
		return "", nil
	case len(callouts) > 0:
		return fmt.Sprintf("the render contract changed since %s and is called out by: %s", prevTag, strings.Join(callouts, "; ")), nil
	}
	return "", fmt.Errorf("the render contract (%s) changed since %s and no commit since then has a subject starting with %q: "+
		"add a %s commit describing the change (it lands in the release notes) and tell downstream parsers "+
		"before releasing", renderContractPath, prevTag, renderContractPrefix, renderContractPrefix)
}

// needsPluginRoot is whether the plugin runs files of its own (the launcher script) and so must be materialized.
func needsPluginRoot(hooks []release.HookCommand, mcpCmd string) bool {
	if release.IsLauncherCommand(mcpCmd) {
		return true
	}
	for _, h := range hooks {
		if strings.Contains(h.Command, "CLAUDE_PLUGIN_ROOT") {
			return true
		}
	}
	return false
}

// materializePlugin writes the plugin/ tree of rev to dir and returns the plugin root (dir/plugin), as Claude Code
// installs it; the launcher script is made executable, which is how Claude Code runs it.
func materializePlugin(repo, rev, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", op(err)
	}
	archive := exec.Command("git", "-C", repo, "archive", "--format=tar", rev, "plugin")
	var stderr bytes.Buffer
	archive.Stderr = &stderr
	tarCmd := exec.Command("tar", "-x", "-C", dir)
	pipe, err := archive.StdoutPipe()
	if err != nil {
		return "", op(err)
	}
	tarCmd.Stdin = pipe
	var tarErr bytes.Buffer
	tarCmd.Stderr = &tarErr
	if err := tarCmd.Start(); err != nil {
		return "", op(err)
	}
	if err := archive.Start(); err != nil {
		tarCmd.Process.Kill()
		tarCmd.Wait()
		return "", op(err)
	}
	aerr := archive.Wait()
	terr := tarCmd.Wait()
	if aerr != nil {
		return "", op(fmt.Errorf("git archive %s plugin: %w: %s", rev, aerr, strings.TrimSpace(stderr.String())))
	}
	if terr != nil {
		return "", op(fmt.Errorf("extracting the plugin of %s: %w: %s", rev, terr, strings.TrimSpace(tarErr.String())))
	}
	root := filepath.Join(dir, "plugin")
	if err := os.Chmod(filepath.Join(root, "scripts", "mash"), 0o755); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", op(err)
	}
	return root, nil
}

// shortCommit is the commit as `mash version` prints it: its first 7 characters.
func shortCommit(c string) string {
	if len(c) > 7 {
		return c[:7]
	}
	return c
}
