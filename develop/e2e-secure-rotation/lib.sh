#!/bin/bash
# Shared helpers for the Secure ShareNet rotation E2E on STAGING (never prod).
# Env: S2U (static s2u binary), SEED (built seeder), WORK (scratch dir), NET (docker network).
set -u
: "${WORK:?set WORK to a scratch dir}"; : "${S2U:?}"; : "${SEED:?}"; : "${APICALL:?}"
NET=${NET:-share2us-staging}
PFX=${PFX:-rot}
PSQL() { docker exec -i staging-postgres psql -U share2us -d share2us -tA -v ON_ERROR_STOP=1 "$@"; }
mkdir -p "$WORK"

# dev_up <name> <email>: seed account + device, start its container (isolated HOME/XDG).
dev_up() {
  local n=$1 email=$2 acct=${3:-}
  mkdir -p "$WORK/$n"
  "$SEED" -home "$WORK/$n" -email "$email" -name "e2e-$n" ${acct:+-account "$acct"} | PSQL >/dev/null
  ctr_up "$n"
  python3 -c "import json;print(json.load(open('$WORK/$n/.config/share2us/credentials.json'))['account_id'])" > "$WORK/$n.acct"
}
# ctr_up <name>: (re)create the device container for an already seeded home.
ctr_up() {
  local n=$1
  docker rm -f "$PFX-$n" >/dev/null 2>&1
  docker run -d --name "$PFX-$n" --network "$NET" -u "$(id -u):$(id -g)" \
    -v "$S2U:/s2u:ro" -v "$APICALL:/apicall:ro" -v "$WORK/$n:/h" -w /h -e HOME=/h -e XDG_CONFIG_HOME=/h/.config \
    -e XDG_CACHE_HOME=/h/.cache -e XDG_DATA_HOME=/h/.local/share -e XDG_STATE_HOME=/h/.local/state \
    -e XDG_RUNTIME_DIR=/h/run -e SHARE2US_NO_UPDATE_CHECK=1 alpine sleep infinity >/dev/null
  docker exec "$PFX-$n" mkdir -p /h/run /h/bin
}
acct() { cat "$WORK/$1.acct"; }
# s <name> args...: run s2u as that device.
s() { local n=$1; shift; docker exec "$PFX-$n" /s2u "$@"; }
# fp <name> <account>: the member's full fingerprint, as `keys members` prints it (viewer = name).
fp_of() { local viewer=$1 net=$2 who=$3; s "$viewer" keys members "$net" | awk -v a="$who" '$1==a{print $2$3$4$5$6$7}'; }
trust() { local viewer=$1 net=$2 who=$3; s "$viewer" keys trust "$who" "$(fp_of "$viewer" "$net" "$who")"; }
short() { sed -E 's/([0-9A-Fa-f]{4})[0-9A-Fa-f ]{8,}/\1…/g'; }
# api <name> METHOD /path [json]: raw API call as that device (first line = HTTP status).
api() { local n=$1; shift; docker exec "$PFX-$n" /apicall "$@"; }

# ---- assertions -------------------------------------------------------------------------
PASS=0; FAIL=0
EVID=${EVID:-${WORK%/}.evidence.log}
say() { echo "$*" | tee -a "$EVID"; }
ok()  { PASS=$((PASS+1)); say "PASS  $*"; }
bad() { FAIL=$((FAIL+1)); say "FAIL  $*"; }
# check <desc> <cmd...>: PASS when the command succeeds.
check() { local d=$1; shift; if "$@" >/dev/null 2>&1; then ok "$d"; else bad "$d"; fi; }
eq() { [ "$1" = "$2" ]; }

