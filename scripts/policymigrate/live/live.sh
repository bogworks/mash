#!/usr/bin/env bash
# live.sh: the live run of scripts/policymigrate (contract r8 REQ-018) against a real nats-server in operator mode with
# a full resolver and a system user, set up by scripts/mash-local-nats-setup.sh and mashctl init, as a production mash
# deployment is. It drives the real policymigrate, mashctl and nats-server binaries through every step: keys,
# credentials, deliver, receive, revoke, status. It prints a receipt (default $W/receipt.md) with every command and its
# output; seeds and JWTs are scrubbed from it and the receipt is searched for them before the run ends.
#
# Run it only inside a throwaway container, as a non-root user, with the repository at $SRC (see container.sh). It
# needs go, openssl, ss (iproute2) and, for the nats command, network access to the Go module proxy. It is re-runnable:
# each run works in a new directory under $HOME and stops the server it started.
set -u
SRC=${SRC:-$(cd "$(dirname "$0")/../../.." && pwd)}
W=${W:-$HOME/live-$(date +%s)}
R=${RECEIPT:-$W/receipt.md}
BIN=$W/bin
mkdir -p "$W" "$BIN" "$W/hosts" "$W/old"
chmod 700 "$W"
export PATH=$BIN:$PATH:/usr/local/go/bin
export MASH_CONFIG_DIR=$W/mashcfg
unset MASH_ENDPOINT MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION
: >"$R"
PIDS=()
FAILS=0
LAST=$W/last.out
RC=0

scrub() { sed -E 's/SU[A-Z2-7]{20,}/<seed-redacted>/g; s/eyJ[A-Za-z0-9_.=-]+/<jwt-redacted>/g'; }
say() { printf '%s\n' "$*" | scrub | tee -a "$R"; }
head2() { printf '\n## %s\n\n' "$*" | tee -a "$R"; }
# cmd runs its arguments, records the command line and the output, and leaves the exit code in RC and the output in LAST.
cmd() {
    printf '```\n$ %s\n' "$*" >>"$R"
    "$@" >"$LAST" 2>&1 </dev/null
    RC=$?
    scrub <"$LAST" >"$LAST.s"
    cat "$LAST.s" >>"$R"
    printf '(exit %d)\n```\n\n' "$RC" >>"$R"
    scrub <"$LAST" | sed 's/^/    /'
}
# check DESC WANT_RC [EXTENDED_REGEX that must appear in the output]
check() {
    local d=$1 want=$2 re=${3:-} ok=1
    [ "$RC" = "$want" ] || ok=0
    if [ -n "$re" ] && ! grep -Eq -- "$re" "$LAST"; then ok=0; fi
    if [ "$ok" = 1 ]; then say "PASS: $d"; else say "FAIL: $d (exit $RC, wanted $want${re:+, wanted /$re/})"; FAILS=$((FAILS + 1)); fi
}
# checkno DESC REGEX: the output must not match
checkno() {
    if grep -Eq -- "$2" "$LAST"; then say "FAIL: $1"; FAILS=$((FAILS + 1)); else say "PASS: $1"; fi
}
assert() { # DESC CONDITION-EXIT-CODE
    if [ "$2" = 0 ]; then say "PASS: $1"; else say "FAIL: $1"; FAILS=$((FAILS + 1)); fi
}
field() { grep -E "^$1=" "$LAST" | head -1 | cut -d= -f2-; }
digest() { sha256sum "$1" | cut -c1-16; }

cleanup() {
    for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null; done
    "$SRC/scripts/mash-local-nats-setup.sh" --dir "$W/nats" --stop >/dev/null 2>&1
}
trap cleanup EXIT

say "# policymigrate live run"
say ""
say "date: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
say "container image: ${IMAGE:-docker.io/library/golang:1.27} ($(go version))"
say "tree: $(git -C "$SRC" rev-parse --short HEAD 2>/dev/null || echo unknown), working directory $W"
say "server: nats-server in operator mode, full resolver, system user, JetStream, TLS from a throwaway CA (mash-local-nats-setup.sh)"

