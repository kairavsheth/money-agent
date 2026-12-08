# Android app

Sideloaded Kotlin app in `android/`. It reads bank SMS and bank or UPI app notifications, keeps the raw
text encrypted on the phone, sends redacted events to the backend (`docs/api.md`), and asks about each
debit within 5 seconds.

## Modules

| Module | What | Build |
| --- | --- | --- |
| `android/core` | Pure Kotlin/JVM: redactor, sender templates, capture policy, dedupe, quiet hours, request signing, API client | Any JDK 17+: `cd android && ./gradlew :core:test` |
| `android/app` | Android: Keystore key, Room + SQLCipher queue, SMS receiver, notification listener, WorkManager sync, nudges, Compose screens | Needs the Android SDK; `settings.gradle.kts` only includes it when `sdk.dir` or `ANDROID_HOME` is set. CI builds it (`.github/workflows/android.yml`) and uploads the APK as the `money-agent-apk` artifact |

## Capture path

1. `SmsReceiver` (multi-part SMS joined per sender) or `TxnNotificationListener` (only packages that
   have a template; every other app's notifications are ignored unread) calls `CaptureProcessor`.
2. `CapturePolicy` decides what is kept: known bank headers; unknown business headers whose text reads
   like a transaction (captured unparsed for the backend's fallback); known apps only when the text
   reads like a transaction (offers are ignored). OTPs and personal SMS (phone-number senders) are
   never stored.
3. Sender templates parse the unredacted text (`parsed.reference` survives); the redactor produces
   `text_redacted`. Raw text stays in the SQLCipher database, whose key is wrapped by a Keystore AES key.
4. Local dedupe: the same payment seen as SMS and as an app notification (same reference, or same
   amount and direction within 10 minutes when one side has no reference) is marked and never nudged
   twice. Both are still sent; the backend decides for the household.
5. The processor tries to sync for up to 3.5 s. If the backend answers `new`, the nudge carries the
   proposal and suggested category. Otherwise the phone nudges from its own parse at once and the
   backend's version later replaces it in place without alerting again. A `duplicate` result clears it.
6. Confirm and "Not a payment" are notification actions; Change and Categorise open a small category
   picker (cached `GET /categories`, a typed new category becomes `Expenses:Foo:Bar`). Answers are
   queued and sent by the same sync; an answer the backend refuses (for example, the account isn't in
   the registry yet) stays queued, is retried each sync, and is shown on the home screen.
7. `SyncWorker` drains the queue whenever there is a network (a plain one-off job, plus every 15 minutes);
   batches are at most 200; a 400 is bisected so one bad event can't block the queue.
   `HeartbeatWorker` posts `/heartbeat` every 6 hours.

Later stages on the phone:

- **P2.** A result with `auto_posted` gets a silent "Filed as …" notification with only Change. The
  backend's learned templates (`GET /templates`, refreshed daily and at registration) are tried after
  the bundled ones, on the redacted text exactly as the server does. Without FCM, each sync pulls
  `GET /proposals` and nudges silently, once, about questions this phone hasn't asked yet (an unparsed
  alert the server read later), at most 5 per sync.
- **P3.** `who_made` nudges carry one button per member (from `GET /members`, cached for a day; more
  than three members puts the rest behind "Someone else"). The details form has a "For" row (me,
  family, shared, or another member) sent as `spent_for`. The People tab shows balances, inbox items,
  settle-ups with a Pay button, and contacts: a picked contact's number is hashed on the phone
  (`+91` and 10 digits for Indian numbers) and only the hash is sent. Pay builds the same
  `upi://pay` link as the backend's `upi.Link` and opens the system chooser; if the UPI app refuses
  the amount, "Open without amount" copies it to the clipboard and opens the link without one.
- **Splitwise linking.** The People tab has a Splitwise row (hidden if the status can't be read):
  *Link* calls `POST /splitwise/link` and opens the returned consent URL in the browser
  (`ACTION_VIEW`; no SDK, no permission); on return the screen's refresh calls `GET /splitwise/link`,
  which finishes the link and shows "Linked as <name>". *Unlink* (with a confirm) calls `DELETE`. A
  `splitwise_relink` inbox item carries a "Link Splitwise" button.

Quiet hours (default 22:30 to 07:00, set on the Setup tab) turn the heads-up into a silent notification.

## Templates

`core/.../templates/BankTemplates.kt` and `AppTemplates.kt`, written from scratch for this project:
HDFC, ICICI, SBI, Axis, Kotak SMS; Google Pay, PhonePe, Paytm notifications. Each template has at
least three synthetic fixtures in `core/src/test/resources/fixtures/<bank>.json`, and
`TemplateFixturesTest` fails if a template has fewer. The shapes are realistic guesses: an alert that
doesn't match is still captured, unparsed, and the backend's fallback reads it.

To add a template: write the pattern (named groups `amount`, `last4`, `ref`, `party`, `vpa`, `date`,
`time`), add 3 or more fixtures including a negative one, run `./gradlew :core:test`.

## Permissions

| Permission | Why |
| --- | --- |
| `RECEIVE_SMS` | Live bank alerts |
| `READ_SMS` | "Read past history": reads the SMS inbox back to a date the member picks, through the same filter and redactor as live alerts. Asked for only when a backfill starts |
| Notification listener | Bank and UPI app alerts that never arrive as SMS |
| `POST_NOTIFICATIONS` | Nudges |
| `INTERNET` | The backend, over HTTPS only (cleartext is blocked) |
| `RECEIVE_BOOT_COMPLETED` | Restart that service and the periodic sync after a reboot |
| `REQUEST_IGNORE_BATTERY_OPTIMIZATIONS` | The Setup tab's "Fix" button for battery optimisation |
| `RECORD_AUDIO` | Dictation, asked the first time the "Say it" button is held |
| `REQUEST_INSTALL_PACKAGES` | Installing its own updates (the user confirms each one) |
| `ACCESS_FINE_LOCATION`, `ACCESS_COARSE_LOCATION` | Where a payment happened (place and city on each transaction, trip detection). Asked from Setup; nothing runs without it |
| `ACCESS_BACKGROUND_LOCATION` | The same while the app is closed, which is when most alerts arrive ("Allow all the time", asked separately from Setup) |

Backups and device transfer are disabled: the database key lives in this phone's Keystore.

## Running in the background

The app never runs a foreground service, so Android never lists it as "active" in the background.
Everything is woken by the system and then exits: the manifest SMS receiver (live SMS), the
notification listener (bound by Android itself; it asks to be rebound if a battery saver drops it),
and plain WorkManager jobs (sync every 15 minutes, location every 30, heartbeat every 6 hours,
templates daily). No location listener stays registered. Phones that kill background apps still need
the battery optimisation exemption and autostart from Setup.

## Location (where a payment happened)

`location/LocationTracker` keeps recent fixes on the phone (48 hours) without GPS and without a
standing listener: the last fix any app already asked for (read on demand, free), one network-provider fix (Wi-Fi and cell) when an alert
arrives with no fix in the last 15 minutes, and `LocationWorker` about every 30 minutes (skipped when
a fix from the last 20 minutes exists). The phone's geocoder names the area and city. Each captured
alert carries the fix nearest its time (`location` on `POST /events`); the rest go to
`POST /locations`, one per place visit. The backend clusters fixes into household places (rounded
centre, area, city), drops raw fixes after 30 days, and places payments the phone never saw (an
emailed alert) from the payer's fix within 20 minutes.

## Where a transaction came from

History rows and transaction cards show small source icons (SMS, app notification, email,
statement, Splitwise, voice, location) from `sources` on `GET /timeline` and the card's `txn`.
Tapping them opens a sheet from `GET /txn/{entry_id}/sources` or `GET /proposals/{id}/sources`: each
fact (account, category, who spent, plan, place) with the icon of what gave it, then every source
(what made it, what confirmed it, what added details) with its redacted text, and the ledger lines.

## Plans and dictation (P4)

- **Say it** (bottom right of Captured, To answer and Plans): hold the button and speak; letting go
  uploads the recording (AAC in MP4, mono 16 kHz, 60 s at most) as `POST /dictation` multipart. A
  recording that fails to upload is kept in the cache and offered again with "Try again". Or type the
  line, or (Android 12+ with an offline speech model) tap "Speak (on this phone)", which uses
  `SpeechRecognizer.createOnDeviceSpeechRecognizer` only, so the words don't leave the phone except to
  our server. The server needs that transcript when it has no audio transcription configured.
- The confirm card shows what was heard and read, and the outcome. A `needs_confirm` reading can have
  its amount, what and category fixed before "Save" (the whole reading goes back as `edits`, since the
  server replaces it rather than merging); a `not_understood` one can be retyped as a new dictation.
- **Plans** tab: reminders (inbox kinds for trips, refunds, card bills, subscriptions, bills, deadlines,
  floats and dictated reminders; the People tab keeps the rest), trips with their bookings, money
  we're waiting for, household bills, deadlines and cash handed over, each with an Add form.
- **Tag new payments**: a trip switched on (from its card, or the "On a trip?" chip on Captured) is
  stored on the phone, and every capture carries its `context_id` until the trip's end date passes or
  it is closed. Stored per capture row (database version 3), so a queued capture keeps the trip it was
  made on.

## Install and set up

1. On the phone, open `https://money.nitinsheth.com/app` and download the app (or take
   `money-agent-<version>-release.apk` from a green `android` workflow run). Allow the browser to
   install apps when Android asks.
2. Android 13+: App info, ⋮, "Allow restricted settings", then grant SMS and notification access.
3. Exempt the app from battery optimisation; on Xiaomi, Oppo, Vivo, Realme and similar, turn on autostart.
4. Get an invite code (`moneyctl invite -household 1 -name NAME`, or `-member ID` for another phone of
   an existing member) and register with the server's https address.
5. Register each account the alerts name (`POST /accounts`) so answers can post; until then they wait.

## Releases and updates

The app is sideloaded (Play won't allow `RECEIVE_SMS`), so it updates itself:

- **Signing.** Release builds are signed with the household key from the repo secrets
  `ANDROID_KEYSTORE_B64` (base64 of the PKCS12 keystore), `ANDROID_KEYSTORE_PASSWORD`,
  `ANDROID_KEY_ALIAS`, `ANDROID_KEY_PASSWORD`. The keystore and its passwords are kept off the repo
  (Kairav's keys folder). Losing the key means every phone must uninstall once to move to a new one.
  Without the secrets (local builds) release falls back to the debug key.
- **Versions.** CI sets the version code to minutes since 2025-01-01, so every CI build installs over
  any older one. The version name is `android/RELEASE` on releases, else `0.0.<code>-<sha>`.
- **Artifacts.** Each `android` run uploads `money-agent-<version>-release.apk` and `...-debug.apk` as
  two separate unzipped artifacts. Debug builds use the runner's debug key and don't install over release ones.
- **Publishing.** Change the version in `android/RELEASE` (e.g. `0.3.0`) and merge it to main.
  `android-release.yml` builds that version and uploads `app/money-agent-<version>-release.apk` and
  `app/latest.json` to R2 (secrets `R2_ACCOUNT_ID`, `R2_ACCESS_KEY_ID`, `R2_SECRET_ACCESS_KEY`;
  bucket `money-agent`). It refuses to publish without the signing key. (Not tags: the cloud
  sessions can't push tags.)
- **Serving.** The backend reads them from its own R2 bucket: `GET /app/latest.json` (version code,
  name, SHA-256, size), `GET /app/download` (redirect to a 30-minute signed R2 link), `GET /app` (a
  download page for new phones). All public; the APK holds no secrets.
- **On the phone.** Release builds check `/app/latest.json` when the app comes to the front. A newer
  version code shows an "Update available" bar; tapping it downloads the APK, checks its SHA-256 and
  hands it to Android's installer. The first time, Android asks to allow installs from this app.

## End-to-end test

`E2eTest` runs the phone's client against a real backend with a P-256 key signing exactly as the
Keystore does: register, events (parsed, unparsed), resend of the same `client_id`s, the same payment
from a notification (duplicate), proposals, categories, change and reject answers, a second answer
(409), heartbeat, served templates, members, balances, inbox, a contact round trip with its UPI
link, a `spent_for: family` answer, then P4: a trip and a capture tagged to it, dictation as JSON and
as multipart audio with a transcript (and its resend), a question, an obligation opened twice with one
`client_ref` and cancelled (then 409), a bill, a deadline, a cash float given and returned, bookings,
closing the trip (then 409), and a forged signature (401). It is skipped unless both variables are set:

```
MONEY_E2E_URL=http://localhost:8080 MONEY_E2E_INVITE=XXXX-XXXX-XXXX-XXXX ./gradlew :core:test --tests '*E2eTest*'
```

## Not yet

- FCM (needs a Firebase project and the Firebase SDK; the phone pulls instead: sync on every capture,
  every 15 minutes, and the To answer tab).
- Place clusters (`place_id` is always null), so trips are tagged by date, Splitwise and narration only.
- Editing or deleting a bill or deadline from the phone, and closing an obligation by hand with an entry.
- Recording a settle-up in Splitwise after the debit arrives.
- Past-SMS scan to propose registry entries; the account-registry prompt on the phone.
- Release signing with a private key: release builds are signed with the CI debug key for sideloading.
