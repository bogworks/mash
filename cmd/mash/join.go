package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/credswap"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/joinfile"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// joinCAFile is the name the join file's certificate authority gets in the configuration folder, and what config.json's
// "ca" then says (a relative "ca" is read against the folder).
const joinCAFile = "ca.pem"

// maxJoinFile is the largest join file read: a creds file, a certificate and a few servers are a few kilobytes.
const maxJoinFile = 1 << 20

// joinSvc installs a join file into the configuration folder. It reads no endpoint and connects to nothing.
// The rename and remove the install steps and their rollback use, and the backup of what they overwrite; tests replace
// them to fail a step or to look between two.
var (
	joinRename     = os.Rename
	joinLink       = os.Link
	joinRemove     = os.Remove
	joinBackupCopy = config.BackupCopy
)

type joinSvc struct {
	env    func(string) string
	home   string
	stderr io.Writer // where a backup of an overwritten file is said
}

// notJoinFile is the failure for a file that is not a join file this mash reads. It never carries any of the file.
func notJoinFile(path string) *cliframe.Error {
	return cliframe.Failf("%s is not a join file this mash can read", echo.Path(config.Clean(path)))
}

// wrongJWTName is the failure for a user JWT whose name is not the join file's address (a user signed outside mashctl,
// say). It names both, which are not secrets: the address the file gives and the one the JWT was made for; nothing else
// of the file is shown. A JWT with no name says so. The hint is the command that makes a right file, written to a new name so it cannot meet the file just refused. The names are cleaned.
func wrongJWTName(path, jwtName, address string) *cliframe.Error {
	addr := config.Clean(address)
	hint := "mashctl endpoint reissue " + addr + " --out " + addr + ".new.join"
	if jwtName == "" {
		return cliframe.Failf("%s has no name but names %s", config.Clean(path), addr).WithHint(hint)
	}
	return cliframe.Failf("%s names %s but is for %s", config.Clean(path), addr, config.Clean(jwtName)).WithHint(hint)
}

// readJoinFile reads and parses the join file at path, and checks its address, its creds or JWT and its certificate.
func readJoinFile(path string) (joinfile.File, error) {
	var zero joinfile.File
	sf, err := openSecret(path)
	if err != nil {
		return zero, err
	}
	defer sf.close()
	if sf.f == nil {
		return zero, sf.refuse() // a directory, device or fifo: not a plain file
	}
	raw, err := sf.readAll(maxJoinFile)
	if err != nil {
		return zero, readFailure(path, err)
	}
	if len(raw) > maxJoinFile {
		clear(raw)
		return zero, notJoinFile(path)
	}
	defer clear(raw)
	j, err := joinfile.Parse(raw)
	if err != nil {
		if strings.Contains(err.Error(), "mash_join is") {
			return zero, cliframe.Failf("%s is a join file of a version this mash does not read (%s)", config.Clean(path), strings.TrimPrefix(err.Error(), joinfile.ErrNotJoinFile.Error()+": "))
		}
		return zero, notJoinFile(path)
	}
	// a join file that holds a seed is a secret file; one that holds only a user JWT is not
	if j.Creds != "" {
		if err := sf.refuse(); err != nil {
			return zero, err
		}
	}
	if _, err := sap.ParseAddress(j.Address); err != nil {
		return zero, notJoinFile(path)
	}
	if j.CA != nil {
		if _, _, err := certsIn([]byte(*j.CA)); err != nil {
			return zero, notJoinFile(path)
		}
	}
	for _, s := range j.Servers {
		if strings.TrimSpace(s) == "" || strings.ContainsAny(s, ", \t\r\n") {
			return zero, notJoinFile(path)
		}
	}
	return j, nil
}