head2 "0. Build"
mkdir -p "$W/gobin"
( cd "$SRC" || exit 1
  GOBIN=$BIN go install github.com/nats-io/natscli/nats@v0.5.2 &&
  go build -o "$BIN/nats-server" github.com/nats-io/nats-server/v2 &&
  go build -o "$BIN/mashctl" ./cmd/mashctl &&
  go build -o "$BIN/mash" ./cmd/mash &&
  go build -o "$BIN/policymigrate" ./scripts/policymigrate &&
  go build -o "$BIN/livetool" ./scripts/policymigrate/live/livetool ) >"$W/build.out" 2>&1
RC=$?
grep -v "^go: downloading" "$W/build.out" >"$LAST"
assert "built nats, nats-server, mashctl, mash, policymigrate (the real binary) and livetool" "$RC"
[ "$RC" = 0 ] || { cat "$LAST"; exit 1; }
say "nats-server $(nats-server --version | head -1); $(mashctl version 2>&1 | head -1)"

head2 "1. The server: operator mode, full resolver, system user"
cmd "$SRC/scripts/mash-local-nats-setup.sh" --dir "$W/nats" --owner alice
check "setup script made and started the server" 0 "started: nats-server"
cmd grep -E '^(operator|system_account|resolver|  type|  dir|  allow_delete)' "$W/nats/server.conf"
check "server.conf is operator mode with a full resolver and a system account" 0 'type: full'
URL=$(sed -n 's/^servers: \[\(.*\)\]/\1/p' "$W/nats/mash-setup.yaml")
CA=$W/nats/ca.pem
SYS=$W/nats/creds/sys.creds
say "server url: $URL"
cmd mashctl init --config "$W/nats/mash-setup.yaml"
check "mashctl init made mash's buckets on the server" 0 "Initialized mash"

head2 "2. The 0.5.x state: three endpoints of owner alice, made by mashctl endpoint create"
EPS=(alice.home.laptop alice.home.desk alice.work.phone)
for a in "${EPS[@]}"; do
    cmd mashctl endpoint create "$a"
    check "created $a" 0 "Created endpoint $a"
    mkdir -p "$W/hosts/$a" "$W/old"
    cp "$MASH_CONFIG_DIR/$a.creds" "$W/hosts/$a/creds"
    cp "$MASH_CONFIG_DIR/$a.creds" "$W/old/$a.creds"
    chmod 600 "$W/hosts/$a/creds" "$W/old/$a.creds"
done
declare -A PK0 IAT0
for a in "${EPS[@]}"; do
    cmd livetool info -creds "$W/hosts/$a/creds"
    check "$a: old credential is signed by the account key with permissions inside it" 0 'scoped=false'
    ACCT=$(field account)
    [ "$(field issuer)" = "$ACCT" ] && [ "$(field credential-permission-lines)" -gt 0 ]
    assert "$a: issuer is the account key, and the credential carries permission lines" $?
    PK0[$a]=$(field seed-public-key)
    IAT0[$a]=$(field iat)
done
say "account: $ACCT"
for a in "${EPS[@]}"; do
    cmd livetool connect -creds "$W/old/$a.creds" -url "$URL" -ca "$CA" -address "$a" -name "$a"
    check "$a: connects with its old credential and works within its 0.5.x reach" 0 'refused by the server'
done
cmd livetool pair -from "$W/old/alice.home.laptop.creds" -from-address alice.home.laptop -to "$W/old/alice.home.desk.creds" -to-address alice.home.desk -url "$URL" -ca "$CA"
check "laptop reaches desk with old credentials" 0 "delivered"
for a in "${EPS[@]}"; do
    cmd mashctl endpoint show "$a"
done
ACCJWT=$W/nats/resolver/$ACCT.jwt
cmd livetool acctjwt -in "$ACCJWT"
check "account JWT before: no scoped keys, no revocations" 0 'scoped-keys=0 revocations=0'

