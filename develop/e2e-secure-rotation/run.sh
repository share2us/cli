#!/bin/bash
# Real-key E2E of automatic Secure ShareNet key rotation by the CLI daemon, on STAGING only.
# Needs: docker access to the staging stack (staging-postgres, network share2us-staging, api at
# http://api:8080) and the three binaries built by build.sh. No fakes: every device has a real
# X25519 device key, real account keys (s2u keys enrol), real wraps; the daemon is the real
# `s2u daemon run`. Reaches staging only through docker (the tailnet hostnames do not route).
#   WORK=/tmp/rot S2U=... SEED=... APICALL=... ./run.sh        (KEEP=1 skips the cleanup)
# Takes about 13 minutes: the negative cases need two scheduler ticks (the job runs ~30 s
# after daemon start, then every 5 min).
HERE=$(cd "$(dirname "$0")" && pwd)
source "$HERE/lib.sh"
export WORK S2U SEED APICALL PFX NET
: > "$EVID"
savelogs() { mkdir -p "${WORK%/}.logs"; for f in "$WORK"/*/d*.log "$WORK"/*/notify.log; do [ -f "$f" ] && cp "$f" "${WORK%/}.logs/$(basename "$(dirname "$f")").$(basename "$f")"; done; }
trap 'savelogs; [ -n "${KEEP:-}" ] || cleanup' EXIT
say "== secure rotation E2E $(date -u +%FT%TZ) (staging; schema $(PSQL -c 'select max(version) from schema_migrations'))"
cleanup

say "-- setup: 11 devices, each with its own seeded account (Pro), isolated HOME/XDG"
for d in $ALL_DEVS; do dev_up "$d" "$(email_of "$d")" >/dev/null 2>&1; fake_notify "$d"; done
for d in a b c d a1 a2 a3 a4 a5 b3 v; do s "$d" keys enrol >/dev/null 2>&1 || bad "enrol $d"; done
check "all 11 accounts hold an account key on a real device" eq "$(PSQL -c "select count(*) from account_keys k join users u on u.account_id=k.account_id where u.email like 'sec-rot-%@example.test' and u.email not like 'sec-rot-pw-%'")" 11

# ---- main scenario (owner a, members b and c; c is removed) ---------------------------------
echo "old file, epoch 1, $(date +%s)" > "$WORK/a/old.txt"; echo "new file, epoch 2, $(date +%s)" > "$WORK/a/new.txt"
M=$(mknet a rot-e2e-main); say "-- main: net ${M:0:8}"
join_net a rot-e2e-main "$M" b contributor && join_net a rot-e2e-main "$M" c contributor
trust a "$M" "$(acct b)" >/dev/null; trust a "$M" "$(acct c)" >/dev/null; trust b "$M" "$(acct a)" >/dev/null; trust c "$M" "$(acct a)" >/dev/null
check "A trusted B and C explicitly (s2u keys trust)" s a keys members "$M"
post a "$M" old.txt
check "A's post created epoch 1 (state: epoch needs_rotation members = $(state "$M" a))" eq "$(state "$M" a)" "1 false 3"
OLD=$(file_id b "$M" old.txt)
s b sharenet get "$M" "$OLD" -o /h/old.got >/dev/null 2>&1; s c sharenet get "$M" "$OLD" -o /h/old.got >/dev/null 2>&1
check "B decrypts A's epoch-1 file" same_file a old.txt b old.got
check "C decrypts A's epoch-1 file" same_file a old.txt c old.got
check "epoch-1 wraps exist for B and C" eq "$(epoch_wraps "$M" 1 b)$(epoch_wraps "$M" 1 c)" 11
s a sharenet rot-e2e-main remove "$(member_row "$M" c)" --yes >/dev/null
check "A removed C (CLI, device session, member row id): state = $(state "$M" a)" eq "$(state "$M" a)" "1 true 2"
r=$(api a POST /v1/uploads '{"file_name":"encrypted","size_bytes":10,"content_type":"application/octet-stream","sha256":"0000000000000000000000000000000000000000000000000000000000000000","sharenet_id":"'$M'","secure_epoch":1,"file_key_wrap":"'$(head -c 40 /dev/zero | base64)'","file_name_ct":"'$(head -c 40 /dev/zero | base64)'","secure_file_id":"AAAAAAAAAAAAAAAAAAAAAA"}')
check "post at the old epoch is refused 409 rotation_required" bash -c "echo '$r' | head -1 | grep -q 409 && echo '$r' | grep -q rotation_required"