// readSeed reads the seed file given with --key: a user seed, trimmed.
func readSeed(path string) ([]byte, nkeys.KeyPair, error) {
	sf, err := openSecret(path)
	if err != nil {
		return nil, nil, err
	}
	defer sf.close()
	if err := sf.refuse(); err != nil {
		return nil, nil, err
	}
	raw, err := sf.readAll(maxJoinFile)
	if err != nil {
		return nil, nil, readFailure(path, err)
	}
	defer clear(raw)
	seed := bytes.TrimSpace(raw)
	kp, err := nkeys.FromSeed(seed)
	if err != nil {
		clear(seed)
		return nil, nil, cliframe.Failf("%s does not hold a user seed", config.Clean(path))
	}
	pub, err := kp.PublicKey()
	if err != nil || !store.UserKey(pub) {
		clear(seed)
		return nil, nil, cliframe.Failf("%s does not hold a user seed", config.Clean(path))
	}
	return bytes.Clone(seed), kp, nil
}

// credsText is the creds file to install: the join file's own, or the NATS creds file made from its user JWT and the
// seed read from --key. A problem with the text is the join file's, a seed that does not belong is the seed's.
func credsText(j joinfile.File, req cmds.JoinRequest) ([]byte, error) {
	if j.Creds != "" {
		token, err := jwt.ParseDecoratedJWT([]byte(j.Creds))
		if err != nil {
			return nil, notJoinFile(req.File)
		}
		kp, err := jwt.ParseDecoratedUserNKey([]byte(j.Creds))
		if err != nil {
			return nil, notJoinFile(req.File)
		}
		pub, _ := kp.PublicKey()
		// the JWT's name is the endpoint it was issued for: it must be the address the join file says
		c, err := jwt.DecodeUserClaims(token)
		if err != nil || c.Subject != pub || !store.UserKey(pub) {
			return nil, notJoinFile(req.File)
		}
		if c.Name != j.Address {
			return nil, wrongJWTName(req.File, c.Name, j.Address)
		}
		text := j.Creds
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		return []byte(text), nil
	}
	claims, err := jwt.DecodeUserClaims(j.UserJWT)
	if err != nil {
		return nil, notJoinFile(req.File)
	}
	if claims.Name != j.Address {
		return nil, wrongJWTName(req.File, claims.Name, j.Address)
	}
	if req.Key == "" {
		return nil, cliframe.Failf("this join file holds no seed; it was made for your own key").
			WithHint("mash join " + req.File + " --key <your seed file>" + preview(req))
	}
	seed, kp, err := readSeed(req.Key)
	if err != nil {
		return nil, err
	}
	defer clear(seed)
	if pub, _ := kp.PublicKey(); pub != claims.Subject {
		return nil, cliframe.Failf("%s is not the key this join file was made for", config.Clean(req.Key))
	}
	return jwt.FormatUserConfig(j.UserJWT, seed)
}

// serversIn is the servers a config.json value names: a JSON array of strings, or one string that is a comma list.
// stringIn is the JSON string raw holds, "" when it is absent or not a string.
func stringIn(raw json.RawMessage) string {
	var v string
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	return v
}

func serversIn(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		var out []string
		for _, p := range strings.Split(one, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		var out []string
		for _, m := range many {
			for _, p := range strings.Split(m, ",") {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
		}
		return out
	}
	return nil
}

func sameServers(a, b []string) bool {
	a, b = slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b))
	return slices.Equal(a, b)
}

// shown is path as it is shown: a path under the home folder starts with ~.
// absPath is p made absolute (p itself when that cannot be done).
func absPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

func (s joinSvc) shown(path string) string {
	return echo.Path(config.TildeIn(path, strings.TrimRight(s.home, "/")))
}

