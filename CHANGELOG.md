# Changelog

## 1.0.0

The first stable release, alongside ITMO.Widgets 2.4. Connections made by 0.2.x keep working with the access they
already have.

- Change checks (`IW_WATCH=1` when pairing with app 2.4): about every five minutes the agent looks at the schedule, the
  record book, the connected sheets and the QR pass, only those allowed on the phone. On a change it asks the phone to
  check the source; Backend learns the kind of change, never the data. The first reading raises no alert, and between
  midnight and 06:00 Moscow time only the pass is reported.
- BARS checks (`IW_SSO=1` with `IW_WATCH=1`): need full access to ITMO.ID, which is off on the phone until the user
  turns it on. The session file is then encrypted with a key bound to the connection token.
- Pairing uses protocol 2: the phone shows every permission and the ITMO sign-in separately. An app that is too old is
  told to update. Updating the agent never widens an existing connection.
- Sport: when My ITMO refuses a booking the agent rereads it and reports that very attempt, so Backend can close the
  queue entry. A full lesson or an unclear answer leaves the queue as it is.
- Own notifications through ntfy and the `friends` feature are gone: the ITMO.Widgets app notifies. `IW_NOTIFY_NTFY_URL`
  is ignored.
- A failed first pairing no longer blocks the next QR, a slow disconnect no longer revokes a new pairing, and a newer
  sign-in is picked up after a missed cancellation.
- Renewing the ITMO sign-in still takes a QR and lasts up to 90 days.

## Unreleased

- On a new pairing with `IW_WATCH=1 IW_SSO=1`, offer a separate ITMO.ID sign-in and
  a BARS check. Both are off until explicitly selected on the phone. A session with
  SSO is encrypted on disk. A BARS check reads only the owner's selected current
  term, never changes it and signals only the source name.

- A slow `unpair` targets the original connection even if another terminal
  finishes a new QR while the first command waits for logout or revocation.
- A failed first pairing no longer leaves a revoked token blocking the next `pair`.
  A QR still open when another connection is installed no longer replaces that connection.
- `IW_WATCH=1` lets a new pairing on the production or development service offer optional
  schedule, grade (including sheet) and pass checks. Default pairing, renewals and existing
  connections are unchanged. `IW_DEV_WATCH` still works only on development.
- Pairing and QR renewal use protocol 2, with grants on the phone and My ITMO access in `status`.
  Existing sessions need no migration. An older phone may need an app update before scanning a new QR.
- Test recovery from an encrypted local record after a lost acknowledgement without refreshing twice.
  The isolated pilot keeps the verified QR receiver inside the encrypted record on Unix, with
  a separate local storage key beside it. A missing key never triggers automatic replacement.
  The pilot checks the signature of the paired phone before refreshing. After an isolated
  refresh it checks the issuer, account and session of both signed tokens.
  The dev-only loop can now retain a fresh test QR, register after verifying the
  issuer, and reconcile before polling. The pilot has separate state and refuses
  SSO. Regular installations still require a QR for renewal.
- Agents are no longer a closed beta: the README says how to start instead of asking to be added to a list. Needs
  Backend that opens agents to every user (alllexey-dev/itmo-widgets-backend#84); with an older Backend a user
  without the beta grant still gets 403 and the agent retries hourly. The log line for that 403 now says agents are
  turned off on the server.
- Check the academic schedule, My ITMO grades, pass and selected sheet cells only when Backend
  confirms the corresponding grants. Do not give existing connections new rights. The phone remains
  responsible for confirming a change. Keep the sport request budget separate.
- Discard a late session refresh if a newer QR login was installed while it was in flight.
- Pick up a renewed login even on volumes with coarse file timestamps. An old poll cannot apply a
  booking or wipe the new login if the pairing changed while the request was waiting.

- Sport: recognise HTTP 400 with code 137 and legacy 2xx refusals. A lack of places alone keeps the queue
  entry. Access errors and malformed success bodies no longer decide a booking. On other refusals, recheck
  the chosen lessons before reporting: another device may have booked the lesson in the meantime.
- Report a confirmed refusal only for the current agent attempt. Requires
  [Backend #100](https://github.com/alllexey-dev/itmo-widgets-backend/pull/100) first. On older servers
  or a failed report, never fall back to cancelling by lesson. Backend notifies the phone after a
  committed cancellation.
- Remove ntfy and the friends feature. No new pairing asks for `friends:read`. Existing configurations
  may still contain the retired settings. A friends-only installation does not silently enable sport.

## 0.2.1

- Pairing no longer shows a code to compare: once the phone opens the link, `pair` and `renew` say to confirm there
  and sign in to ITMO. The phone shows the agent's name, version and platform and asks to approve only a QR on the
  user's own screen. The wire is unchanged, so this works with every app that pairs agents.

## 0.2.0

Needs Backend with connected clients (`docs/contracts/connections.md`, itmo-widgets-backend PR #58) and an app
with «Устройства». Not compatible with 0.1.x pairings: unpair the old agent and run `pair` again.

- Own ITMO.ID session: the phone signs the agent in to ITMO.ID in a separate window and hands the session over
  sealed during pairing (`CONNECT`). The agent no longer shares the phone's session, and it shows as its own row on
  id.itmo.ru.
- `renew`: a new ITMO session for the same connection (`RENEW`), at least every 90 days or after the session was
  closed; replaces `pair --session`. The replaced session is logged out.
- `unpair` and a revoked connection (Backend 401) end the agent's own ITMO session by OIDC logout, then wipe the
  files; a revoked agent exits with code 3 as before. A 0.1.x `session.json` (no `sid`, the phone's own session)
  is only deleted, never logged out.
- Backend calls go to `/api/client/**` with the `iwc_` connection token: events with `itmo=ok|closed|none`,
  `PUT /api/client/status` with the version at start, `GET /api/client/me`, `DELETE /api/client/self`. The claim
  is proven by the `claimSecret` from the challenge.
- `pair` asks for the scopes of `IW_FEATURES` (`sport`, `friends:read`) and sends the platform, so the phone can
  label the ITMO.ID sign-in.
- `status` shows when the ITMO session ends, and what Backend says about the connection (name, granted access).
- Removed: the alpha pairing (`AGENT`, `AGENT_SESSION`, poll secret, `iwa_` tokens, `/api/agent/**`),
  `pair --session` and `login` (pasting a refresh token).

## 0.1.1

- One-command installers for Linux, macOS, FreeBSD and Windows; `attach` to a running agent.

## 0.1.0

- First release: pairing by QR, sport bookings from Backend events, ntfy notifications.
