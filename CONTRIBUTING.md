# Contributing

The self-hosted ITMO.Widgets agent: one static Go binary that long-polls the ITMO.Widgets Backend and books queued
sport lessons with its own ITMO.ID session, which the phone signs in for it at pairing. Keep it small: idle RSS under 15 MB, standard library first.

## Build and test

Go 1.26 or newer (`crypto/hpke`).

```sh
make            # gofmt, go vet, go test -race, govulncheck, build: what CI runs
make cross      # binaries for every release target into dist/
make image      # the Docker image
```

Without make:

```sh
go vet ./...
go test -race ./...
go build -trimpath -ldflags "-s -w -X main.version=dev" ./cmd/itmo-widgets-agent
```

Build identity goes into `X-Client` on every Backend request (ADR 0034 in ITMO.Widgets):
`-X main.version`, `main.commit`, `main.channel` and `main.source`. A plain build says `channel=custom`,
`source=local` and takes the commit from the git checkout when Go stamps it; the Dockerfile takes the same as
`VERSION`, `COMMIT`, `CHANNEL` and `SOURCE` build args. Only `release.yml` sets `channel=github` and
`source=<owner/repo>`, so forks and self-built agents show apart from official releases.

Cross-build check (what CI runs):

```sh
for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 freebsd/amd64 freebsd/arm64 windows/amd64; do
  CGO_ENABLED=0 GOOS=${t%/*} GOARCH=${t#*/} go build -trimpath -ldflags "-s -w" -o /dev/null ./cmd/itmo-widgets-agent
done
docker build -t itmo-widgets-agent:dev .
```

Tests never reach the network: Backend, ITMO.ID and My ITMO are `httptest` fakes in `internal/fake`, and the
clock is injected.

## Layout

| Path | What |
|---|---|
| `cmd/itmo-widgets-agent` | CLI: `run`, `pair`, `renew`, `status`, `attach`, `unpair`, `health`, `--ui`; exit codes |
| `internal/agent` | the poll loop: cursor, dedup ids, backoff, 401 logout and wipe, waiting for a token, ITMO session state (`itmo=ok\|closed\|none`), `unpair`, health and status; `Loop` tracks a running loop for the screen and the socket |
| `internal/control` | the running agent's Unix socket for `attach` and `status`: line-delimited JSON, owner-only |
| `internal/backend` | Backend client for the routes an agent connection may call (`/api/client/**`, pairing, sport reports) |
| `internal/watch` | change detection for schedule, marks, the pass, selected spreadsheet inputs and BARS |
| `internal/bars` | reads the student's own current BARS journals |
| `internal/delivery` | the dev-only deferred sign-in pilot |
| `internal/fake` | `httptest` stand-ins for Backend, ITMO.ID and My ITMO, tests only |
| `internal/sheetcsv` | bounded anonymous CSV reader, independent of the ITMO session |
| `internal/itmo` | minimal ITMO.ID and My ITMO client (see below) |
| `internal/sport` | booking on `SPORT_*_SIGN_LESSONS_PAYLOAD` events |
| `internal/pair` | pairing (`CONNECT`, `RENEW`): HPKE key, commitment, QR and link, claim, bundle checks |
| `internal/state` | `agent-token` (the `iwc_` connection token), `session.json` (own ITMO session with `sid` and its end), `state.json`; atomic writes, mode 0600 |
| `internal/budget` | independent per-host allowances for sport and change checks |
| `internal/config` | environment and `agent.env` |
| `internal/tui` | the terminal screen: pairing and status, plain ANSI over `golang.org/x/term` |
| `internal/redact` | masks token-like strings in every log line |
| `deploy/` | launchd, systemd and FreeBSD rc.d examples; `install.sh` fetches them from the release tag and fills in the paths |
| `install.sh`, `install.ps1` | one-command installers with a menu; `scripts/install-test.*` run them in CI against a fake release (`IW_RELEASE_BASE`) |

## The terminal screen

`run` and `pair` draw a screen when stdin and stdout are a terminal (`IW_UI` or `--ui` force `tui` or `plain`).
It is plain ANSI with `golang.org/x/term` for raw mode, not Bubble Tea: measured on 2026-10-14 (linux/arm64,
stripped), Bubble Tea v2 with Lip Gloss v2 added 1.5 MB to the binary, 15 modules and 5.6 MB of idle RSS
(10.4 MB vs 4.8 MB for the same screen), while x/term adds about 0.1 MB. The screen draws an `agent.Live` once a
second: `state.json` and `session.json` read from disk, the poll loop's own state and the last lines of an in-memory
log ring (text lines, redacted; in plain mode the logger writes JSON to stderr and the same ring). Screen captures in
`docs/screens/` are plain text; refresh them by hand when the layout changes.