// certsIn parses a PEM text that must hold certificates and nothing else: every block a CERTIFICATE (no headers) that
// x509 accepts, at least one, and only white space after the last. It returns the PEM re-encoded from the parsed blocks
// (what is written as ca.pem) and the certificates' DER bytes, sorted, which is what two authorities are compared by.
func certsIn(text []byte) (pemOut []byte, ders []string, err error) {
	rest := text
	for {
		// pem.Decode skips text before a block; only white space may come before one.
		if t := bytes.TrimLeft(rest, " \t\r\n"); len(t) != 0 && !bytes.HasPrefix(t, []byte("-----BEGIN ")) {
			return nil, nil, errors.New("not only certificates")
		}
		blk, r := pem.Decode(rest)
		if blk == nil {
			if len(bytes.TrimSpace(rest)) != 0 {
				return nil, nil, errors.New("not only certificates")
			}
			break
		}
		if blk.Type != "CERTIFICATE" || len(blk.Headers) != 0 {
			return nil, nil, errors.New("not only certificates")
		}
		if _, err := x509.ParseCertificate(blk.Bytes); err != nil {
			return nil, nil, err
		}
		pemOut = append(pemOut, pem.EncodeToMemory(blk)...)
		ders = append(ders, string(blk.Bytes))
		rest = r
	}
	if len(ders) == 0 {
		return nil, nil, errors.New("no certificate")
	}
	slices.Sort(ders)
	return pemOut, slices.Compact(ders), nil
}

// folderCA is the certificate authority the configuration folder trusts: the file config.json's "ca" names (a relative
// path is read against the folder, a ~ against the home), else ca.pem. have is false when the folder has none. ders is
// nil when the file is there but holds no certificates, which no join file's authority equals. A named file that is
// missing is an error when the join file brings a certificate authority (wantCA): there is nothing to compare with.
func (s joinSvc) folderCA(dir string, cfg map[string]json.RawMessage, wantCA bool) (have bool, ders []string, err error) {
	path := filepath.Join(dir, joinCAFile)
	named := stringIn(cfg["ca"])
	if named != "" {
		if path = config.ExpandHome(named, s.home); !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(path); !errors.Is(lerr, fs.ErrNotExist) {
			return false, nil, s.leadsNowhere(path, lerr)
		}
		if named != "" && wantCA {
			return false, nil, cliframe.Failf("cannot read %s: it is missing", s.shown(path)).WithHint("mash doctor")
		}
		return false, nil, nil
	}
	if err != nil {
		return false, nil, cliframe.Failf("cannot read %s: %v", s.shown(path), errors.Unwrap(err))
	}
	_, ders, perr := certsIn(raw)
	if perr != nil {
		ders = nil
	}
	return true, ders, nil
}