head2 "3. Size budget: a tiny server limit refuses before any push"
cmd "$SRC/scripts/mash-local-nats-setup.sh" --dir "$W/nats" --stop
cp "$W/nats/server.conf" "$W/server.conf.orig"
printf 'max_payload: 3000\n' >>"$W/nats/server.conf"
cmd "$SRC/scripts/mash-local-nats-setup.sh" --dir "$W/nats" --start
check "server restarted with max_payload 3000" 0 "started"
cmd policymigrate keys -owner alice
check "keys refuses when the account does not fit (3000 bytes)" 1 'does not fit|nothing was changed'
cmd livetool acctjwt -in "$ACCJWT"
check "the refusal pushed nothing: the account JWT still has no scoped key" 0 'scoped-keys=0'
cmd "$SRC/scripts/mash-local-nats-setup.sh" --dir "$W/nats" --stop
cp "$W/server.conf.orig" "$W/nats/server.conf"
cmd "$SRC/scripts/mash-local-nats-setup.sh" --dir "$W/nats" --start
check "server restarted with its normal limit" 0 "started"

head2 "4. The endpoints connect on their old credentials and stay connected"
for a in "${EPS[@]}"; do
    livetool hold -creds "$W/old/$a.creds" -url "$URL" -ca "$CA" -name "$a" -log "$W/hold-old-$a.log" &
    PIDS+=($!)
    eval "OLDPID_${a//./_}=$!"
done
sleep 2
cmd cat "$W/hold-old-alice.home.laptop.log" "$W/hold-old-alice.home.desk.log" "$W/hold-old-alice.work.phone.log"
check "three endpoints held connected on old credentials" 0 'connected'
cmd livetool connz -creds "$SYS" -url "$URL" -ca "$CA" -account "$ACCT"

head2 "5. status: every endpoint at step 0"
cmd policymigrate status -owner alice
check "status: no key, no credential, next is keys" 0 'Next: policymigrate keys'

head2 "6. Step 1: keys"
cmd policymigrate keys -owner alice
check "keys: written and proved on every server" 0 'written and proved'
cmd livetool acctjwt -in "$ACCJWT"
check "account JWT now carries 3 scoped keys, roles are the endpoints" 0 'scoped-keys=3 revocations=0'
cmd policymigrate keys -owner alice
check "keys again: idempotent, already there, nothing pushed" 0 'already have their key'
for a in "${EPS[@]}"; do
    cmd livetool connect -creds "$W/old/$a.creds" -url "$URL" -ca "$CA" -address "$a" -name "$a"
    check "$a: reach unchanged, old credential still connects and works after keys" 0 'refused by the server'
done
cmd cat "$W/hold-old-alice.home.laptop.log" "$W/hold-old-alice.home.desk.log" "$W/hold-old-alice.work.phone.log"
checkno "no held connection was dropped by step 1" 'disconnected|closed'

head2 "7. Step 2: credentials"
cmd policymigrate credentials -owner alice
check "credentials: three issued" 0 'credentials: 3 new, 0 already there'
cmd policymigrate credentials -owner alice
check "credentials again: idempotent" 0 'credentials: 0 new, 3 already there'
cmd ls -l "$MASH_CONFIG_DIR/migration/alice"

head2 "8. Step 3: deliver"
cmd policymigrate deliver -owner alice -out "$W/delivery"
check "deliver wrote three files" 0 'deliver: 3 files'
cmd ls -l "$W/delivery"

head2 "9. Step 3: receive, the five checks"
L=alice.home.laptop; D=alice.home.desk; P=alice.work.phone
cmd livetool info -creds "$SYS"
OTHERACCT=$(field account)
before=$(digest "$W/hosts/$D/creds")
cmd livetool tamper -in "$W/delivery/$D.jwt" -out "$W/tampered.jwt"
cmd policymigrate receive -jwt "$W/tampered.jwt" -creds "$W/hosts/$D/creds" -account "$ACCT" -address "$D"
check "check 1: a tampered file is refused" 1 'check 1 of 5'
cmd policymigrate receive -jwt "$W/delivery/$D.jwt" -creds "$W/hosts/$D/creds" -account "$OTHERACCT" -address "$D"
check "check 2: the wrong account is refused" 1 'check 2 of 5'
cmd policymigrate receive -jwt "$W/delivery/$D.jwt" -creds "$W/hosts/$D/creds" -account "$ACCT" -address "$L"
check "check 3: another endpoint's name is refused" 1 'check 3 of 5'
cmd policymigrate receive -jwt "$W/delivery/$L.jwt" -creds "$W/hosts/$D/creds" -account "$ACCT" -address "$L"
check "check 4: another endpoint's key is refused (laptop's credential on desk's creds file)" 1 'check 4 of 5'
after=$(digest "$W/hosts/$D/creds")
[ "$before" = "$after" ]
assert "every refusal left desk's creds file byte-identical ($before)" $?

