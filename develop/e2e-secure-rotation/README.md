# Secure ShareNet auto-rotation E2E (staging only)

Proves the daemon's automatic key rotation (decision 9.60) with real keys, no fakes: real
X25519 device keys, real account keys (`s2u keys enrol`), real epoch wraps, the real
`s2u daemon run` and the real staging API. Never point it at production.

Not part of CI: the Go helpers carry the `e2e_staging` build tag and the scripts need the
staging docker stack on the dev host (staging-postgres, network `share2us-staging`).

```
OUT=$CLAUDE_JOB_DIR/tmp/bin; eval "$(./build.sh $OUT)"   # exports S2U SEED APICALL
WORK=$CLAUDE_JOB_DIR/tmp/work ./run.sh                   # ~13 min; KEEP=1 skips cleanup
```

- `seed/` makes one logged-in device without a browser (credentials.json + SQL for a Pro account).
- `apicall/` sends one authenticated request as a device (the 409 `rotation_required` probe, invite accept).
- `lib.sh` device containers (alpine, isolated HOME/XDG), assertions, scenario helpers.
- `run.sh` the scenarios. Evidence goes to `$WORK.evidence.log`, daemon logs to `$WORK.logs/`.

Scenarios: main (A owner, B, C removed: epoch 2, B decrypts, C cannot), n1 unreviewed member
(no rotation, one log, one notification, rotates after `keys trust`), n2 viewer, n3 device
without the key, n4 off switch (`--no-auto-rotate`, then `daemon.auto_rotate_keys=false`,
then back on), n5 pending unreviewed member without rotation (hand-over path only).

Notes: member removal uses the CLI (`sharenet <net> remove <member-row-id>`, a device session
is enough). The daemon's secure-keys job first runs ~30 s after start and the second run
lands ~360 s in, so the negative cases wait ~395 s. Test accounts are the exact emails
`sec-rot-{a,b,c,d,a1..a5,b3,v}@example.test` (never `sec-rot-pw-*`); cleanup deletes them and
their sharenets.