// Join installs the join file into the configuration folder. Everything is checked before anything is written, under a
// lock on the folder; the files are written whole to temporary files and renamed or linked into place, the creds file
// first, then ca.pem, then config.json, so a run whose creds step fails has installed nothing, and a run that fails
// later removes what it made. A config.json or creds file it overwrites is first saved beside it as <name>.bak.<time>
// (decision 330) and said on stderr; a run that fails removes the backups it made and says nothing of them. Only a path
// that does not exist counts as nothing there: a link that leads nowhere, or a file that cannot be read, stops the run
// before anything is written. --replace never replaces a private key that is not part of a creds file, and it holds the
// creds lock (credswap.Lock) from before it looks at the old creds to the end of the run or of its rollback (ADR 0316).
func (s joinSvc) Join(ctx context.Context, req cmds.JoinRequest) (cmds.JoinOutcome, error) {
	j, err := readJoinFile(req.File)
	if err != nil {
		return cmds.JoinOutcome{}, err
	}
	creds, err := credsText(j, req)
	if err != nil {
		return cmds.JoinOutcome{}, err
	}
	defer clear(creds)
	if v := s.env("MASH_CONFIG_DIR"); v != "" && !filepath.IsAbs(v) {
		return cmds.JoinOutcome{}, cliframe.Usagef("--config-dir must be an absolute path: %s", config.Clean(v)).WithHint("mash join --help")
	}
	dir := config.ConfigDir(s.env, s.home)
	if dir == "" {
		return cmds.JoinOutcome{}, cliframe.Usagef("there is no configuration folder: HOME is not set").WithHint("mash join " + req.File + " --config-dir <folder>" + preview(req))
	}
	// one folder serves one mesh: a different server or certificate authority is refused, with or without --replace
	if !req.DryRun {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return cmds.JoinOutcome{}, cliframe.Failf("cannot make %s: %v", s.shown(dir), errors.Unwrap(err))
		}
		unlock, err := lockDir(dir)
		if err != nil {
			return cmds.JoinOutcome{}, cliframe.Failf("cannot lock %s: %v", s.shown(dir), errors.Unwrap(err))
		}
		defer unlock()
	}
	otherFolder := func(what string) error {
		return cliframe.Failf("%s was set up with a different %s;\n       nothing was changed", s.shown(dir), what).
			WithHint("mash join " + req.File + " --config-dir <another folder>" + preview(req))
	}

	// config.json: one folder serves one mesh and one certificate authority.
	cfgPath := filepath.Join(dir, "config.json")
	cfg := map[string]json.RawMessage{}
	cfgMode := os.FileMode(0o600)
	cfgRaw, err := os.ReadFile(cfgPath)
	switch {
	case err == nil:
		if fi, serr := os.Stat(cfgPath); serr == nil {
			cfgMode = fi.Mode().Perm()
		}
		if err := json.Unmarshal(cfgRaw, &cfg); err != nil || cfg == nil {
			return cmds.JoinOutcome{}, cliframe.Failf("%s is not a JSON object; nothing was written", s.shown(cfgPath)).WithHint("mash doctor")
		}
	case !errors.Is(err, fs.ErrNotExist):
		return cmds.JoinOutcome{}, cliframe.Failf("cannot read %s: %v", s.shown(cfgPath), errors.Unwrap(err))
	}
	have := serversIn(cfg["servers"])
	if len(have) > 0 && !sameServers(have, j.Servers) {
		return cmds.JoinOutcome{}, otherFolder("server")
	}

	// The certificate authority: the folder's, if it has one, must be this join file's, whatever --replace says.
	var caText []byte
	var joinDers []string
	if j.CA != nil {
		if caText, joinDers, err = certsIn([]byte(*j.CA)); err != nil {
			return cmds.JoinOutcome{}, notJoinFile(req.File)
		}
	}
	haveCA, folderDers, err := s.folderCA(dir, cfg, j.CA != nil)
	if err != nil {
		return cmds.JoinOutcome{}, err
	}
	if haveCA && (j.CA == nil || !slices.Equal(folderDers, joinDers)) {
		return cmds.JoinOutcome{}, otherFolder("ca")
	}
	// A config.json that leads nowhere is not an empty folder: writing it would lose the link.
	if _, err := os.Lstat(cfgPath); cfgRaw == nil && !errors.Is(err, fs.ErrNotExist) {
		return cmds.JoinOutcome{}, s.leadsNowhere(cfgPath, err)
	}
	address := j.Address
	credsPath := filepath.Join(dir, address+".creds")
	// This address's own creds, when they are an installed endpoint (a regular file of ours, mode 0600): a half-done
	// join left them, and they do not count as another endpoint that trusts the system's roots when this run is to
	// finish or replace them.
	endpoints := config.InstalledEndpoints(dir)
	ownCreds := slices.Contains(endpoints, address)
	missCA := j.CA != nil && !haveCA
	// half-done: the creds are installed and config.json is missing (or holds no servers), which is where a join that
	// stopped after the creds step leaves it (ca.pem and config.json come after the creds, config.json last). A folder
	// whose config.json has servers was set up as it is: a ca the join file brings is not added to it.
	halfDone := ownCreds && len(have) == 0
	sameCreds := false
	if halfDone && !req.Replace {
		sameCreds = readableCredsEqual(credsPath, creds)
	}
	finishing := halfDone && sameCreds
	others := len(endpoints)
	if halfDone && (finishing || req.Replace) {
		others--
	}
	if !haveCA && j.CA != nil && others > 0 {
		// the folder has no certificate authority and already holds an endpoint: that endpoint trusts the system's
		// roots, and a join file that brings a ca would change what it trusts.
		return cmds.JoinOutcome{}, otherFolder("ca")
	}
	if !haveCA && j.CA != nil && len(have) > 0 {
		// the folder was set up (config.json names servers) without a certificate authority and holds no endpoint yet:
		// a join file that brings a ca is refused with its own line (#1062, the Gate 1 text), and nothing is changed.
		// Only the first join into an empty folder (no servers, no endpoint) sets the ca.
		return cmds.JoinOutcome{}, cliframe.Failf("this folder has a server but no endpoint").
			WithHint("mash join " + req.File + " --config-dir <folder>" + preview(req))
	}

	out := cmds.JoinOutcome{Endpoint: address, Servers: strings.Split(config.RedactURL(strings.Join(j.Servers, ",")), ","), Creds: s.shown(credsPath), CredsPath: absPath(credsPath), Finished: finishing}
	_, lerr := os.Lstat(credsPath)
	if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
		return cmds.JoinOutcome{}, s.cannotReadCreds(req, credsPath, lerr)
	}
	credsExist := lerr == nil
	// A renewal replaces the creds too: it waits, or this run does, from before the old creds are looked at.
	if req.Replace && credsExist && !req.DryRun {
		unlock, err := s.lockCreds(ctx, req, credsPath)
		if err != nil {
			return cmds.JoinOutcome{}, err
		}
		defer unlock()
	}
	if credsExist && !req.Replace && !finishing {
		return cmds.JoinOutcome{}, cliframe.Failf("%s is already installed here", address).WithHint("mash join " + req.File + " --replace" + preview(req))
	}
	if req.Replace && credsExist {
		if err := s.replaceable(req, credsPath); err != nil {
			return cmds.JoinOutcome{}, err
		}
	}

	// What else is written: --replace of installed creds replaces the creds and writes only what a half-done join
	// left out (config.json, ca.pem); a finish writes only that and leaves the creds as they are.
	caPath := filepath.Join(dir, joinCAFile)
	// An existing creds path that is not an installed endpoint (a symlink, a wrong mode) is replaced all the same, but
	// the join then writes the rest as a first join does: the new creds would be unusable without it.
	replaceCreds := credsExist
	replacing := credsExist && ownCreds
	writeCA := j.CA != nil && !haveCA
	newCfg := cloneConfig(cfg)
	if len(have) == 0 {
		b, _ := json.Marshal(j.Servers)
		newCfg["servers"] = b
	}
	if j.CA != nil && len(newCfg["ca"]) == 0 {
		b, _ := json.Marshal(joinCAFile)
		newCfg["ca"] = b
	}
	writeCfg := len(have) == 0 || len(cfg["ca"]) == 0 && j.CA != nil
	if replacing {
		writeCA = halfDone && missCA
		writeCfg = halfDone
	}

	// --replace with the creds that are already installed changes nothing in them: no write, and no backup.
	keepCreds := finishing || req.Replace && ownCreds && readableCredsEqual(credsPath, creds)

	if req.DryRun {
		return out, nil
	}

	// Write: temporary files first, then the creds, ca.pem and config.json into place, in that order.
	var temps []string
	defer func() {
		for _, t := range temps {
			os.Remove(t) // the temporary files this run made, by their recorded names
		}
	}()
	stage := func(data []byte, mode os.FileMode) (string, error) {
		f, err := os.CreateTemp(dir, ".join-*")
		if err != nil {
			return "", err
		}
		temps = append(temps, f.Name())
		if err := f.Chmod(mode); err != nil {
			f.Close()
			return "", err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			return "", err
		}
		return f.Name(), f.Close()
	}
	fail := func(err error) (cmds.JoinOutcome, error) {
		reason := err
		var pe *fs.PathError
		var le *os.LinkError
		switch {
		case errors.As(err, &pe):
			reason = pe.Err
		case errors.As(err, &le):
			reason = le.Err
		}
		return cmds.JoinOutcome{}, cliframe.Failf("cannot write into %s: %v; nothing was installed", s.shown(dir), reason).WithHint("mash doctor")
	}
	var caTmp, cfgTmp string
	if writeCA {
		if caTmp, err = stage(caText, 0o644); err != nil {
			return fail(err)
		}
	}
	if writeCfg {
		b, merr := json.MarshalIndent(newCfg, "", "  ")
		if merr != nil {
			return fail(merr)
		}
		if cfgTmp, err = stage(append(b, '\n'), cfgMode); err != nil {
			return fail(err)
		}
	}
	var credsTmp string
	if !keepCreds {
		if credsTmp, err = stage(creds, 0o600); err != nil {
			return fail(err)
		}
	}

	// What is about to be overwritten is saved first (decision 330). Unless the run succeeds its backups go again: the
	// files are then as they were, or, when a rollback failed, the old creds are where the error says.
	var saved [][2]string // a file and its backup
	installed := false
	defer func() {
		if installed {
			return
		}
		for _, b := range saved {
			os.Remove(b[1]) // the backups this run made, by their recorded names
		}
	}()
	save := func(path string) error {
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return nil // nothing there: there are no bytes to keep
		} else if err != nil {
			return err
		}
		bak, err := joinBackupCopy(path)
		if bak != "" {
			saved = append(saved, [2]string{path, bak})
		}
		return err
	}
	if cfgTmp != "" {
		if err := save(cfgPath); err != nil {
			return fail(err)
		}
	}
	if !keepCreds && replaceCreds {
		if err := save(credsPath); err != nil {
			return fail(err)
		}
	}

	// The creds first. A replaced creds file is kept under a temporary name until the run is whole, so a later failure
	// can put it back.
	var backup string
	if keepCreds {
		// the creds stay as they are
	} else if replaceCreds {
		backup = filepath.Join(dir, ".join-backup-"+filepath.Base(credsTmp))
		if err := os.Link(credsPath, backup); err != nil {
			return fail(err)
		}
		temps = append(temps, backup)
		err = joinRename(credsTmp, credsPath)
	} else if err = os.Link(credsTmp, credsPath); errors.Is(err, fs.ErrExist) { // made since the check above
		return cmds.JoinOutcome{}, cliframe.Failf("%s is already installed here", address).WithHint("mash join " + req.File + " --replace")
	}
	if err != nil {
		return fail(err)
	}
	var made []string // what this run created, by exact path, removed if a later step fails
	var wrote *joinWrote
	if !keepCreds {
		wrote = recordJoinWrote(credsPath, creds)
	}
	// undo puts the folder back as it was and returns what it could not: the exact paths a rollback step failed on.
	undo := func() (left []string, kept string) {
		if keepCreds {
			// the creds were there before this run: only what this run wrote is removed
			return joinRemoveAll(made), ""
		}
		left, kept = joinUndo(made, backup, credsPath, wrote)
		if kept != "" && kept == backup {
			temps = slices.DeleteFunc(temps, func(t string) bool { return t == backup })
		}
		return left, kept
	}
	// rollback undoes the run after a failed step; if the undo itself fails it names what was left, by exact path.
	rollback := func(err error) (cmds.JoinOutcome, error) {
		left, kept := undo()
		if len(left) == 0 {
			return fail(err)
		}
		return cmds.JoinOutcome{}, s.undoFailure(left, kept)
	}
	if caTmp != "" {
		if err := joinRename(caTmp, caPath); err != nil {
			return rollback(err)
		}
		made = append(made, caPath)
	}
	if cfgTmp != "" {
		if err := joinRename(cfgTmp, cfgPath); err != nil {
			return rollback(err)
		}
	}
	installed = true
	for _, b := range saved {
		cliframe.NoteBackup(s.stderr, b[0], b[1])
	}
	return out, nil
}