# ---- negative nets ---------------------------------------------------------------------------
echo "n" > "$WORK/a1/f.txt"; for d in a2 a3 a4 a5; do echo "n" > "$WORK/$d/f.txt"; done
# n1: owner a1, members b (removed) and d (enrolled, joined AFTER epoch 1, never trusted by a1)
N1=$(mknet a1 rot-e2e-n1); join_net a1 rot-e2e-n1 "$N1" b contributor; trust a1 "$N1" "$(acct b)" >/dev/null; post a1 "$N1" f.txt
join_net a1 rot-e2e-n1 "$N1" d contributor
s a1 sharenet rot-e2e-n1 remove "$(member_row "$N1" b)" --yes >/dev/null
say "-- n1 untrusted member: net ${N1:0:8} state $(state "$N1" a1) (epoch needs members)"
# n2: owner a2, viewer v, contributor c (removed)
N2=$(mknet a2 rot-e2e-n2); join_net a2 rot-e2e-n2 "$N2" v viewer; join_net a2 rot-e2e-n2 "$N2" c contributor
trust a2 "$N2" "$(acct v)" >/dev/null; trust a2 "$N2" "$(acct c)" >/dev/null; post a2 "$N2" f.txt
trust v "$N2" "$(acct a2)" >/dev/null; s a2 keys sync >/dev/null 2>&1
s a2 sharenet rot-e2e-n2 remove "$(member_row "$N2" c)" --yes >/dev/null
say "-- n2 viewer: net ${N2:0:8} state $(state "$N2" a2); v wraps epoch1=$(epoch_wraps "$N2" 1 v)"
# n3: owner a3, contributor b3 that never got the epoch key (a3 never syncs), c removed
N3=$(mknet a3 rot-e2e-n3); join_net a3 rot-e2e-n3 "$N3" c contributor; trust a3 "$N3" "$(acct c)" >/dev/null; post a3 "$N3" f.txt
join_net a3 rot-e2e-n3 "$N3" b3 contributor
s a3 sharenet rot-e2e-n3 remove "$(member_row "$N3" c)" --yes >/dev/null
say "-- n3 no key: net ${N3:0:8} state $(state "$N3" a3); b3 wraps epoch1=$(epoch_wraps "$N3" 1 b3)"
# n4: owner a4 with the off switch
N4=$(mknet a4 rot-e2e-n4); join_net a4 rot-e2e-n4 "$N4" b contributor; join_net a4 rot-e2e-n4 "$N4" c contributor
trust a4 "$N4" "$(acct b)" >/dev/null; trust a4 "$N4" "$(acct c)" >/dev/null; post a4 "$N4" f.txt
s a4 sharenet rot-e2e-n4 remove "$(member_row "$N4" c)" --yes >/dev/null
say "-- n4 off switch: net ${N4:0:8} state $(state "$N4" a4)"
# n5: owner a5, a pending member d that a5 never reviewed, NO rotation needed (handover path only)
N5=$(mknet a5 rot-e2e-n5); join_net a5 rot-e2e-n5 "$N5" b contributor; trust a5 "$N5" "$(acct b)" >/dev/null; post a5 "$N5" f.txt
join_net a5 rot-e2e-n5 "$N5" d contributor
say "-- n5 pending untrusted member, no rotation: net ${N5:0:8} state $(state "$N5" a5)"

# ---- start the REAL daemons (all in parallel) ------------------------------------------------
T0=$(date +%s)
daemon_start a d.log; daemon_start a1 d.log; daemon_start v d.log; daemon_start b3 d.log
daemon_start a4 d.log --no-auto-rotate; daemon_start a5 d.log
say "-- daemons started (a, a1, v, b3, a4 --no-auto-rotate, a5)"

# main: first scheduler tick is ~30 s in
wait_for 150 bash -c "[ \"\$(source $HERE/lib.sh; state $M a)\" = '2 false 2' ]"
check "daemon of A rotated: state = $(state "$M" a) (epoch needs_rotation members)" eq "$(state "$M" a)" "2 false 2"
check "A's daemon logged the rotation once: $(dlog a d.log | grep 'rotated to' | short)" eq "$(count_lines a d.log 'rotated to key epoch 2')" 1
post a "$M" new.txt; check "posting resumed after the rotation (A posts new.txt)" test -n "$(file_id a "$M" new.txt)"
NEW=$(file_id b "$M" new.txt); s b sharenet get "$M" "$NEW" -o /h/new.got >/dev/null 2>&1
check "B decrypts the epoch-2 file" same_file a new.txt b new.got
s b sharenet get "$M" "$OLD" -o /h/old2.got >/dev/null 2>&1
check "the old (epoch-1) file is unaffected for B" same_file a old.txt b old2.got
s c sharenet get "$M" "$NEW" -o /h/c.new >/dev/null 2>&1; rc=$?
check "C cannot fetch/decrypt the epoch-2 file (rc=$rc, no output)" bash -c "[ $rc -ne 0 ] && [ ! -e $WORK/c/c.new ]"
check "C cannot even list the sharenet any more (404)" bash -c "api() { docker exec $PFX-c /apicall \"\$@\"; }; api GET /v1/sharenets/$M/secure | head -1 | grep -q 404"
check "no epoch-2 wrap exists for C (count $(epoch_wraps "$M" 2 c))" eq "$(epoch_wraps "$M" 2 c)" 0
check "epoch-2 wraps: exactly A and B ($(epoch_wraps_all "$M" 2))" eq "$(epoch_wraps_all "$M" 2)" 2
check "C's own epoch-1 wrap is still C's only key material (epoch 1 count $(epoch_wraps "$M" 1 c))" eq "$(epoch_wraps "$M" 1 c)" 1

