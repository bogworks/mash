#!/bin/sh
# Tests for plugin/scripts/mash and pin-plugin. Plain sh; needs only coreutils-ish tools.
HERE=$(cd "$(dirname "$0")" && pwd)
T=$(mktemp -d "${TMPDIR:-/tmp}/mash-launcher-test.XXXXXX") || exit 1
trap 'rm -rf "$T"' EXIT
PASS=0
FAIL=0

ok()   { PASS=$((PASS + 1)); echo "ok   - $1"; }
fail() { FAIL=$((FAIL + 1)); echo "FAIL - $1"; }
check() { # desc, then a test command
  _d=$1; shift
  if "$@"; then ok "$_d"; else fail "$_d"; fi
}
contains() { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
absent() { [ ! -e "$1" ]; }
empty_file() { [ ! -s "$1" ]; }
eq() { [ "$1" = "$2" ]; }

sha() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'; else shasum -a 256 "$1" | awk '{print $1}'; fi; }

VER=1.2.3
ASSETS="mash-linux-amd64 mash-linux-arm64 mash-darwin-arm64"

# Fake release dir: $1/v$2/<asset> for every asset, plus $1/SHA256SUMS.
mkrelease() { # dir version
  mkdir -p "$1/v$2"
  : > "$1/SHA256SUMS"
  for a in $ASSETS; do
    cat > "$1/v$2/$a" <<BIN
#!/bin/sh
if [ "\$1" = version ]; then echo "mash v$2 (abcdef0)"; exit 0; fi
echo "fake-mash ran: \$*"
BIN
    printf '%s  %s\n' "$(sha "$1/v$2/$a")" "$a" >> "$1/SHA256SUMS"
  done
}

# A fresh copy of the plugin tree, so pinning never touches the repo.
newplugin() { # dir
  mkdir -p "$1/.claude-plugin" "$1/scripts"
  cp "$HERE/mash" "$HERE/pin-plugin" "$1/scripts/"
  cp "$HERE/../.claude-plugin/plugin.json" "$1/.claude-plugin/"
  chmod +x "$1/scripts/mash" "$1/scripts/pin-plugin"
}

REL="$T/release"
mkrelease "$REL" "$VER"
export MASH_RELEASE_BASE="file://$REL"
unset MASH_BIN
NOMASH="$T/nomash"; mkdir -p "$NOMASH"
# PATH without any directory that already holds a real `mash`, so the host's install cannot leak in.
CLEANPATH=""
_oifs=$IFS; IFS=:
for _d in $PATH; do
  [ -x "$_d/mash" ] && continue
  CLEANPATH="$CLEANPATH:$_d"
done
IFS=$_oifs
BASEPATH="$NOMASH$CLEANPATH"

# --- pin-plugin
P="$T/plugin"; newplugin "$P"
cp "$P/scripts/mash" "$T/mash.orig"
cp "$P/.claude-plugin/plugin.json" "$T/plugin.json.orig"
absent "$P/scripts/mash.pins" && ok "fresh plugin tree has no mash.pins"
"$P/scripts/pin-plugin" "$VER" "$REL/SHA256SUMS" --unverified >/dev/null 2>&1
check "pin-plugin writes mash.pins" test -f "$P/scripts/mash.pins"
check "mash.pins has the version line" grep -q "^version=$VER\$" "$P/scripts/mash.pins"
check "mash.pins has three sums" eq "$(grep -c '^[0-9a-f]\{64\}  mash-' "$P/scripts/mash.pins")" 3
check "pin-plugin leaves scripts/mash byte-identical" cmp -s "$T/mash.orig" "$P/scripts/mash"
check "pin-plugin bumps plugin.json to <version>-pin.1" grep -q "\"version\": \"$VER-pin.1\"" "$P/.claude-plugin/plugin.json"
check "pin-plugin changes only the version line" eq "$(diff "$T/plugin.json.orig" "$P/.claude-plugin/plugin.json" | grep -c '^[<>]')" 2
sed "s/\"version\": \"[^\"]*\"/\"version\": \"X\"/" "$T/plugin.json.orig" > "$T/pj.a"
sed "s/\"version\": \"[^\"]*\"/\"version\": \"X\"/" "$P/.claude-plugin/plugin.json" > "$T/pj.b"
check "pin-plugin leaves the rest of plugin.json byte-identical" cmp -s "$T/pj.a" "$T/pj.b"
cp "$P/.claude-plugin/plugin.json" "$T/pj.pinned"
cp "$P/scripts/mash.pins" "$T/pins1"
"$P/scripts/pin-plugin" "v$VER" "$REL/SHA256SUMS" --unverified >/dev/null 2>&1
check "pin-plugin is idempotent" cmp -s "$T/pins1" "$P/scripts/mash.pins"
check "pin-plugin rerun leaves plugin.json alone" cmp -s "$T/pj.pinned" "$P/.claude-plugin/plugin.json"
sed "s/-pin\.1\"/-pin.4\"/" "$T/pj.pinned" > "$P/.claude-plugin/plugin.json"
"$P/scripts/pin-plugin" "$VER" "$REL/SHA256SUMS" --unverified >/dev/null 2>&1
check "pin-plugin keeps an existing <version>-pin.N" grep -q "\"version\": \"$VER-pin.4\"" "$P/.claude-plugin/plugin.json"
cp "$T/pj.pinned" "$P/.claude-plugin/plugin.json"
head -n 2 "$REL/SHA256SUMS" > "$T/short.sums"
if "$P/scripts/pin-plugin" 9.9.9 "$T/short.sums" --unverified >/dev/null 2>&1; then fail "pin-plugin rejects missing asset"; else ok "pin-plugin rejects missing asset"; fi
check "pin-plugin left mash.pins alone on failure" cmp -s "$T/pins1" "$P/scripts/mash.pins"
sed 's/^[0-9a-f]/Z/' "$REL/SHA256SUMS" > "$T/bad.sums"
if "$P/scripts/pin-plugin" 9.9.9 "$T/bad.sums" --unverified >/dev/null 2>&1; then fail "pin-plugin rejects non-hex sum"; else ok "pin-plugin rejects non-hex sum"; fi
check "mash.pins unchanged after bad sum" cmp -s "$T/pins1" "$P/scripts/mash.pins"

run() { # data-dir, args...   (stdout -> $T/out, stderr -> $T/err, status -> $RC)
  _data=$1; shift
  CLAUDE_PLUGIN_DATA="$_data" PATH="$BASEPATH" sh "$P/scripts/mash" "$@" > "$T/out" 2> "$T/err"
  RC=$?
}

# --- success: download, verify, exec
D1="$T/data1"
run "$D1" hello world
check "download+exec exits 0" eq "$RC" 0
check "exec'd binary got the args" eq "$(cat "$T/out")" "fake-mash ran: hello world"
check "binary installed at its versioned path" test -x "$D1/bin/mash-$VER"
check "no version marker file" absent "$D1/bin/mash.version"
check "no staging files left" eq "$(find "$D1/bin" -type f | wc -l | tr -d ' ')" 1

# --- cache hit: break the release; a cached copy must not need it
MASH_RELEASE_BASE="file://$T/does-not-exist" run "$D1" again
check "cache hit runs without download" eq "$(cat "$T/out")" "fake-mash ran: again"
check "cache hit did not try to download" empty_file "$T/err"

# --- a stale binary of another version at a different path is never run; the pinned one is downloaded
printf '#!/bin/sh\necho "STALE ran"\n' > "$D1/bin/mash-0.0.1"; chmod +x "$D1/bin/mash-0.0.1"
printf '#!/bin/sh\necho "STALE ran"\n' > "$D1/bin/mash"; chmod +x "$D1/bin/mash"
rm -f "$D1/bin/mash-$VER"
run "$D1" redo
check "other-version binaries never run" eq "$(cat "$T/out")" "fake-mash ran: redo"
check "pinned version re-downloaded" test -x "$D1/bin/mash-$VER"
check "other versions left in place" test -x "$D1/bin/mash-0.0.1"

# --- two pinned versions share one CLAUDE_PLUGIN_DATA and coexist
VER2=2.0.0
REL3="$T/release3"; mkrelease "$REL3" "$VER2"
PV2="$T/plugin-v2"; newplugin "$PV2"
"$PV2/scripts/pin-plugin" "$VER2" "$REL3/SHA256SUMS" --unverified >/dev/null 2>&1
DS="$T/shared"
run "$DS" one
check "shared data: v1 launcher runs v1" eq "$(cat "$T/out")" "fake-mash ran: one"
MASH_RELEASE_BASE="file://$REL3" CLAUDE_PLUGIN_DATA="$DS" PATH="$BASEPATH" sh "$PV2/scripts/mash" two > "$T/out" 2> "$T/err"
check "shared data: v2 launcher runs" eq "$(cat "$T/out")" "fake-mash ran: two"
check "shared data: both versions installed" test -x "$DS/bin/mash-$VER" -a -x "$DS/bin/mash-$VER2"
check "shared data: v1 binary reports v1" contains "$("$DS/bin/mash-$VER" version)" "mash v$VER "
check "shared data: v2 binary reports v2" contains "$("$DS/bin/mash-$VER2" version)" "mash v$VER2 "
MASH_RELEASE_BASE="file://$T/nope" run "$DS" one-again
check "shared data: v1 still its own binary, no download" eq "$(cat "$T/out")" "fake-mash ran: one-again"
MASH_RELEASE_BASE="file://$T/nope" CLAUDE_PLUGIN_DATA="$DS" PATH="$BASEPATH" sh "$PV2/scripts/mash" version > "$T/out" 2> "$T/err"
check "shared data: v2 launcher executes v2" contains "$(cat "$T/out")" "mash v$VER2 "

# --- sha mismatch refused, nothing installed
REL2="$T/release2"; mkrelease "$REL2" "$VER"
for a in $ASSETS; do echo tampered >> "$REL2/v$VER/$a"; done
D2="$T/data2"
MASH_RELEASE_BASE="file://$REL2" run "$D2" x
check "sha mismatch refused (exit 127)" eq "$RC" 127
check "sha mismatch logged" contains "$(cat "$T/err")" "sha256 mismatch"
check "sha mismatch installed no binary" absent "$D2/bin/mash-$VER"
check "sha mismatch left no staging file" eq "$(find "$D2/bin" -type f 2>/dev/null | wc -l | tr -d ' ')" 0
check "sha mismatch wrote nothing to stdout" empty_file "$T/out"

# --- missing sum line refused
P2="$T/plugin2"; newplugin "$P2"
"$P2/scripts/pin-plugin" "$VER" "$REL/SHA256SUMS" --unverified >/dev/null 2>&1
sed '/^[0-9a-f]\{64\}  mash-/d' "$P2/scripts/mash.pins" > "$T/stripped"
cat "$T/stripped" > "$P2/scripts/mash.pins"
D3="$T/data3"
CLAUDE_PLUGIN_DATA="$D3" PATH="$BASEPATH" sh "$P2/scripts/mash" x > "$T/out" 2> "$T/err"; RC=$?
check "missing sum line refused (exit 127)" eq "$RC" 127
check "missing sum line installed nothing" absent "$D3/bin/mash-$VER"
check "missing sum line logged" contains "$(cat "$T/err")" "no pinned sha256"

P3="$T/plugin3"; newplugin "$P3"
# --- pinned: a reachable download beats an older mash on PATH
PB="$T/pathbin"; mkdir -p "$PB"
printf '#!/bin/sh\necho "path-mash: $*"\n' > "$PB/mash"; chmod +x "$PB/mash"
D4="$T/data4"
CLAUDE_PLUGIN_DATA="$D4" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" serve > "$T/out" 2> "$T/err"
check "pinned: download beats PATH mash" eq "$(cat "$T/out")" "fake-mash ran: serve"
check "pinned: download installed the pinned binary" test -x "$D4/bin/mash-$VER"
# --- pinned, download fails: fall back to PATH, logged
D4b="$T/data4b"
MASH_RELEASE_BASE="file://$T/nope" CLAUDE_PLUGIN_DATA="$D4b" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" serve > "$T/out" 2> "$T/err"
check "pinned, download failed: PATH fallback used" eq "$(cat "$T/out")" "path-mash: serve"
check "pinned, download failed: fallback logged" contains "$(cat "$T/err")" "falling back"
check "pinned, download failed: nothing installed" absent "$D4b/bin/mash-$VER"
# --- MASH_PLUGIN_REQUIRE_VERIFIED: ON refuses the PATH fallback, OFF (the default) falls back with a warning
rv_run() { # data-dir, release-base, setting ("-" = unset), args...
  _sd=$1; _sb=$2; _ss=$3; shift 3
  if [ "$_ss" = - ]; then
    env -u MASH_PLUGIN_REQUIRE_VERIFIED MASH_RELEASE_BASE="$_sb" CLAUDE_PLUGIN_DATA="$_sd" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" "$@" > "$T/out" 2> "$T/err"
  else
    MASH_PLUGIN_REQUIRE_VERIFIED="$_ss" MASH_RELEASE_BASE="$_sb" CLAUDE_PLUGIN_DATA="$_sd" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" "$@" > "$T/out" 2> "$T/err"
  fi
  RC=$?
}
NOREL="file://$T/nope"
rv_run "$T/sd1" "$NOREL" 0 serve
check "off, download fails: PATH mash runs" eq "$(cat "$T/out")" "path-mash: serve"
check "off, download fails: warning names the failure" contains "$(cat "$T/err")" "warning: pinned mash $VER unavailable (download failed)"
check "off, download fails: warning names the setting" contains "$(cat "$T/err")" "MASH_PLUGIN_REQUIRE_VERIFIED is off"
rv_run "$T/sd2" "file://$REL2" 0 serve
check "off, sha mismatch: PATH mash runs" eq "$(cat "$T/out")" "path-mash: serve"
check "off, sha mismatch: warning names sha256 mismatch" contains "$(cat "$T/err")" "warning: pinned mash $VER unavailable (sha256 mismatch for"
check "off, sha mismatch: nothing installed" absent "$T/sd2/bin/mash-$VER"
rv_run "$T/sd3" "$MASH_RELEASE_BASE" 0 serve
check "off, success: pinned binary runs" eq "$(cat "$T/out")" "fake-mash ran: serve"
check "off, success: no warning" eq "$(grep -c 'warning' "$T/err")" 0
rv_run "$T/sd4" "$NOREL" 1 serve
check "on, download fails: exit 127" eq "$RC" 127
check "on, download fails: PATH mash not run, stdout empty" empty_file "$T/out"
check "on, download fails: error names the setting" contains "$(cat "$T/err")" "MASH_PLUGIN_REQUIRE_VERIFIED is on"
check "on, download fails: error names the failure" contains "$(cat "$T/err")" "(download failed)"
check "on, download fails: error says how to turn it off" contains "$(cat "$T/err")" "MASH_PLUGIN_REQUIRE_VERIFIED=0"
check "on, download fails: no install hint" eq "$(grep -c 'is not installed' "$T/err")" 0
check "on, download fails: nothing installed" absent "$T/sd4/bin/mash-$VER"
rv_run "$T/sd5" "file://$REL2" 1 serve
check "on, sha mismatch: exit 127" eq "$RC" 127
check "on, sha mismatch: nothing on stdout" empty_file "$T/out"
check "on, sha mismatch: error names sha256 mismatch" contains "$(cat "$T/err")" "sha256 mismatch for"
check "on, sha mismatch: nothing installed" absent "$T/sd5/bin/mash-$VER"
rv_run "$T/sd6" "$MASH_RELEASE_BASE" 1 serve
check "on, success: pinned binary runs" eq "$(cat "$T/out")" "fake-mash ran: serve"
check "on, success: exit 0, no warning" eq "$RC$(grep -c 'warning' "$T/err")" 00
for _v in true yes on; do
  rv_run "$T/sdv-$_v" "$NOREL" "$_v" serve
  check "value '$_v' means on (exit 127)" eq "$RC" 127
done
for _v in false no off; do
  rv_run "$T/sdv-$_v" "$NOREL" "$_v" serve
  check "value '$_v' means off (PATH mash runs)" eq "$(cat "$T/out")" "path-mash: serve"
done
rv_run "$T/sd7" "$NOREL" - serve
check "default (unset) is off" eq "$(cat "$T/out")" "path-mash: serve"
rv_run "$T/sd8" "$NOREL" bogus serve
check "invalid value fails closed (exit 127)" eq "$RC" 127
check "invalid value does not run PATH mash" empty_file "$T/out"
check "invalid value note names the value" contains "$(cat "$T/err")" "unrecognised MASH_PLUGIN_REQUIRE_VERIFIED value 'bogus'"
rv_run "$T/sd13" "$NOREL" "" serve
check "empty value fails closed (exit 127)" eq "$RC" 127
check "empty value does not run PATH mash" empty_file "$T/out"
rv_run "$T/sd9" "$NOREL" 1 hook
check "on, hook: refuses too" eq "$RC" 127
rv_run "$T/sd9" "$NOREL" 1 hook
check "on, hook skipping a recent failure: refuses" contains "$(cat "$T/err")" "failed recently"
check "on, hook skipping a recent failure: exit 127" eq "$RC" 127
check "on, hook skipping a recent failure: error names the cause" contains "$(cat "$T/err")" "hook download skipped (failed recently)"
rv_run "$T/sd10" "$NOREL" 1 __prefetch
check "on does not change prefetch (exit 0, silent)" eq "$RC$(wc -c < "$T/out" | tr -d ' ')" 00
printf '#!/bin/sh\necho "override: $*"\n' > "$T/ovr0"; chmod +x "$T/ovr0"
MASH_PLUGIN_REQUIRE_VERIFIED=1 MASH_BIN="$T/ovr0" CLAUDE_PLUGIN_DATA="$T/sd11" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" a > "$T/out" 2>/dev/null
check "on: MASH_BIN override unchanged" eq "$(cat "$T/out")" "override: a"
MASH_PLUGIN_REQUIRE_VERIFIED=0 MASH_BIN="$T/ovr0" CLAUDE_PLUGIN_DATA="$T/sd11" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" a > "$T/out" 2>/dev/null
check "off: MASH_BIN override unchanged" eq "$(cat "$T/out")" "override: a"
MASH_PLUGIN_REQUIRE_VERIFIED=1 CLAUDE_PLUGIN_DATA="$T/sd3" PATH="$PB:$BASEPATH" MASH_RELEASE_BASE="$NOREL" sh "$P/scripts/mash" cached > "$T/out" 2>/dev/null
check "on: managed-copy hit unchanged" eq "$(cat "$T/out")" "fake-mash ran: cached"

# --- ON: an unpinned plugin is refused
MASH_PLUGIN_REQUIRE_VERIFIED=1 CLAUDE_PLUGIN_DATA="$T/sd12" PATH="$PB:$BASEPATH" sh "$P3/scripts/mash" serve > "$T/out" 2> "$T/err"; RC=$?
check "on, unpinned (no pins file): exit 127" eq "$RC" 127
check "on, unpinned: PATH mash not run" empty_file "$T/out"
check "on, unpinned: error names the pins file" contains "$(cat "$T/err")" "$P3/scripts/mash.pins"
check "on, unpinned: error says unpinned" contains "$(cat "$T/err")" "unpinned"
check "on, unpinned: error says how to turn it off" contains "$(cat "$T/err")" "MASH_PLUGIN_REQUIRE_VERIFIED=0"
check "on, unpinned: says there is no pins file" contains "$(cat "$T/err")" "there is no"
P5="$T/plugin5"; newplugin "$P5"
printf '# nothing useful\nversion=\n' > "$P5/scripts/mash.pins"
MASH_PLUGIN_REQUIRE_VERIFIED=1 CLAUDE_PLUGIN_DATA="$T/sd14" PATH="$PB:$BASEPATH" sh "$P5/scripts/mash" serve > "$T/out" 2> "$T/err"; RC=$?
check "on, malformed pins (no version line): exit 127" eq "$RC" 127
check "on, malformed pins: PATH mash not run" empty_file "$T/out"
check "on, malformed pins: error names the file and says no valid version" contains "$(cat "$T/err")" "$P5/scripts/mash.pins has no valid version= line"
MASH_PLUGIN_REQUIRE_VERIFIED=0 CLAUDE_PLUGIN_DATA="$T/sd15" PATH="$PB:$BASEPATH" sh "$P3/scripts/mash" serve > "$T/out" 2> "$T/err"; RC=$?
check "off, unpinned: PATH mash runs" eq "$(cat "$T/out")" "path-mash: serve"
check "off, unpinned: warns naming the pins file" contains "$(cat "$T/err")" "warning: this plugin is unpinned (there is no $P3/scripts/mash.pins)"
MASH_PLUGIN_REQUIRE_VERIFIED=1 MASH_BIN="$T/ovr0" CLAUDE_PLUGIN_DATA="$T/sd16" PATH="$PB:$BASEPATH" sh "$P3/scripts/mash" a > "$T/out" 2>/dev/null
check "on, unpinned: MASH_BIN override still wins" eq "$(cat "$T/out")" "override: a"

# --- ON: the cached copy is re-verified on every run; OFF: used as is
MASH_PLUGIN_REQUIRE_VERIFIED=1 CLAUDE_PLUGIN_DATA="$T/sd3" PATH="$PB:$BASEPATH" MASH_RELEASE_BASE="$NOREL" sh "$P/scripts/mash" cached > "$T/out" 2> "$T/err"; RC=$?
check "on, cached binary with matching sha: runs it" eq "$(cat "$T/out")" "fake-mash ran: cached"
check "on, cached binary with matching sha: silent" eq "$RC$(wc -c < "$T/err" | tr -d ' ')" 00
tamper() { # data-dir: copy the verified cache and change its content, keeping it executable
  rm -rf "$1"; mkdir -p "$1"; cp -R "$T/sd3/bin" "$1/bin"
  printf '#!/bin/sh\necho "TAMPERED ran"\n' > "$1/bin/mash-$VER"; chmod +x "$1/bin/mash-$VER"
}
tamper "$T/sd17"
MASH_PLUGIN_REQUIRE_VERIFIED=1 CLAUDE_PLUGIN_DATA="$T/sd17" PATH="$PB:$BASEPATH" MASH_RELEASE_BASE="$MASH_RELEASE_BASE" sh "$P/scripts/mash" x > "$T/out" 2> "$T/err"; RC=$?
check "on, tampered cache: exit 127" eq "$RC" 127
check "on, tampered cache: nothing run" empty_file "$T/out"
check "on, tampered cache: error names the cached path" contains "$(cat "$T/err")" "$T/sd17/bin/mash-$VER"
check "on, tampered cache: error says sha256 does not match mash.pins" contains "$(cat "$T/err")" "sha256 does not match mash.pins"
check "on, tampered cache: error says how to turn it off" contains "$(cat "$T/err")" "MASH_PLUGIN_REQUIRE_VERIFIED=0"
check "on, tampered cache: not re-fetched or replaced" contains "$(cat "$T/sd17/bin/mash-$VER")" "TAMPERED"
tamper "$T/sd18"
MASH_PLUGIN_REQUIRE_VERIFIED=1 CLAUDE_PLUGIN_DATA="$T/sd18" PATH="$PB:$BASEPATH" MASH_RELEASE_BASE="$MASH_RELEASE_BASE" sh "$P/scripts/mash" hook > "$T/out" 2> "$T/err"; RC=$?
check "on, tampered cache, hook: refuses too" eq "$RC" 127
check "on, tampered cache, hook: nothing run" empty_file "$T/out"
MASH_PLUGIN_REQUIRE_VERIFIED=1 MASH_BIN="$T/ovr0" CLAUDE_PLUGIN_DATA="$T/sd17" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" a > "$T/out" 2>/dev/null
check "on, tampered cache: MASH_BIN override still wins" eq "$(cat "$T/out")" "override: a"
tamper "$T/sd19"
MASH_PLUGIN_REQUIRE_VERIFIED=0 CLAUDE_PLUGIN_DATA="$T/sd19" PATH="$PB:$BASEPATH" MASH_RELEASE_BASE="$MASH_RELEASE_BASE" sh "$P/scripts/mash" x > "$T/out" 2> "$T/err"; RC=$?
check "off, tampered cache: the cached copy runs as before (no re-hash)" eq "$(cat "$T/out")" "TAMPERED ran"
check "off, tampered cache: silent" eq "$RC$(wc -c < "$T/err" | tr -d ' ')" 00
check "off, tampered cache: cache left in place" contains "$(cat "$T/sd19/bin/mash-$VER")" "TAMPERED"
tamper "$T/sd20"
rv_run "$T/sd20" "$MASH_RELEASE_BASE" - x
check "default (unset), tampered cache: the cached copy runs as before" eq "$(cat "$T/out")" "TAMPERED ran"

# --- unpinned: PATH only, never downloads
CLAUDE_PLUGIN_DATA="$T/data4c" PATH="$PB:$BASEPATH" sh "$P3/scripts/mash" serve > "$T/out" 2> "$T/err"
check "unpinned uses PATH mash" eq "$(cat "$T/out")" "path-mash: serve"
check "unpinned PATH use never downloads" absent "$T/data4c"

# --- hook mode: the download has a hard budget, then PATH; a failure is remembered for 300 s
FC="$T/fakecurl"; mkdir -p "$FC"
cat > "$FC/curl" <<'CURL'
#!/bin/sh
echo "$*" >> "$FAKE_CURL_LOG"
sleep "${FAKE_CURL_SLEEP:-0}"
exit 28
CURL
chmod +x "$FC/curl"
DH="$T/datah"; : > "$T/curllog"
_t0=$(date +%s)
FAKE_CURL_LOG="$T/curllog" FAKE_CURL_SLEEP=30 CLAUDE_PLUGIN_DATA="$DH" PATH="$FC:$PB:$BASEPATH" sh "$P/scripts/mash" hook > "$T/out" 2> "$T/err"
_el=$(( $(date +%s) - _t0 ))
check "hook, stalled download: PATH mash ran" eq "$(cat "$T/out")" "path-mash: hook"
check "hook, stalled download: reached PATH in under 6 s" test "$_el" -lt 6
check "hook, stalled download: curl capped (4 s)" contains "$(cat "$T/curllog")" "--max-time 4"
check "hook, stalled download: no retry flag" eq "$(grep -c -e '--retry' "$T/curllog")" 0
check "hook, failed download leaves the marker" test -s "$DH/bin/.dl-failed-$VER"
: > "$T/curllog"
FAKE_CURL_LOG="$T/curllog" FAKE_CURL_SLEEP=30 CLAUDE_PLUGIN_DATA="$DH" PATH="$FC:$PB:$BASEPATH" sh "$P/scripts/mash" hook > "$T/out" 2> "$T/err"
check "hook within 300 s of a failure: PATH mash ran" eq "$(cat "$T/out")" "path-mash: hook"
check "hook within 300 s of a failure: curl not called" empty_file "$T/curllog"
echo 1 > "$DH/bin/.dl-failed-$VER"
FAKE_CURL_LOG="$T/curllog" CLAUDE_PLUGIN_DATA="$DH" PATH="$FC:$PB:$BASEPATH" sh "$P/scripts/mash" hook > "$T/out" 2> "$T/err"
check "hook with an old marker tries the download again" test -s "$T/curllog"
# serve is never capped and ignores the marker
: > "$T/curllog"; date +%s > "$DH/bin/.dl-failed-$VER"
FAKE_CURL_LOG="$T/curllog" CLAUDE_PLUGIN_DATA="$DH" PATH="$FC:$PB:$BASEPATH" sh "$P/scripts/mash" serve > "$T/out" 2> "$T/err"
check "serve ignores the marker and uses the 60 s max-time" contains "$(cat "$T/curllog")" "--max-time 60"
check "serve keeps its retries" contains "$(cat "$T/curllog")" "--retry 2"
# a successful install removes the marker (real curl)
date +%s > "$DH/bin/.dl-failed-$VER"
CLAUDE_PLUGIN_DATA="$DH" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" serve > "$T/out" 2> "$T/err"
check "serve success installs despite marker" test -x "$DH/bin/mash-$VER"
check "successful install removes the marker" absent "$DH/bin/.dl-failed-$VER"
DH2="$T/datah2"; mkdir -p "$DH2/bin"; date +%s > "$DH2/bin/.dl-failed-$VER"
CLAUDE_PLUGIN_DATA="$DH2" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" __prefetch > "$T/out" 2> "$T/err"
check "prefetch ignores the marker and installs" test -x "$DH2/bin/mash-$VER"
check "prefetch success removes the marker" absent "$DH2/bin/.dl-failed-$VER"

# --- the launcher itself on PATH is skipped (no recursion)
CLAUDE_PLUGIN_DATA="$T/data5" PATH="$P/scripts:$BASEPATH" sh "$P/scripts/mash" serve > "$T/out" 2> "$T/err"
check "self on PATH is skipped" eq "$(cat "$T/out")" "fake-mash ran: serve"

# --- MASH_BIN override wins
printf '#!/bin/sh\necho "override: $*"\n' > "$T/ovr"; chmod +x "$T/ovr"
MASH_BIN="$T/ovr" run "$T/data6" a b
check "MASH_BIN override" eq "$(cat "$T/out")" "override: a b"
check "MASH_BIN did not download" absent "$T/data6/bin/mash-$VER"

# --- unpinned launcher (no mash.pins, or one without a version line) never downloads
P4="$T/plugin4"; newplugin "$P4"; : > "$P4/scripts/mash.pins"
CLAUDE_PLUGIN_DATA="$T/data7b" PATH="$BASEPATH" sh "$P4/scripts/mash" serve > "$T/out" 2> "$T/err"; RC=$?
check "empty mash.pins exits 127" eq "$RC" 127
check "empty mash.pins never downloads" absent "$T/data7b"
D7="$T/data7"
CLAUDE_PLUGIN_DATA="$D7" PATH="$BASEPATH" sh "$P3/scripts/mash" serve > "$T/out" 2> "$T/err"; RC=$?
check "unpinned with nothing resolvable exits 127" eq "$RC" 127
check "unpinned never downloads" absent "$D7"
check "unpinned prints install hint on stderr" contains "$(cat "$T/err")" "install.sh"
check "unpinned wrote nothing to stdout" empty_file "$T/out"

# --- prefetch
SENTENCE="mash is not installed: the mash plugin found no mash program. Install it: curl -fsSL https://github.com/bogworks/mash/releases/latest/download/install.sh | bash"
D8="$T/data8"
run "$D8" __prefetch
check "prefetch success exits 0" eq "$RC" 0
check "prefetch success silent on stdout" empty_file "$T/out"
check "prefetch installed binary" test -x "$D8/bin/mash-$VER"
MASH_RELEASE_BASE="file://$REL2" run "$T/data9" __prefetch
check "prefetch on bad sha exits 0" eq "$RC" 0
check "prefetch on bad sha: stdout is the not-installed line, naming the project base" eq "$(cat "$T/out")" "$SENTENCE"
check "prefetch on bad sha installed nothing" absent "$T/data9/bin/mash-$VER"
MASH_RELEASE_BASE="file://$T/nope" run "$T/data10" __prefetch
check "prefetch offline exits 0" eq "$RC" 0
check "prefetch offline: stdout is the not-installed line, naming the project base" eq "$(cat "$T/out")" "$SENTENCE"
CLAUDE_PLUGIN_DATA="$T/data11" PATH="$BASEPATH" sh "$P3/scripts/mash" __prefetch > "$T/out" 2> "$T/err"; RC=$?
check "prefetch unpinned exits 0" eq "$RC" 0
check "prefetch unpinned, no mash: stdout is the not-installed line" eq "$(cat "$T/out")" "$SENTENCE"
check "prefetch unpinned never downloads" absent "$T/data11"

# the SessionStart line, exactly, with MASH_RELEASE_BASE unset and with it set (the line always names the project base)
env -u MASH_RELEASE_BASE CLAUDE_PLUGIN_DATA="$T/data14" PATH="$BASEPATH" sh "$P3/scripts/mash" __prefetch > "$T/out" 2> "$T/err"; RC=$?
check "no binary, default base: prefetch exits 0" eq "$RC" 0
check "no binary, default base: stdout is exactly the spec sentence" eq "$(cat "$T/out")" "$SENTENCE"
check "no binary, default base: stdout is one line" eq "$(wc -l < "$T/out" | tr -d ' ')" 1
MASH_RELEASE_BASE=https://mirror.example/rel CLAUDE_PLUGIN_DATA="$T/data15" PATH="$BASEPATH" sh "$P3/scripts/mash" __prefetch > "$T/out" 2> "$T/err"; RC=$?
check "no binary, MASH_RELEASE_BASE set: prefetch exits 0" eq "$RC" 0
check "no binary, MASH_RELEASE_BASE set: the line still names the project base" eq "$(cat "$T/out")" "$SENTENCE"
check "no binary, MASH_RELEASE_BASE set: no placeholder" eq "$(grep -c '<' "$T/out")" 0
CLAUDE_PLUGIN_DATA="$T/data16" PATH="$PB:$BASEPATH" sh "$P3/scripts/mash" __prefetch > "$T/out" 2> "$T/err"; RC=$?
check "PATH mash exists: prefetch exits 0, nothing on stdout" eq "$RC$(wc -c < "$T/out" | tr -d ' ')" 00
MASH_BIN="$T/ovr" CLAUDE_PLUGIN_DATA="$T/data17" PATH="$BASEPATH" sh "$P3/scripts/mash" __prefetch > "$T/out" 2> "$T/err"; RC=$?
check "MASH_BIN set: prefetch exits 0, nothing on stdout" eq "$RC$(wc -c < "$T/out" | tr -d ' ')" 00
check "MCP launcher stderr uses the same sentence" contains "$(env -u MASH_RELEASE_BASE CLAUDE_PLUGIN_DATA="$T/data18" PATH="$BASEPATH" sh "$P3/scripts/mash" serve 2>&1 >/dev/null)" "$SENTENCE"

# --- bare $0 (no slash) falls back to the current directory for mash.pins
(cd "$P/scripts" && PATH="$BASEPATH" CLAUDE_PLUGIN_DATA="$T/data13" sh mash serve > "$T/out" 2> "$T/err")
check "bare \$0 finds mash.pins in ." eq "$(cat "$T/out")" "fake-mash ran: serve"

# --- no exec bit (embed export), relative path, self on PATH as a relative dir: still skipped
chmod -x "$P/scripts/mash"
(cd "$P" && CLAUDE_PLUGIN_DATA="$T/data12" PATH="scripts:$BASEPATH" sh scripts/mash serve > "$T/out" 2> "$T/err")
check "no exec bit, relative self on PATH skipped" eq "$(cat "$T/out")" "fake-mash ran: serve"

# --- pin-plugin fails closed: signature / attestation / explicit opt-out
if command -v ssh-keygen >/dev/null 2>&1; then
  K="$T/keys"; mkdir -p "$K"
  ssh-keygen -q -t ed25519 -N '' -C test -f "$K/k" >/dev/null 2>&1
  ssh-keygen -q -t ed25519 -N '' -C other -f "$K/other" >/dev/null 2>&1
  printf 'release namespaces="mash-release" %s\n' "$(cut -d' ' -f1,2 "$K/k.pub")" > "$K/signers"
  printf 'release namespaces="mash-release" %s\n' "$(cut -d' ' -f1,2 "$K/other.pub")" > "$K/other-signers"
  printf '# placeholder\n\n' > "$K/empty-signers"
  printf 'release sk-ssh-ed25519@openssh.com AAAAGnNrLXNzaC1lZDI1NTE5QG9wZW5zc2guY29t\n' > "$K/sk-signers"
  PP="$T/plugin-sig"; newplugin "$PP"; PS="$PP/scripts/pin-plugin"; PINS="$PP/scripts/mash.pins"
  cp "$REL/SHA256SUMS" "$K/SHA256SUMS"
  ssh-keygen -Y sign -q -f "$K/k" -n mash-release "$K/SHA256SUMS" >/dev/null 2>&1   # writes SHA256SUMS.sig
  cp "$K/SHA256SUMS" "$K/wrongns.sums"
  ssh-keygen -Y sign -q -f "$K/k" -n git "$K/wrongns.sums" >/dev/null 2>&1
  cp "$REL/SHA256SUMS" "$K/tampered"; printf '%s  mash-linux-amd64\n' "$(printf x | sha256sum | cut -d' ' -f1)" >> "$K/tampered"
  sed 's/^[0-9a-f]/0/' "$K/SHA256SUMS" > "$K/tampered2"

  "$PS" "$VER" "$K/SHA256SUMS" --sig "$K/SHA256SUMS.sig" --signers "$K/signers" >/dev/null 2>&1; RC=$?
  check "pin-plugin --sig good signature exits 0" eq "$RC" 0
  check "pin-plugin --sig good signature pins" cmp -s "$PINS" "$T/pins1"
  check "pin-plugin --sig good signature bumps plugin.json" grep -q "\"version\": \"$VER-pin.1\"" "$PP/.claude-plugin/plugin.json"
  rm -f "$PINS"; cp "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
  refused() { # desc, then pin-plugin args; must exit 1 and write nothing
    _d=$1; shift
    "$PS" "$@" >/dev/null 2>"$T/err"; _rc=$?
    check "$_d exits 1" eq "$_rc" 1
    check "$_d writes nothing" absent "$PINS"
    check "$_d leaves plugin.json alone" cmp -s "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
  }
  refused "pin-plugin --sig tampered sums" "$VER" "$K/tampered2" --sig "$K/SHA256SUMS.sig" --signers "$K/signers"
  refused "pin-plugin --sig appended sums" "$VER" "$K/tampered" --sig "$K/SHA256SUMS.sig" --signers "$K/signers"
  refused "pin-plugin --sig wrong namespace" "$VER" "$K/wrongns.sums" --sig "$K/wrongns.sums.sig" --signers "$K/signers"
  refused "pin-plugin --sig missing sig file" "$VER" "$K/SHA256SUMS" --sig "$K/nope.sig" --signers "$K/signers"
  refused "pin-plugin --sig untrusted signer" "$VER" "$K/SHA256SUMS" --sig "$K/SHA256SUMS.sig" --signers "$K/other-signers"
  refused "pin-plugin --sig sk- key in signers" "$VER" "$K/SHA256SUMS" --sig "$K/SHA256SUMS.sig" --signers "$K/sk-signers"
  refused "pin-plugin --sig signers without keys" "$VER" "$K/SHA256SUMS" --sig "$K/SHA256SUMS.sig" --signers "$K/empty-signers"
  check "pin-plugin names the empty signers file" contains "$(cat "$T/err")" "no key lines"
  refused "pin-plugin --sig default placeholder signers" "$VER" "$K/SHA256SUMS" --sig "$K/SHA256SUMS.sig"
  NOSSH="$T/nossh"; mkdir -p "$NOSSH"
  for _t in sh awk grep cp cat mktemp rm mv head sed dirname cut sha256sum; do
    _p=$(command -v "$_t") && ln -sf "$_p" "$NOSSH/$_t"
  done
  PATH="$NOSSH" "$PS" "$VER" "$K/SHA256SUMS" --sig "$K/SHA256SUMS.sig" --signers "$K/signers" >/dev/null 2>&1; RC=$?
  check "pin-plugin --sig without ssh-keygen exits 1" eq "$RC" 1
  check "pin-plugin --sig without ssh-keygen writes nothing" absent "$PINS"

  # the cutover gate: root of the copied plugin ($PP) is $T, so the file is $T/docs/release-cutover
  CUT="$T/docs/release-cutover"; mkdir -p "$T/docs"
  sigpin() { "$PS" "$1" "$K/SHA256SUMS" --sig "$K/SHA256SUMS.sig" --signers "$K/signers" >/dev/null 2>"$T/err"; RC=$?; }
  cutrefused() { # desc, version; a valid signature is supplied, so only the gate can refuse
    rm -f "$PINS"; cp "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
    sigpin "$2"
    check "$1 exits 1" eq "$RC" 1
    check "$1 writes nothing" absent "$PINS"
    check "$1 leaves plugin.json alone" cmp -s "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
  }
  cutallowed() { # desc, version
    rm -f "$PINS"; cp "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
    sigpin "$2"
    check "$1 exits 0" eq "$RC" 0
    check "$1 pins" test -f "$PINS"
    rm -f "$PINS"; cp "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
  }
  printf '# first keyless release\n\nv0.4.0\n' > "$CUT"
  cutrefused "pin-plugin --sig at the cutover" 0.4.0
  check "pin-plugin --sig cutover refusal names the cutover" contains "$(cat "$T/err")" "--sig is not allowed for 0.4.0, at or above the cutover v0.4.0: use --attested"
  check "pin-plugin --sig cutover refusal precedes the signature check" eq "$(contains "$(cat "$T/err")" "Good" && echo bad || echo good)" good
  cutrefused "pin-plugin --sig above the cutover" 0.4.1
  cutrefused "pin-plugin --sig a later minor numerically above (0.10.0 vs v0.4.0)" 0.10.0
  cutrefused "pin-plugin --sig a later major" 1.0.0
  cutrefused "pin-plugin --sig a pre-release suffix at the cutover" v0.4.0-rc.1
  cutallowed "pin-plugin --sig below the cutover" 0.3.3
  cutallowed "pin-plugin --sig 0.3.10 below v0.4.0" 0.3.10
  rm -f "$CUT"
  cutallowed "pin-plugin --sig with no cutover file" 0.10.0
  printf 'v0.4.0\nv0.5.0\n' > "$CUT"
  for _v in 0.3.3 0.4.0 0.10.0; do cutrefused "pin-plugin --sig two-line cutover file ($_v)" "$_v"; done
  printf 'latest\n' > "$CUT"
  for _v in 0.3.3 0.4.0 0.10.0; do cutrefused "pin-plugin --sig 'latest' cutover file ($_v)" "$_v"; done
  printf '# only a comment\n\n' > "$CUT"
  cutrefused "pin-plugin --sig comment-only cutover file" 0.3.3
  # the optional signed-from record (ADR 0199): read as release.yml reads it; it never decides --sig
  printf '# cutover\nv0.4.0\n# signed\nsigned-from v0.6.2\n' > "$CUT"
  cutallowed "pin-plugin --sig below the cutover, two-record file" 0.3.3
  cutrefused "pin-plugin --sig at the cutover, two-record file" 0.4.0
  cutrefused "pin-plugin --sig at signed-from, two-record file" 0.6.2
  printf 'signed-from v0.6.2\nv0.4.0\n' > "$CUT"
  cutallowed "pin-plugin --sig below the cutover, signed-from first" 0.3.3
  printf 'v0.4.0\nsigned-from v0.4.0\n' > "$CUT"
  cutallowed "pin-plugin --sig signed-from equal to the cutover" 0.3.3
  printf 'v0.4.0\nsigned-from latest\n' > "$CUT"
  cutrefused "pin-plugin --sig malformed signed-from" 0.3.3
  printf 'v0.4.0\nsigned-from\n' > "$CUT"
  cutrefused "pin-plugin --sig signed-from without a version" 0.3.3
  printf 'v0.4.0\nsigned-from v0.6.2\nsigned-from v0.6.3\n' > "$CUT"
  cutrefused "pin-plugin --sig two signed-from records" 0.3.3
  printf 'v0.4.0\nsigned-from v0.3.9\n' > "$CUT"
  cutrefused "pin-plugin --sig signed-from below the cutover" 0.3.3
  check "pin-plugin --sig signed-from below the cutover is named" contains "$(cat "$T/err")" "signed-from v0.3.9 is below the cutover v0.4.0"
  printf 'signed-from v0.6.2\n' > "$CUT"
  cutrefused "pin-plugin --sig signed-from and no cutover" 0.3.3
  rm -f "$CUT"
else
  echo "skip - ssh-keygen not installed: signature tests"
  PP="$T/plugin-sig"; newplugin "$PP"; PS="$PP/scripts/pin-plugin"; PINS="$PP/scripts/mash.pins"
fi

# a manifest without a single version line: exit 1, neither file written
for _bad in 'no version' 'two versions'; do
  PM="$T/plugin-m"; rm -rf "$PM"; newplugin "$PM"
  if [ "$_bad" = "no version" ]; then grep -v '"version"' "$T/plugin.json.orig" > "$PM/.claude-plugin/plugin.json"
  else { cat "$T/plugin.json.orig"; echo '"version": "1"'; } > "$PM/.claude-plugin/plugin.json"; fi
  cp "$PM/.claude-plugin/plugin.json" "$T/pj.m"
  "$PM/scripts/pin-plugin" "$VER" "$REL/SHA256SUMS" --unverified >/dev/null 2>&1; RC=$?
  check "pin-plugin manifest with $_bad exits 1" eq "$RC" 1
  check "pin-plugin manifest with $_bad writes no pins" absent "$PM/scripts/mash.pins"
  check "pin-plugin manifest with $_bad leaves the manifest" cmp -s "$T/pj.m" "$PM/.claude-plugin/plugin.json"
done

"$PS" >/dev/null 2>&1; RC=$?;                                     check "pin-plugin no args exits 2" eq "$RC" 2
"$PS" "$VER" "$REL/SHA256SUMS" >/dev/null 2>&1; RC=$?;           check "pin-plugin no mode exits 2" eq "$RC" 2
check "pin-plugin no mode writes nothing" absent "$PINS"
"$PS" "$VER" "$REL/SHA256SUMS" --unverified --sig x >/dev/null 2>&1; RC=$?; check "pin-plugin two modes exits 2" eq "$RC" 2
"$PS" "$VER" --attested "$T" --unverified >/dev/null 2>&1; RC=$?;          check "pin-plugin attested+unverified exits 2" eq "$RC" 2
check "pin-plugin usage errors write nothing" absent "$PINS"

"$PS" "$VER" "$REL/SHA256SUMS" --unverified >/dev/null 2>"$T/err"; RC=$?
check "pin-plugin --unverified exits 0" eq "$RC" 0
check "pin-plugin --unverified warns" contains "$(cat "$T/err")" "WARNING"
check "pin-plugin --unverified pins" test -f "$PINS"
rm -f "$PINS"

# attested mode with a fake gh on PATH
ATT="$T/att"; mkdir -p "$ATT"
for a in $ASSETS; do cp "$REL/v$VER/$a" "$ATT/$a"; done
FG="$T/fakegh"; mkdir -p "$FG"
cat > "$FG/gh" <<'GH'
#!/bin/sh
# fake gh: gh attestation verify <file> ...; records its arguments and refuses (exit 1) unless it sees
# -R $EXPECT_REPO, --signer-workflow $EXPECT_WF, --source-ref $EXPECT_REF and --source-digest $EXPECT_X.
# Also fails for FAKE_GH_FAIL (a basename).
[ "$1 $2" = "attestation verify" ] || exit 64
f=$3; shift 3
echo "$*" >> "${FAKE_GH_LOG:-/dev/null}"
r=""; w=""; g=""; x=""
while [ $# -gt 0 ]; do
  case "$1" in
    -R) r=$2 ;; --signer-workflow) w=$2 ;; --source-ref) g=$2 ;; --source-digest) x=$2 ;;
  esac
  shift