func cloneConfig(m map[string]json.RawMessage) map[string]json.RawMessage {
	c := make(map[string]json.RawMessage, len(m)+2)
	for k, v := range m {
		c[k] = v
	}
	return c
}

// joinRemoveAll removes the exact paths a run made and returns the ones it could not remove.
func joinRemoveAll(made []string) (left []string) {
	for _, m := range made {
		if err := joinRemove(m); err != nil && !errors.Is(err, fs.ErrNotExist) {
			left = append(left, m)
		}
	}
	return left
}

// readableCredsEqual reports whether the file at path is a regular file (never followed through a symlink) whose bytes
// equal want. The caller has already checked that it is an installed endpoint: ours and mode 0600.
func readableCredsEqual(path string, want []byte) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	got, err := io.ReadAll(io.LimitReader(f, int64(len(want))+1))
	defer clear(got)
	return err == nil && bytes.Equal(got, want)
}

// replaceable refuses, before anything is written, what --replace does not replace at the creds path: what cannot be
// read, what is not a file or a link to one, and a private key that is not part of a creds or join file. They are the
// refusals of mashctl endpoint create (ADR 0213).
func (s joinSvc) replaceable(req cmds.JoinRequest, path string) error {
	taken := cliframe.Failf("%s already exists", s.shown(path))
	fi, err := os.Stat(path)
	if err != nil {
		return s.cannotReadCreds(req, path, err)
	}
	if !fi.Mode().IsRegular() {
		return taken
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return s.cannotReadCreds(req, path, err)
	}
	defer clear(raw)
	if joinfile.BarePrivateKey(raw) {
		return taken
	}
	return nil
}