`attach` draws the same screen from another process. Every `run` listens on `agent.sock` in the state directory
(`internal/control`; the directory is chmod 0700 before the socket exists, the socket 0600; on Windows the profile
folder's ACL). One JSON object per line:

- agent to client: `{"status":{...agent.Live...}}` on connect and whenever it changes (checked once a second), and
  `{"reply":{"cmd":"unpair","message":"...","error":"..."}}` after a command;
- client to agent: `{"cmd":"unpair"}`. The agent stops the loop, unpairs, and starts the loop again, which waits for a
  new token.

A new ITMO session or a new pairing is no command: `attach` runs the pairing screen itself, like `renew` next to a
running service, and the agent picks up the new files. Live holds no secret, and every outgoing line also
passes `redact.String`. On start a socket nobody answers on is a leftover and is replaced; one that answers means
another agent runs with this directory and `run` exits. Closing the listener removes the file. Cost, measured on
2026-10-14 (stripped): +66 KB on darwin/arm64, +68 KB on linux/amd64 and windows/amd64, +128 KB on linux/arm64
(section alignment); idle RSS on linux/arm64 about +0.2 MB (6.8-7.4 MB before, 7.2-7.5 MB after over 90 s).

## Contracts

- Backend: `docs/contracts/connections.md` in
  [itmo-widgets-backend](https://github.com/alllexey-dev/itmo-widgets-backend). Event payloads are the push payloads
  of `docs/contracts/notifications.md`. The design is
  [ADR 0040](https://github.com/alllexey-dev/ITMO.Widgets/blob/master/docs/adr/0040-client-platform.md) of ITMO.Widgets.
- Pairing cryptography (HPKE suite, `info`, commitment, link) is the app's `PairingCrypto` byte for byte, from
  the ITMO.Widgets session hand-off design: `info` ends with `0x00 || s` and the link fragment starts with `v1.`,
  which the contract's summary leaves out. `internal/pair/pair_test.go` holds an independent sender that must keep
  passing.
- Both QR operations now ask for protocol 2 with `grants`. Only CONNECT requests the Widgets features.
  The agent requires the My ITMO refresh item. Only a new watch-aware CONNECT
  without `IW_SSO=0` may also receive the agent's own SSO after the user confirms it on the phone.
  Before a first refresh, the
  account, connection, client id, grant and session must match the server's view. The QR fragment is still
  `v1.`; the payload version and the link format are separate. No persistent pairing key.
  Protect a login containing SSO with AES-GCM using a key derived from the connection token
  with HKDF. The token and login together are sensitive. Do not retain an expired cookie,
  extend its lifetime on refresh or downgrade the protected login after the cookie expires.
- `internal/delivery` is the isolated recovery step for the
  [deferred sign-in pilot](https://github.com/alllexey-dev/itmo-widgets-backend/pull/101).
  It is off by default. Only the session owner can register a deliberately retained
  protocol-2 pairing. `CreateLocalOwner` installs the encrypted login (`session.json`) and a
  random AES-256 storage key (`session.key`) in a private Unix directory, only after a fresh QR.
  The directory must have mode 0700 and both files 0600. The storage key is not the QR key.
  Only `Target.OpenForRetention` can produce a `pair.Recipient` from a checked protocol-2
  claim. Match the pairing id, account and login before saving. Keep the receiver private
  key inside the encrypted record across restarts, cancellations and activations, but never
  store the QR secret or link. For a retained claim, `deliverySender` is the approved phone's
  P-256 verification key (base64url of DER SubjectPublicKeyInfo). A claim without this key
  is still usable in the ordinary QR flow but cannot enable background delivery.
  `SignedOffers` checks the phone's signature against that key and returns the signed
  account, approval, connection, pairing, delivery, version, login and refresh grant.
  The file owner compares these with its state and the pending offer before contacting
  the issuer. Before reserving a refresh, `itmo.Client.PrepareDeliveryRefresh` loads
  ITMO.ID's public keys from its fixed issuer endpoint. `DeliveryRefresh.Refresh` checks
  the signed ID and access tokens with go-jose in isolation. Both must identify the
  expected account, client and session. Only the access token must carry the
  signed `typ: Bearer` claim, as checked by Backend. Reject a Bearer in the ID slot
  before accepting a new login. No active credentials or cookie jar are used.
  Use a dedicated test directory, never the running agent's. A copy of the whole directory
  includes everything needed to read the login: protect backups like the login itself.
  `OpenLocalOwner` never creates a key. A missing key requires a new QR, not automatic repair.
  An interrupted first install can reuse a private key if no login exists. `FileOwner.Wipe`
  removes only the matching login and key. No Windows support or plaintext fallback.
  A pending retry authenticates the offer again but reuses the saved refresh result.
  After rotation, use the new credential's expiry, not the original item's.
  A definitive refusal survives a lost REJECT. Do not retry the rotation.
  A crash during refresh leaves only an attempt:
  wait for cancellation or expiry, never repeat the refresh or acknowledge the attempt.
  Pass the `*FileOwner` directly to `Register` and `Step`. Each holds a nonblocking
  lock on the private Unix directory from the first read through the server reply
  and any local activation. Installation, direct updates and logout use the same
  lock. A busy directory means retry later, never start another login. Exiting
  releases the lock without leaving a lock file. Other `Owner` implementations and
  wrappers must provide their own serialization. Use only synthetic logins until
  compatibility with the actual issuer has been verified.
  Run recovery before reporting the previous status. Never acknowledge an in-memory guess.
  If the acknowledgement response was lost, check the receipt and actual current session again.
  A receipt alone cannot establish that the account, pairing or login still matches.
  If a newer pending offer superseded a cancellation while offline, discard only the old stage
  after confirming the same pairing and unchanged active login. Verify the new offer as usual.

The pilot uses the QR HPKE suite with a separate context: the UTF-8 bytes of
`itmo-widgets agent delivery v1`, a zero byte, the canonical connection UUID, a zero
byte and the canonical pairing UUID. The plaintext is a JSON object with two
unpadded base64url strings: `payload` (the phone's original UTF-8 JSON bytes) and
`signature` (DER ECDSA with SHA-256 over context, a zero byte and those exact bytes).
Do not reserialize before verification. Neither key comes from the renewed offer.

- The phone picks the label of the agent's ITMO.ID session (`/activity` on id.itmo.ru) from the challenge's
  `platform` and its own «Выглядеть как обычный браузер» switch. The agent never signs in to ITMO.ID itself, so it
  has no label setting of its own; its User-Agent on refresh does not change the label.

### Dev-only retained login

The test loop uses `IW_DEV_DELIVERY=1` on Linux, macOS or FreeBSD with
`IW_BACKEND_URL=https://dev.widgets.alllexey.dev` and an explicit absolute
`IW_STATE_DIR`. It keeps all working files in the `dev-delivery` subdirectory of
that directory, including the control socket and connection token. A custom
`IW_AGENT_TOKEN_FILE` or `IW_SSO=1` is an error. No grant is added. Use only a
test phone that includes `deliverySender` in a fresh CONNECT. The ordinary QR
format stays unchanged. There is no downgrade to an unregistered QR login.

The pilot's `pair` matches the live approval and verifies the first token
rotation with the same isolated issuer checks as a later offer. Keep the
directory locked from writing the encrypted login through registration and
publication of the token, which is last. Retry only an uncertain registration,
once, with the same pairing; never repeat the token rotation. A terminal
failure rolls back this installation and revokes the new connection. Only a
verified login is logged out. The normal `renew` command cannot overwrite it.

The poll loop reconciles the receipt and live connection before its first
status and then between polls, normally once a minute. It stops the old
observer before ACK. An uncertain ACK pauses use of both logins until
recovery; an interrupted rotation without an ACK can keep the verified old
login. A normal refresh updates only that login in the encrypted record.
After confirmation that the phone removed ITMO access (`/closed`), erase
the login and keys. The Widgets token remains for `unpair`; reconnect with
a fresh QR. A revoked connection instead drops the token as well.

The pilot requires exactly one ITMO grant: My ITMO refresh. An absent or
wider permission set stops the loop without advertising an active login.
If the encrypted login or key is damaged, use only the separately checked
connection token for revocation. A local error is not a server revocation.
On an explicit `unpair` or a confirmed 401, remove only the same private
token and reset the watch baseline. Never send an unverified login to the
issuer or erase unknown login files. Check the connection on the phone
and use a new, empty `IW_STATE_DIR` for another pilot pairing.

## Sport refusals

The refusal route is in Backend from 1.25.0 ([#100](https://github.com/alllexey-dev/itmo-widgets-backend/pull/100)).
Backend uses the event ID `sport-<auto|free>:<entryId>:<attempt>` and sends one lesson per reservation. Match it to `entry/my`: same queue, entry, attempt and lesson (`realLessonId` for auto);
check the event expiry, lesson end and 15-minute window from `lastNotifiedAt`. The current status must be
`NOTIFIED` or `GAVE_UP_NOTIFYING` at the entry's own last attempt. Never infer the maximum from a release.

After a confirmed refusal and a fresh negative `/chosen` check, send only the event ID and lesson ID to
`POST /api/client/sport/attempts/rejected` as `{"attempt":"sport-free:11:1","lessonId":9001}`.
A successful empty acknowledgement can also mean the reservation is obsolete. Do not retry the sign-up
or fall back to a lesson-wide cancel on 403 (including an older server), 404, timeout or lost acknowledgement.
Only Backend can notify about a committed cancellation. The agent no longer sends notifications
to third parties. On an older server consume the cursor of a friendship event without storing its ID or payload.

## The ITMO client exception

In the ITMO.Widgets ecosystem [MyItmoApi](https://github.com/alllexey-dev/my-itmo-api) is the only client for official
ITMO endpoints. The agent is an approved exception, because MyItmoApi targets only the JVM and iOS. `internal/itmo`
uses the following calls for sport and session maintenance:

- ITMO.ID token refresh (`refresh_token` grant, client `student-personal-cabinet`, plural `scopes`);
- ITMO.ID logout of its own session (OIDC logout with its refresh token, client `student-personal-cabinet`), on
  `unpair`, on a Backend 401, after `renew` for the replaced session and for a pairing that failed its checks;
- `GET /api/sport/sign/chosen`;
- `POST /api/sport/sign/schedule/lessons`.

MyItmoApi stays the reference: when a wire detail changes, change it there first and mirror it here (envelope
`error_code`/`code`, 401 handling, the sign-up outcome mapping of `SportSignResult`, `ItmoIdClient.logout`). A new
ITMO call needs the owner's decision.

## Checking for changes

A new CONNECT on exactly `https://widgets.alllexey.dev` or `https://dev.widgets.alllexey.dev` offers
the checks unless `IW_WATCH=0`: optional `widgets:watch:schedule`, `widgets:watch:marks` and `widgets:watch:qr` on
top of the usual protocol-2 grants. Production also offers `itmo:sso` and `widgets:watch:bars` unless `IW_SSO=0`;
dev does so only with `IW_SSO=1`, as its registry has no SSO. Dev accepts the legacy `IW_DEV_WATCH` when `IW_WATCH`
is absent, and the delivery pilot offers only what is set. There is no separate sheet grant. Backend's registry must
allow all three. Only a 400 `invalid_request_data` at challenge creation on dev permits one
retry with the original grants; do not retry an uncertain create. A watch-aware phone
must open with `?protocol=2&watch=1` and approve with `?watch=1`. The app chooses the
grants. A successful QR alone proves no permission. A running agent uses the current
grants from `GET /api/client/me`, not the flag.

The additional read-only adapter `itmo.Reader` mirrors the personal schedule, record book
specializations and records of each current programme from MyItmoApi, and its QR service.
Only the session owner calls `WatchReader()`, with a ready access token. The result holds no
refresh token. It cannot follow redirects, refresh, set cookies or retry ITMO calls.
Cancel the old reads and replace the reader after session rotation. A complete observation
has a 30 s time limit and a 4 MiB limit, including every programme in a marks check.

A source receives a watch-marked context. Pass it through every HTTP request including any
refresh requested by the observer. The ordinary `budget.New` transport rejects watch requests.
`budget.NewWithWatch(base, 60, 60, time.Hour, now)` keeps two independent
allowances per host: 60 for sport and session maintenance, 60 for all watchers combined. Neither borrows
from the other. With one programme and no retries, five-minute checks would use about 48 watcher requests
per hour (schedule, programmes, subjects and pass). Additional programmes, jitter and retries can spend
the rest. An exhausted budget fails immediately, never sleeps with the session locked.

`internal/watch/project` converts in-memory MyItmoApi replies without making requests. `ScheduleDates`
maps the Moscow window to inclusive dates; `Schedule` needs every day, including days with `lessons: []`.
Pass every `Periods` result (main plan and sequential semester) to `Marks` with its corresponding book.
A missing or empty book skips the whole observation: even a genuinely empty programme delays mark checks
until it has rows. Explicit null scores and grades are valid. `Pass` preserves the exact hexadecimal text.
Return projection errors to the watcher, never an empty success: it keeps the previous baseline and any
pending signal. Never log replies, marks, lessons or the pass.

`backend.Client.WatchSheets` reads `GET /api/client/sheets` on each poll, using the current grant,
not a per-agent copy or an event cursor. The plan holds only sheet IDs and the inputs to the chosen
total. Use the ISU of the local session to resolve a unique row. Never accept names, row numbers or
an arbitrary URL. A header may move, but its normalized path must match uniquely. Dropping a selected
input withdraws its pending hint, and a new one starts with a baseline. No spreadsheet, row, header,
formula or value belongs in the state file.

Share one `sheetcsv.New(now)` across all polls and pass its `OpenCSV` to `watch.SheetSource`.
It exports public tabs from docs.google.com with no credentials, checks every redirect and budgets
60 GETs per hour including redirects. Each poll rotates through up to four tabs. Each tab has a
10 s deadline and 5 MiB limit. Leave non-CSV sheets and incomplete results to the phone.

`backend.Client.Signal` is a `watch.Signal`: one authenticated `POST /api/client/signals` containing only
`kinds` (`schedule`, `marks`, `qr`, `sheets`, `bars`). A success means accepted, not delivered. The watcher retries a failed
batch after one minute, outside source calls. `watch.Watcher.RunGranted` reads `GET /api/client/me`
before a round, including after a restart. No current grant, no source read. `watch:marks`
covers both My ITMO marks and the sheet inputs. BARS needs both `itmo:sso` and `watch:bars`.
The old Backend and a sport-only
connection supply no watch grants; the binary cannot add them to a user's connection.

The event loop owns the session and saves the fingerprint snapshot to `state.json` with its cursor.
Only the observer sees a short-lived access reader. An expired reader requests a refresh from the
event loop once no pages of events are pending. A session change cancels in-flight reads. A network
failure preserves the baseline but pauses checks. A revoked permission drops its baseline; a revoked
connection or unpair discards the entire watch snapshot. A startup in a new session cannot reuse it.

The event loop reads the login and mtime from the same file descriptor. A new
QR login can have the previous timestamp on a network volume. Check the actual
session as well, including on a late rejection. Status and health recognise
the same closed-session marker, with an opaque session binding on new writes
and timestamp-only compatibility for older files. Unpair clears both.
If another process replaced the connection token during a long poll, stop the
old run rather than act on stale bookings or delete the replacement on a 401.
This is different from an ordinary renewal, which keeps the connection token.

### BARS checks

The approved source in `internal/bars` follows the MyItmoApi BARS login, current user,
disciplines, groups and student journals. Only the fixed ITMO.ID authorization endpoint
receives the separate login. Check the exact callback and state and exchange the code
only at the fixed BARS endpoint. Never follow redirects. BARS headers, the working cookie
and comparisons stay in memory. Persist at most an undelivered hint for this source. The
discipline list identifies plans but does not contain their checkpoint marks. The first matching
group or flow identifies the journal for a plan. Only a journal for the expected owner and plan
can establish an observation. Neither a missing journal nor a changed total alone is a new mark.

The website shares the selected period. Never change it for a background check. Read the
selected owner, year and term before and after the batch. If either check fails or the period
differs, discard the batch. Leave ambiguous and course-project journals to the phone.

Reading both directories and checking the period twice costs four requests in addition to the
journals. Ten plans every five minutes would cost 168 requests an hour, before authentication.
An hourly directory refresh and two journals per five-minute round cost 50 requests with twelve
rounds, or 58 with fourteen. The last of ten plans then waits about 25 minutes. Respect the
watch allowance even on retries. Do not spend the sport allowance or change the shared web selection.

## Rules

- Never log tokens, refresh tokens, claim or pairing secrets, `sid`s, names or lesson titles.
  `TestLogsNeverContainTokens` guards it.
- Log out only the agent's own ITMO session; never touch the phone's or any other.
- Apart from the daily keep-alive, poll only granted read-only watch sources. Booking always needs a Backend event.
- Commit messages: one short line.

## Releases

Pushing a `v*` tag runs `.github/workflows/release.yml` after a reviewer approves the `release` environment: binaries
in a draft GitHub release and a multi-arch image on GHCR. Tags and publishing only on the owner's word.