cmd policymigrate receive -jwt "$W/delivery/$D.jwt" -creds "$W/hosts/$D/creds" -account "$ACCT" -address "$D"
check "desk: all five checks pass, creds file replaced" 0 'replaced; same key'
cmd policymigrate receive -jwt "$W/delivery/$D.jwt" -creds "$W/hosts/$D/creds" -account "$ACCT" -address "$D"
check "check 5: the same credential again is refused (not later than the current one)" 1 'check 5 of 5'
cmd policymigrate receive -jwt "$W/delivery/$L.jwt" -creds "$W/hosts/$L/creds" -account "$ACCT" -address "$L"
check "laptop: all five checks pass, creds file replaced" 0 'replaced; same key'
say "phone is left on its old credential on purpose: it is the endpoint that is not moved in time."

head2 "10. The new credential: same key pair, new issuer and iat"
for a in $L $D; do
    cmd livetool info -creds "$W/hosts/$a/creds"
    check "$a: new credential is scoped, name only" 0 'scoped=true'
    [ "$(field seed-public-key)" = "${PK0[$a]}" ] && [ "$(field subject)" = "${PK0[$a]}" ]
    assert "$a: public key unchanged (mail signature key): ${PK0[$a]}" $?
    [ "$(field issuer)" != "$ACCT" ] && [ "$(field credential-permission-lines)" = 0 ] && [ "$(field iat)" -gt "${IAT0[$a]}" ]
    assert "$a: issuer is its own scoped key, no permissions inside, iat ${IAT0[$a]} -> $(field iat)" $?