// again is the command that runs this join once more, with what this one was given.
func (s joinSvc) again(req cmds.JoinRequest) string {
	cmd := "mash join " + cliframe.ShellWord(req.File, "FILE")
	if req.Key != "" {
		cmd += " --key " + cliframe.ShellWord(req.Key, "SEED")
	}
	if req.Replace {
		cmd += " --replace"
	}
	if dir := s.env("MASH_CONFIG_DIR"); dir != "" {
		cmd += " --config-dir " + cliframe.ShellWord(dir, "FOLDER")
	}
	return cmd
}

// preview ends a hint of a --dry-run that names the join: following it previews too, and installs nothing. The hint of
// cannotReadCreds does not use it: it moves the creds aside, so the join after it has to install.
func preview(req cmds.JoinRequest) string {
	if req.DryRun {
		return " --dry-run"
	}
	return ""
}

// cannotReadCreds is the refusal of creds that cannot be read; the hint moves them aside and runs the join again.
func (s joinSvc) cannotReadCreds(req cmds.JoinRequest, path string, err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return cliframe.Failf("cannot read %s: %v;\n       nothing was changed", s.shown(path), err).WithHint(cliframe.MoveAside(path, s.again(req)))
}

// leadsNowhere is the refusal of a file of the folder that is there and reads as missing, or cannot be looked up (err).
func (s joinSvc) leadsNowhere(path string, err error) error {
	why := "a link to a missing file"
	var pe *fs.PathError
	if errors.As(err, &pe) {
		why = pe.Err.Error()
	}
	return cliframe.Failf("cannot read %s: %s;\n       nothing was changed", s.shown(path), why).WithHint("mash doctor")
}