# negatives need two ticks: ~30 s and ~6 min after start (the ticker is 30 s and a job is due when 300 s have passed, so the 2nd run lands at ~360 s)
while [ $(( $(date +%s) - T0 )) -lt 395 ]; do sleep 5; done
say "-- ~$(( $(date +%s) - T0 )) s after start: two scheduler ticks done"
say "n1 log: $(dlog a1 d.log | grep -v 'started' | short)"
say "n1 notifications: $(wc -l < "$WORK/a1/notify.log" 2>/dev/null || echo 0)"
eq "$(state "$N1" a1)" "1 true 2" && ok "n1: untrusted member D: daemon did NOT rotate (state $(state "$N1" a1))" || bad "n1 rotated or state odd: $(state "$N1" a1)"
check "n1: the rotation refusal was logged once (not per tick)" eq "$(count_lines a1 d.log 'not rotating')" 1
check "n1: exactly one notification fired" eq "$(wc -l < "$WORK/a1/notify.log" 2>/dev/null || echo 0)" 1
say "n5 log: $(dlog a5 d.log | grep -v 'started' | short)"
check "n5: a pending unreviewed member logs the hand-over refusal once over two ticks" eq "$(count_lines a5 d.log 'not handing')" 1
check "n5: exactly one notification over two ticks" eq "$(wc -l < "$WORK/a5/notify.log" 2>/dev/null || echo 0)" 1
say "n2 log: $(dlog v d.log | grep -v 'started' | short)"
check "n2: viewer device never rotated (state $(state "$N2" a2))" eq "$(state "$N2" a2)" "1 true 2"
check "n2: viewer logged its role refusal once" eq "$(count_lines v d.log "can't do it")" 1
say "n3 log: $(dlog b3 d.log | grep -v 'started' | short)"
check "n3: device without the key did not rotate (state $(state "$N3" a3))" eq "$(state "$N3" a3)" "1 true 2"
check "n3: logged 'doesn't hold the current key' once over two ticks" eq "$(count_lines b3 d.log "doesn't hold the current key")" 1
say "n4 log: $(dlog a4 d.log | grep -v 'started' | short)"
check "n4: --no-auto-rotate: no rotation (state $(state "$N4" a4))" eq "$(state "$N4" a4)" "1 true 2"
check "n4: logged that auto-rotation is off, once" eq "$(count_lines a4 d.log 'automatic rotation is off')" 1
for d in v b3 a4; do check "no notification fired on $d" bash -c "[ ! -s $WORK/$d/notify.log ]"; done

# ---- phase 2 ---------------------------------------------------------------------------------
say "-- n1: A1 reviews D's key (s2u keys trust), daemon restarted: now it must rotate"
trust a1 "$N1" "$(acct d)" >/dev/null
daemon_start a1 d2.log
wait_for 120 bash -c "[ \"\$(source $HERE/lib.sh; state $N1 a1)\" = '2 false 2' ]"
check "n1: after trust the daemon rotated (state $(state "$N1" a1))" eq "$(state "$N1" a1)" "2 false 2"
check "n1: D got the epoch-2 wrap, removed B did not" eq "$(epoch_wraps "$N1" 2 d)$(epoch_wraps "$N1" 2 b)" 10
say "n1 log after trust: $(dlog a1 d2.log | grep -v started | short)"
say "-- n4: off switch via config (daemon.auto_rotate_keys=false), no flag"
daemon_stop a4
docker exec "rot-a4" sh -c 'printf "{\"daemon\":{\"auto_rotate_keys\":false}}" > /h/.config/share2us/config.json'
daemon_start a4 d2.log; sleep 70
check "n4: config switch also holds (state $(state "$N4" a4))" eq "$(state "$N4" a4)" "1 true 2"
check "n4: config switch logged as off" eq "$(count_lines a4 d2.log 'automatic rotation is off')" 1
say "-- n4: switch back on (control): it must rotate"
daemon_stop a4; docker exec rot-a4 rm -f /h/.config/share2us/config.json
daemon_start a4 d3.log
wait_for 120 bash -c "[ \"\$(source $HERE/lib.sh; state $N4 a4)\" = '2 false 2' ]"
check "n4: with auto-rotation on again the same net rotates (state $(state "$N4" a4))" eq "$(state "$N4" a4)" "2 false 2"
say "-- done: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