# ---- scenario helpers -------------------------------------------------------------------
# ids of the accounts this E2E owns (exact emails: never touches sec-rot-pw-*).
ALL_DEVS="a b c d a1 a2 a3 a4 a5 b3 v"
email_of() { echo "sec-rot-$1@example.test"; }
cleanup() {
  local emails="" n
  for n in $ALL_DEVS; do emails="$emails,'$(email_of $n)'"; docker rm -f "$PFX-$n" >/dev/null 2>&1; done
  emails=${emails#,}
  PSQL -c "DELETE FROM sharenets WHERE id IN (SELECT sharenet_id FROM sharenet_members m JOIN users u ON u.account_id=m.account_id WHERE u.email IN ($emails) AND m.membership_role='owner')" >/dev/null
  PSQL -c "DELETE FROM accounts WHERE id IN (SELECT account_id FROM users WHERE email IN ($emails))" >/dev/null
  docker run --rm -v "$WORK:/w" alpine sh -c 'rm -rf /w/* /w/.[!.]* 2>/dev/null' >/dev/null 2>&1
  mkdir -p "$WORK"
}
netid() { PSQL -c "SELECT id FROM sharenets WHERE name='$1'"; }
member_row() { PSQL -c "SELECT id FROM sharenet_members WHERE sharenet_id='$1' AND account_id='$(acct $2)'"; }
# mknet <owner> <name> -> sharenet id
mknet() { s "$1" sharenet create "$2" --secure >/dev/null && netid "$2"; }
# join <owner> <net-name> <net-id> <member> <role>: invite by email, member accepts.
join_net() {
  local owner=$1 name=$2 id=$3 m=$4 role=$5 inv
  s "$owner" sharenet "$name" invite "$(email_of "$m")" --role "$role" --yes >/dev/null
  inv=$(PSQL -c "SELECT id FROM sharenet_members WHERE sharenet_id='$id' AND invited_email='$(email_of "$m")' AND accepted_at IS NULL")
  api "$m" POST "/v1/sharenet-invites/$inv/accept" '{}' | head -1 | grep -q 200
}
# state <net-id> <viewer> -> "epoch needs_rotation members"
state() { api "$2" GET "/v1/sharenets/$1/secure" | sed 1d | python3 -c "import sys,json;d=json.load(sys.stdin);print(d['current_epoch'],str(d['needs_rotation']).lower(),len(d['members']))"; }
epoch_wraps() { PSQL -c "SELECT count(*) FROM sharenet_epoch_wraps WHERE sharenet_id='$1' AND epoch=$2 AND account_id='$(acct $3)'"; }
epoch_wraps_all() { PSQL -c "SELECT count(*) FROM sharenet_epoch_wraps WHERE sharenet_id='$1' AND epoch=$2"; }
# post <dev> <net-id> <file-in-home> -> post a file as that device
post() { s "$1" "/h/$3" --sharenet "$2" >/dev/null 2>&1; }
file_id() { s "$1" sharenet files "$2" | awk -v n="$3" '$2==n{print $1}'; }
# fetch <dev> <net-id> <file-name> <out-name>: get + compare with the original in $WORK/<owner>/<file>
same_file() { cmp -s "$WORK/$1/$2" "$WORK/$3/$4"; }
# fake notify-send (beeep falls back to it): one line per notification, never any key material.
fake_notify() { docker exec "$PFX-$1" sh -c 'printf "#!/bin/sh\necho \"\$@\" >> /h/notify.log\n" > /h/bin/notify-send; chmod +x /h/bin/notify-send; rm -f /h/notify.log'; }
# daemon_start <dev> <log> [flags]: the REAL daemon (secure-keys-sync runs ~30 s after start, then every 5 min).
daemon_start() {
  local d=$1 log=$2; shift 2
  docker exec "$PFX-$d" /s2u daemon stop >/dev/null 2>&1
  docker exec -d -e PATH=/h/bin:/usr/local/bin:/usr/bin:/bin "$PFX-$d" sh -c "/s2u daemon run --no-lan --no-agent-bridge $* > /h/$log 2>&1"
}
daemon_stop() { docker exec "$PFX-$1" /s2u daemon stop >/dev/null 2>&1; }
dlog() { cat "$WORK/$1/$2" 2>/dev/null; }
count_lines() { dlog "$1" "$2" | grep -c "$3"; }
wait_for() { local t=$1; shift; local i; for ((i=0;i<t;i++)); do "$@" && return 0; sleep 1; done; return 1; }