// lockCreds takes the creds lock of path (credswap.Lock). A lock held too long, or one that cannot be taken, changes
// nothing.
func (s joinSvc) lockCreds(ctx context.Context, req cmds.JoinRequest, path string) (unlock func(), err error) {
	_, unlock, err = credswap.Lock(ctx, path)
	var re *credswap.ResolveError
	switch {
	case err == nil:
		return unlock, nil
	case errors.As(err, &re):
		return nil, s.cannotReadCreds(req, path, re.Err)
	case errors.Is(err, credswap.ErrLockTimeout):
		return nil, cliframe.Failf("%s is locked by another writer;\n       nothing was changed", s.shown(path)).
			WithHint(s.again(req))
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return nil, cliframe.Failf("cannot lock %s: %v;\n       nothing was changed", s.shown(path), err).WithHint("mash doctor")
}

// joinWrote is what a join run installed at the creds path: the file's identity and a hash of its bytes.
type joinWrote struct {
	info os.FileInfo
	sum  [sha256.Size]byte
}

// recordJoinWrote notes the file now at path, which holds want; nil when it cannot be stat-ed.
func recordJoinWrote(path string, want []byte) *joinWrote {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil
	}
	return &joinWrote{info: fi, sum: sha256.Sum256(want)}
}

// stillMade reports whether path is still the file this run installed: a regular file (a symlink is not followed),
// the same file by os.SameFile, with the same bytes. A path that is gone counts as still made, there is nothing to
// protect (the remove then finds nothing). A nil w is no record and counts as made.
func (w *joinWrote) stillMade(path string) bool {
	if w == nil {
		return true
	}
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(w.info, fi) {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxJoinFile)); err != nil {
		return false
	}
	return [sha256.Size]byte(h.Sum(nil)) == w.sum
}