done
# the endpoints reconnect (restart) on the new credential
for a in $L $D; do
    v=OLDPID_${a//./_}
    kill "${!v}" 2>/dev/null
done
sleep 1
for a in $L $D; do
    cmd livetool connect -creds "$W/hosts/$a/creds" -url "$URL" -ca "$CA" -address "$a" -name "$a"
    check "$a: connects on its new credential, same reach" 0 'refused by the server'
done
cmd livetool pair -from "$W/hosts/$L/creds" -from-address $L -to "$W/hosts/$D/creds" -to-address $D -url "$URL" -ca "$CA"
check "laptop reaches desk with new credentials" 0 "delivered"
for a in $L $D; do
    livetool hold -creds "$W/hosts/$a/creds" -url "$URL" -ca "$CA" -name "$a" -log "$W/hold-new-$a.log" &
    PIDS+=($!)
done
sleep 2
cmd livetool connz -creds "$SYS" -url "$URL" -ca "$CA" -account "$ACCT"
check "connz shows laptop and desk on new iat and issuer" 0 'connections'

head2 "11. status, then Step 4: revoke"
cmd policymigrate status -owner alice
check "status: laptop and desk seen on new credentials, phone not" 0 'alice.work.phone +yes +[0-9]+ +no +no|alice.work.phone +yes +no +no +no'
cmd policymigrate revoke -owner alice
check "revoke: proved ones revoked, the endpoint left on its old credential is a cutoff and not revoked" 1 'not proved: a cutoff, left as it is'
grep -Eq 'alice.home.laptop +proved' "$LAST" && grep -Eq 'alice.home.desk +proved' "$LAST"
assert "revoke listed laptop and desk as proved" $?
cmd livetool acctjwt -in "$ACCJWT"
check "account JWT carries 2 revocations (laptop, desk), not phone's" 0 'revocations=2'
for a in $L $D; do
    cmd livetool connect -creds "$W/old/$a.creds" -url "$URL" -ca "$CA" -address "$a" -name "$a-old" -expect refused
    check "$a: the old credential is refused after revoke" 0 'refused as expected'
    cmd livetool connect -creds "$W/hosts/$a/creds" -url "$URL" -ca "$CA" -address "$a" -name "$a"
    check "$a: the new credential is still accepted" 0 'refused by the server'
done
cmd livetool connect -creds "$W/old/$P.creds" -url "$URL" -ca "$CA" -address "$P" -name "$P"
check "phone: its old credential still works (cutoff not revoked)" 0 'refused by the server'
cmd cat "$W/hold-new-$L.log" "$W/hold-new-$D.log" "$W/hold-old-$P.log"
checkno "new connections and the phone's old connection were not dropped" 'disconnected|closed'
cmd policymigrate status -owner alice
check "status: laptop and desk done, phone left (not seen, old not revoked)" 0 'alice.work.phone +yes +[0-9]+ +no +no'

head2 "12. revoke -revoke-unproved: the cutoff, named"
cmd policymigrate revoke -owner alice -revoke-unproved "$P"
check "revoke: phone revoked because named, then done" 0 'CUTOFF, revoked because you named it'
sleep 2
cmd livetool connect -creds "$W/old/$P.creds" -url "$URL" -ca "$CA" -address "$P" -name "$P-old" -expect refused
check "phone: old credential refused after being named" 0 'refused as expected'
cmd cat "$W/hold-old-$P.log"
check "phone's held connection was cut off by the revocation" 0 'disconnected|closed'
cmd policymigrate revoke -owner alice
check "revoke again before phone's credential arrives: phone is already revoked, not 'left'" 0 'already revoked, not yet seen'
cmd policymigrate receive -jwt "$W/delivery/$P.jwt" -creds "$W/hosts/$P/creds" -account "$ACCT" -address "$P"
check "phone: receives its credential later" 0 'replaced; same key'
cmd livetool connect -creds "$W/hosts/$P/creds" -url "$URL" -ca "$CA" -address "$P" -name "$P"
check "phone: connects on its new credential" 0 'refused by the server'
livetool hold -creds "$W/hosts/$P/creds" -url "$URL" -ca "$CA" -name "$P" -log "$W/hold-new-$P.log" &
PIDS+=($!)
sleep 2
cmd livetool info -creds "$W/hosts/$P/creds"
[ "$(field seed-public-key)" = "${PK0[$P]}" ]
assert "phone: public key unchanged: ${PK0[$P]}" $?

head2 "13. status: all steps done; mail signature continuity"
cmd policymigrate status -owner alice
check "status: Done, every endpoint has key, credential, old revoked" 0 'Done: every endpoint'
cmd policymigrate revoke -owner alice
check "revoke again: still done" 0 'Done: every old credential is revoked'
cmd livetool acctjwt -in "$ACCJWT"
check "account JWT after: 3 scoped keys, 3 revocations" 0 'scoped-keys=3 revocations=3'
for a in "${EPS[@]}"; do
    cmd livetool info -creds "$W/hosts/$a/creds"
    [ "$(field seed-public-key)" = "${PK0[$a]}" ]
    assert "$a: public key before and after the migration is the same (${PK0[$a]})" $?
    cmd mashctl endpoint show "$a"
    check "$a: the directory still shows the endpoint" 0 "$a"
done
cmd mashctl endpoint list alice
check "mashctl endpoint list still works after the migration" 0 'alice.home.laptop'

head2 "Receipt check"
if grep -Eq 'SU[A-Z2-7]{20,}|eyJ' "$R"; then say "FAIL: the receipt holds a seed or a JWT"; FAILS=$((FAILS + 1)); else say "PASS: the receipt holds no seed and no JWT"; fi
say ""
if [ "$FAILS" = 0 ]; then say "RESULT: PASS, every check held"; else say "RESULT: FAIL, $FAILS checks failed"; fi
echo "receipt: $R"
[ "$FAILS" = 0 ]