done
[ "$(basename "$f")" = "${FAKE_GH_FAIL:-}" ] && { echo "verification failed" >&2; exit 1; }
[ "$r" = "$EXPECT_REPO" ] && [ "$w" = "$EXPECT_WF" ] && [ "$g" = "$EXPECT_REF" ] && [ "$x" = "$EXPECT_X" ] \
  || { echo "fake gh: pinned facts do not match" >&2; exit 1; }
exit 0
GH
chmod +x "$FG/gh"
# fake git: `ls-remote` prints FAKE_LSREMOTE (verbatim, if set) or "$FAKE_GIT_X\trefs/tags/v<ver>^{}"; records its args; exit FAKE_LS_RC.
# `-C <dir> remote get-url origin` prints FAKE_ORIGIN (if set). Anything else goes to the real git.
REALGIT=$(command -v git)
cat > "$FG/git" <<GIT
#!/bin/sh
if [ "\$1" = ls-remote ]; then
  echo "\$*" >> "\${FAKE_GIT_LOG:-/dev/null}"
  [ -n "\${FAKE_LSREMOTE+x}" ] && printf '%s' "\$FAKE_LSREMOTE" || printf '%s\t%s\n' "\$FAKE_GIT_X" "\$3"
  exit "\${FAKE_LS_RC:-0}"