// joinUndo removes what a join run made (by exact path) and puts a replaced creds file back from its backup. It returns
// the paths it could not clean up and, when the old creds could not be put back, where they are kept (joinRestore).
//
// With no backup there was no creds file before the run. The creds path is then captured by renaming it to
// <creds>.join-undo-<random>, so what is checked is what is removed: a file put at the path after the capture is never
// touched. A captured file that is not the one this run installed (wrote: the same file by os.SameFile and the same
// bytes) is linked back, never over an existing file; if the path is taken again both stay and the captured one is
// named in left. A nil wrote means nothing was recorded and the file counts as the run's own.
func joinUndo(made []string, backup, credsPath string, wrote *joinWrote) (left []string, kept string) {
	left = joinRemoveAll(made)
	if backup != "" {
		failed, kept := joinRestore(backup, credsPath, wrote)
		return append(left, failed...), kept
	}
	tmp := credsPath + ".join-undo-" + strconv.FormatUint(rand.Uint64(), 36)
	if err := joinRename(credsPath, tmp); errors.Is(err, fs.ErrNotExist) {
		return left, ""
	} else if err != nil {
		return append(left, credsPath), ""
	}
	ours := wrote.stillMade(tmp)
	if !ours { // put it back, never over a file that is there now
		if err := joinLink(tmp, credsPath); err != nil {
			return append(left, tmp), ""
		}
	}
	if err := joinRemove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		left = append(left, tmp)
	}
	if !ours {
		left = append(left, credsPath)
	}
	return left, ""
}

// joinRestore puts replaced creds back with a file at the creds path at every moment, so that a running endpoint never
// finds it empty (ADR 0316): the backup is renamed over this run's file in one step, and only after the file there is
// seen to be still that one. The run holds the creds lock, so no other writer that takes it changes the file between
// the look and the rename. A path that is empty is filled by link, which overwrites nothing. A file that is not this
// run's, or a restore that fails, stays at the path, and the old creds are kept: linked to <creds>.old (never over an
// existing file), else under the backup's own name. kept is where they are, and left then names the creds path.
func joinRestore(backup, credsPath string, wrote *joinWrote) (left []string, kept string) {
	_, err := os.Lstat(credsPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err = joinLink(backup, credsPath); err == nil {
			os.Remove(backup)
		}
	case err == nil && wrote.stillMade(credsPath):
		err = joinRename(backup, credsPath)
	case err == nil:
		err = fs.ErrExist
	}
	if err == nil {
		return nil, ""
	}
	if old := credsPath + ".old"; os.Link(backup, old) == nil {
		os.Remove(backup)
		return []string{credsPath}, old
	}
	return []string{credsPath}, backup
}

// undoFailure is the failure for a rollback that left paths behind: it names each by exact path and, when a replaced
// creds file could not be put back, where the old creds are kept.
func (s joinSvc) undoFailure(left []string, kept string) *cliframe.Error {
	shown := make([]string, len(left))
	for i, l := range left {
		shown[i] = s.shown(l)
	}
	note := ""
	if kept != "" {
		note = "; old creds kept at " + s.shown(kept)
	}
	return cliframe.Failf("could not finish and could not undo: %s left%s", strings.Join(shown, ", "), note).WithHint("mash doctor")
}