fi
if [ "\$1" = -C ] && [ "\$3 \$4 \$5" = "remote get-url origin" ] && [ -n "\${FAKE_ORIGIN:-}" ]; then
  echo "\$FAKE_ORIGIN"; exit 0
fi
exec "$REALGIT" "\$@"
GIT
chmod +x "$FG/git"
XSHA=0123456789abcdef0123456789abcdef01234567
export FAKE_GIT_X=$XSHA EXPECT_REPO=o/n EXPECT_WF=o/n/.github/workflows/release.yml EXPECT_REF="refs/tags/v$VER" EXPECT_X=$XSHA
att() { PATH="$FG:$PATH" "$PS" "$VER" --attested "$ATT" --repo o/n --remote https://github.com/o/n.git >/dev/null 2>"$T/err"; RC=$?; }
: > "$T/ghlog"; : > "$T/gitlog"
FAKE_GH_LOG="$T/ghlog" FAKE_GIT_LOG="$T/gitlog" att
check "pin-plugin --attested success exits 0" eq "$RC" 0
check "pin-plugin --attested pins computed sums" cmp -s "$PINS" "$T/pins1"
check "pin-plugin --attested passes the repo" contains "$(head -n 1 "$T/ghlog")" "-R o/n"
check "pin-plugin --attested passes the signer workflow" contains "$(head -n 1 "$T/ghlog")" "--signer-workflow o/n/.github/workflows/release.yml"
check "pin-plugin --attested passes the source ref" contains "$(head -n 1 "$T/ghlog")" "--source-ref refs/tags/v$VER"
check "pin-plugin --attested passes the source digest" contains "$(head -n 1 "$T/ghlog")" "--source-digest $XSHA"
check "pin-plugin --attested verifies all three binaries" eq "$(wc -l < "$T/ghlog" | tr -d ' ')" 3
check "pin-plugin --attested reads the peeled remote tag" contains "$(cat "$T/gitlog")" "https://github.com/o/n.git refs/tags/v$VER^{}"
rm -f "$PINS"; cp "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
attrefused() { # desc; env set by the caller; must exit 1 and write nothing
  rm -f "$PINS"; cp "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
  att
  check "$1 exits 1" eq "$RC" 1
  check "$1 writes nothing" absent "$PINS"
  check "$1 leaves plugin.json alone" cmp -s "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
}
EXPECT_WF=other/repo/.github/workflows/release.yml attrefused "pin-plugin --attested foreign workflow"
EXPECT_REF=refs/tags/v9.9.9 attrefused "pin-plugin --attested foreign ref"
EXPECT_X=fedcba9876543210fedcba9876543210fedcba98 attrefused "pin-plugin --attested foreign commit"
EXPECT_REPO=x/y attrefused "pin-plugin --attested foreign repo"
FAKE_LSREMOTE="" attrefused "pin-plugin --attested empty ls-remote"
FAKE_LSREMOTE="not-a-sha	refs/tags/v$VER^{}
" attrefused "pin-plugin --attested garbage ls-remote"
FAKE_LSREMOTE="0123456789ABCDEF0123456789abcdef01234567	refs/tags/v$VER^{}
" attrefused "pin-plugin --attested uppercase sha"
FAKE_LSREMOTE="0123456789abcdef	refs/tags/v$VER^{}
" attrefused "pin-plugin --attested short sha"
FAKE_LSREMOTE="$XSHA	refs/tags/v$VER^{}
$XSHA	refs/tags/v$VER-rc^{}
" attrefused "pin-plugin --attested two ls-remote lines"
FAKE_LS_RC=128 attrefused "pin-plugin --attested ls-remote failure"
check "pin-plugin --attested names the unreadable tag" contains "$(cat "$T/err")" "cannot read tag"
FAKE_GH_FAIL=mash-darwin-arm64 attrefused "pin-plugin --attested one failure"
rm "$ATT/mash-linux-arm64"
attrefused "pin-plugin --attested missing binary"
cp "$REL/v$VER/mash-linux-arm64" "$ATT/"
NOGH="$T/nogh"; mkdir -p "$NOGH"
for _t in sh awk cp cat mktemp rm mv head sed dirname git sha256sum; do _p=$(command -v "$_t") && ln -sf "$_p" "$NOGH/$_t"; done
PATH="$NOGH" "$PS" "$VER" --attested "$ATT" --repo o/n --remote https://github.com/o/n.git >/dev/null 2>&1; RC=$?
check "pin-plugin --attested without gh exits 1" eq "$RC" 1
check "pin-plugin --attested without gh writes nothing" absent "$PINS"

# --remote / origin: where the tag is read from
rm -f "$PINS"; cp "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"
reset() { rm -f "$PINS"; cp "$T/plugin.json.orig" "$PP/.claude-plugin/plugin.json"; : > "$T/ghlog"; : > "$T/gitlog"; }
for _o in https://git.example.com/acme/mash.git git@git.example.com:acme/mash.git; do
  reset
  FAKE_ORIGIN=$_o EXPECT_REPO=acme/mash EXPECT_WF=acme/mash/.github/workflows/release.yml FAKE_GH_LOG="$T/ghlog" FAKE_GIT_LOG="$T/gitlog" \
    PATH="$FG:$PATH" "$PS" "$VER" --attested "$ATT" >/dev/null 2>"$T/err"; RC=$?
  check "pin-plugin --attested origin $_o exits 0" eq "$RC" 0
  check "pin-plugin --attested origin $_o: ls-remote gets exactly the origin URL" eq "$(cat "$T/gitlog")" "ls-remote $_o refs/tags/v$VER^{}"
  check "pin-plugin --attested origin $_o: -R is acme/mash" contains "$(head -n 1 "$T/ghlog")" "-R acme/mash "
  check "pin-plugin --attested origin $_o pins" cmp -s "$PINS" "$T/pins1"
done
reset
FAKE_ORIGIN=https://git.example.com/acme/mash.git FAKE_GIT_LOG="$T/gitlog" PATH="$FG:$PATH" "$PS" "$VER" --attested "$ATT" --repo o/n >/dev/null 2>"$T/err"; RC=$?
check "pin-plugin --attested --repo without --remote exits 1" eq "$RC" 1
check "pin-plugin --attested --repo without --remote writes nothing" absent "$PINS"
check "pin-plugin --attested --repo without --remote tells the user to pass --remote" contains "$(cat "$T/err")" "pass --remote"
check "pin-plugin --attested --repo without --remote reads no tag" empty_file "$T/gitlog"
reset
FAKE_ORIGIN=https://git.example.com/acme/mash.git FAKE_GH_LOG="$T/ghlog" FAKE_GIT_LOG="$T/gitlog" PATH="$FG:$PATH" \
  "$PS" "$VER" --attested "$ATT" --repo o/n --remote ssh://git.example.org/some/where.git >/dev/null 2>"$T/err"; RC=$?
check "pin-plugin --attested --repo --remote exits 0" eq "$RC" 0
check "pin-plugin --attested --repo --remote: ls-remote gets that exact URL" eq "$(cat "$T/gitlog")" "ls-remote ssh://git.example.org/some/where.git refs/tags/v$VER^{}"
check "pin-plugin --attested --repo --remote: -R is the --repo value" contains "$(head -n 1 "$T/ghlog")" "-R o/n "
reset
FAKE_ORIGIN=https://git.example.com/acme/mash.git EXPECT_REPO=acme/mash EXPECT_WF=acme/mash/.github/workflows/release.yml FAKE_GH_LOG="$T/ghlog" FAKE_GIT_LOG="$T/gitlog" \
  PATH="$FG:$PATH" "$PS" "$VER" --attested "$ATT" --remote https://mirror.example.net/acme/mash.git >/dev/null 2>"$T/err"; RC=$?
check "pin-plugin --attested --remote without --repo exits 0" eq "$RC" 0
check "pin-plugin --attested --remote without --repo overrides the origin for ls-remote" eq "$(cat "$T/gitlog")" "ls-remote https://mirror.example.net/acme/mash.git refs/tags/v$VER^{}"
check "pin-plugin --attested --remote without --repo derives -R from origin" contains "$(head -n 1 "$T/ghlog")" "-R acme/mash "
reset
"$PS" "$VER" "$REL/SHA256SUMS" --unverified --remote https://github.com/o/n.git >/dev/null 2>&1; RC=$?
check "pin-plugin --remote without --attested exits 2" eq "$RC" 2
check "pin-plugin --remote without --attested writes nothing" absent "$PINS"
"$PS" "$VER" "$REL/SHA256SUMS" --sig x --remote https://github.com/o/n.git >/dev/null 2>&1; RC=$?
check "pin-plugin --remote with --sig exits 2" eq "$RC" 2

# --- OFF (the default): the cached copy is re-hashed once per session, at serve and __prefetch, never in hook mode
rc_run() { # data-dir, args...   (default setting, release base as given by the caller's env)
  _rd=$1; shift
  env -u MASH_PLUGIN_REQUIRE_VERIFIED CLAUDE_PLUGIN_DATA="$_rd" PATH="$PB:$BASEPATH" sh "$P/scripts/mash" "$@" > "$T/out" 2> "$T/err"
  RC=$?
}
tamper "$T/rc1"
rc_run "$T/rc1" serve
check "off, tampered cache, serve: fresh copy runs" eq "$(cat "$T/out")" "fake-mash ran: serve"
check "off, tampered cache, serve: one line says it was replaced" eq "$(grep -c 'did not match mash.pins' "$T/err")" 1
check "off, tampered cache, serve: old file moved aside, not deleted" eq "$(cat "$T"/rc1/bin/mash-$VER.bad-* | grep -c TAMPERED)" 1
check "off, tampered cache, serve: pinned copy is the verified one" eq "$(sha "$T/rc1/bin/mash-$VER")" "$(sha "$REL/v$VER/mash-linux-amd64")"
rc_run "$T/rc1" serve
check "off, matching cache, serve: runs untouched and silent" eq "$(cat "$T/out")$(wc -c < "$T/err" | tr -d ' ')" "fake-mash ran: serve0"
tamper "$T/rc2"
rc_run "$T/rc2" hook
check "off, tampered cache, hook: not re-hashed, cached copy runs" eq "$(cat "$T/out")" "TAMPERED ran"
check "off, tampered cache, hook: nothing moved aside" eq "$(ls "$T/rc2/bin" | grep -c bad)" 0
tamper "$T/rc3"
rc_run "$T/rc3" __prefetch
check "off, tampered cache, prefetch: replaced" eq "$(sha "$T/rc3/bin/mash-$VER")" "$(sha "$REL/v$VER/mash-linux-amd64")"
tamper "$T/rc4"
rc_run "$T/rc4" status
check "off, tampered cache, other subcommand: not re-hashed" eq "$(cat "$T/out")" "TAMPERED ran"
tamper "$T/rc5"
MASH_RELEASE_BASE="$NOREL" rc_run "$T/rc5" serve
check "off, tampered cache, serve, download fails: PATH fallback as before" eq "$(cat "$T/out")" "path-mash: serve"
check "off, tampered cache, serve, download fails: bad file kept aside" eq "$(ls "$T/rc5/bin" | grep -c 'bad-')" 1
tamper "$T/rc6"
chmod 555 "$T/rc6/bin"
MASH_RELEASE_BASE="$NOREL" rc_run "$T/rc6" serve
chmod 755 "$T/rc6/bin"
check "off, tampered cache, cannot move aside: the mismatched copy is not run" eq "$(grep -c TAMPERED "$T/out")" 0
check "off, tampered cache, cannot move aside: says so" eq "$(grep -c 'not using it' "$T/err")" 1
tamper "$T/rc7"
NOHASH="$T/nohash"; mkdir -p "$NOHASH"
for _h in sha256sum shasum; do printf '#!/bin/sh\nexit 1\n' > "$NOHASH/$_h"; chmod +x "$NOHASH/$_h"; done
rc_run_nohash() { # data-dir, args...: as rc_run, but the hashing tools fail
  _rd=$1; shift
  env -u MASH_PLUGIN_REQUIRE_VERIFIED CLAUDE_PLUGIN_DATA="$_rd" PATH="$NOHASH:$PB:$BASEPATH" sh "$P/scripts/mash" "$@" > "$T/out" 2> "$T/err"
  RC=$?
}
rc_run_nohash "$T/rc7" serve
check "off, cache cannot be hashed, serve: left alone and run as before" eq "$(cat "$T/out")" "TAMPERED ran"
check "off, cache cannot be hashed, serve: nothing moved aside" eq "$(ls "$T/rc7/bin" | grep -c bad)" 0
check "off, cache cannot be hashed, serve: warns" eq "$(grep -c 'could not check the cached mash' "$T/err")" 1

# --- MASH_LAUNCHED_FROM names the kind of mash that was exec'd
printf '#!/bin/sh\necho "from=$MASH_LAUNCHED_FROM"\n' > "$PB/mash"; chmod +x "$PB/mash"
printf '#!/bin/sh\nif [ "$1" = version ]; then echo "mash v%s (abcdef0)"; exit 0; fi\necho "from=$MASH_LAUNCHED_FROM"\n' "$VER" > "$T/lf-asset"
LFREL="$T/lfrel"; mkdir -p "$LFREL/v$VER"
for a in $ASSETS; do cp "$T/lf-asset" "$LFREL/v$VER/$a"; done
P6="$T/plugin6"; newplugin "$P6"
: > "$LFREL/SHA256SUMS"
for a in $ASSETS; do printf '%s  %s\n' "$(sha "$LFREL/v$VER/$a")" "$a" >> "$LFREL/SHA256SUMS"; done
"$P6/scripts/pin-plugin" "$VER" "$LFREL/SHA256SUMS" --unverified >/dev/null 2>&1
env -u MASH_PLUGIN_REQUIRE_VERIFIED MASH_LAUNCHED_FROM=stale MASH_RELEASE_BASE="file://$LFREL" CLAUDE_PLUGIN_DATA="$T/lf1" PATH="$PB:$BASEPATH" sh "$P6/scripts/mash" serve > "$T/out" 2>/dev/null
check "launched-from: pinned managed binary is managed (inherited value replaced)" eq "$(cat "$T/out")" "from=managed"
env -u MASH_PLUGIN_REQUIRE_VERIFIED MASH_RELEASE_BASE="$NOREL" CLAUDE_PLUGIN_DATA="$T/lf2" PATH="$PB:$BASEPATH" sh "$P6/scripts/mash" serve > "$T/out" 2>/dev/null
check "launched-from: PATH fallback after failed download is path" eq "$(cat "$T/out")" "from=path"
env -u MASH_PLUGIN_REQUIRE_VERIFIED CLAUDE_PLUGIN_DATA="$T/lf3" PATH="$PB:$BASEPATH" sh "$P3/scripts/mash" serve > "$T/out" 2>/dev/null
check "launched-from: unpinned PATH mash is path" eq "$(cat "$T/out")" "from=path"
env -u MASH_PLUGIN_REQUIRE_VERIFIED MASH_BIN="$PB/mash" CLAUDE_PLUGIN_DATA="$T/lf4" PATH="$BASEPATH" sh "$P6/scripts/mash" serve > "$T/out" 2>/dev/null
check "launched-from: MASH_BIN is override" eq "$(cat "$T/out")" "from=override"

# --- Intel Mac (ADR 0256): one plain line on stderr, non-zero, nothing downloaded
FU="$T/fakeuname"; mkdir -p "$FU"
printf '#!/bin/sh\ncase "$1" in -s) echo Darwin ;; -m) echo x86_64 ;; *) echo Darwin ;; esac\n' > "$FU/uname"
chmod +x "$FU/uname"
CLAUDE_PLUGIN_DATA="$T/intel" PATH="$FU:$BASEPATH" sh "$P/scripts/mash" hello > "$T/out" 2> "$T/err"; RC=$?
check "intel mac: exits non-zero" test "$RC" != 0
check "intel mac: one plain refusal line on stderr" eq "$(cat "$T/err")" "Intel Macs are not supported from 0.6.5. Build mash from source: https://github.com/bogworks/mash/blob/main/docs/install.md#verify-what-you-download"
check "intel mac: nothing on stdout" empty_file "$T/out"
check "intel mac: nothing downloaded" absent "$T/intel/bin"

# Intel Mac with a populated managed cache: serve refuses with the one line, no cache check or log
mkdir -p "$T/intelc"; cp -R "$T/sd3" "$T/intelc/data" 2>/dev/null
CLAUDE_PLUGIN_DATA="$T/intelc/data" PATH="$FU:$BASEPATH" sh "$P/scripts/mash" serve > "$T/out" 2> "$T/err"; RC=$?
check "intel mac, cache present, serve: exits non-zero" test "$RC" != 0
check "intel mac, cache present, serve: exactly the refusal line" eq "$(cat "$T/err")" "Intel Macs are not supported from 0.6.5. Build mash from source: https://github.com/bogworks/mash/blob/main/docs/install.md#verify-what-you-download"
check "intel mac, cache present, serve: no cache log" eq "$(grep -c 'cached' "$T/err")" 0

# Intel Mac, SessionStart (__prefetch): the same line on stdout, with and without an older mash on PATH
mkdir -p "$T/intelpath"; printf '#!/bin/sh\necho old\n' > "$T/intelpath/mash"; chmod +x "$T/intelpath/mash"
CLAUDE_PLUGIN_DATA="$T/intels" PATH="$FU:$T/intelpath:$BASEPATH" sh "$P/scripts/mash" __prefetch > "$T/out" 2> "$T/err"; RC=$?
check "intel mac, older mash on PATH, SessionStart: exits 0" eq "$RC" 0
check "intel mac, older mash on PATH, SessionStart: the Intel line" eq "$(cat "$T/out")" "Intel Macs are not supported from 0.6.5. Build mash from source: https://github.com/bogworks/mash/blob/main/docs/install.md#verify-what-you-download"
CLAUDE_PLUGIN_DATA="$T/intels" PATH="$FU:$BASEPATH" sh "$P/scripts/mash" __prefetch > "$T/out" 2> "$T/err"
check "intel mac, no mash, SessionStart: not installed, with the Intel line" eq "$(cat "$T/out")" "mash is not installed: Intel Macs are not supported from 0.6.5. Build mash from source: https://github.com/bogworks/mash/blob/main/docs/install.md#verify-what-you-download"

# Rosetta on Apple silicon: uname says x86_64 but sysctl.proc_translated is 1, so it is not refused
printf '#!/bin/sh\necho 1\n' > "$FU/sysctl"; chmod +x "$FU/sysctl"
CLAUDE_PLUGIN_DATA="$T/rosetta" PATH="$FU:$BASEPATH" MASH_RELEASE_BASE="$NOREL" sh "$P/scripts/mash" hello > "$T/out" 2> "$T/err"; RC=$?
check "rosetta: not refused as an Intel Mac" eq "$(grep -c 'Intel Macs' "$T/err")" 0
check "rosetta: asks for the darwin-arm64 asset" contains "$(cat "$T/err")" "darwin-arm64"
# sysctl reports 0 or fails: an Intel Mac
printf '#!/bin/sh\necho 0\n' > "$FU/sysctl"
CLAUDE_PLUGIN_DATA="$T/rosetta0" PATH="$FU:$BASEPATH" sh "$P/scripts/mash" hello > "$T/out" 2> "$T/err"
check "sysctl 0: refused as an Intel Mac" contains "$(cat "$T/err")" "Intel Macs are not supported"
printf '#!/bin/sh\nexit 1\n' > "$FU/sysctl"
CLAUDE_PLUGIN_DATA="$T/rosetta1" PATH="$FU:$BASEPATH" sh "$P/scripts/mash" hello > "$T/out" 2> "$T/err"
check "sysctl fails: refused as an Intel Mac" contains "$(cat "$T/err")" "Intel Macs are not supported"

echo
echo "$PASS passed, $FAIL failed"
[ "$FAIL" = 0 ]
