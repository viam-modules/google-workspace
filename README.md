# google-workspace

A [Viam](https://viam.com) module (`viam:google-workspace`) that keeps your Google data on a machine
you control:

- `viam:google-workspace:gmail-syncer` copies a Gmail mailbox, attachments included, into MongoDB.
- `viam:google-workspace:photos-syncer` copies a Google Photos library to a local folder.
- `viam:google-workspace:mail` gives a [`viam:chat-agent:agent`](https://github.com/viam-modules/chat-agent)
  read-only tools to search and read that mail.
- `viam:google-workspace:accounts` is a browser page that signs the syncers in to Google.

Your data only moves between Google and the MongoDB and folders you configure. Nothing is sent to a
hosted service.

## Bring your own Google OAuth client

There is no shared OAuth client. Gmail read access (`gmail.readonly`) is a restricted scope, so each
user creates their own client in their own Google Cloud project:

1. In the [Google Cloud console](https://console.cloud.google.com/), create a project and enable the
   APIs you need: **Gmail API** (gmail-syncer), **Google Calendar API** (optional, for
   `calendar_events`), **Google Drive API** (photos-syncer).
2. Configure the OAuth consent screen: External, and add yourself as a test user. Add the scopes you
   use: `gmail.readonly`, `calendar.readonly`, `drive.readonly`.
3. Create an OAuth client of type **Desktop app** and note its client id and secret (or download its
   JSON and use `credentials_file`).

While the consent screen is in **Testing** mode, Google expires refresh tokens after 7 days; the
syncers say so in their status and the accounts page warns two days ahead. Publishing the app
("In production", unverified is fine for your own account) avoids the weekly sign-in.

## Talking to your mail

```json
"components": [
  { "name": "gmail", "api": "rdk:component:generic", "model": "viam:google-workspace:gmail-syncer",
    "attributes": { "client_id": "<id>.apps.googleusercontent.com", "client_secret": "<secret>" } },
  { "name": "mail", "api": "rdk:component:generic", "model": "viam:google-workspace:mail", "attributes": {} },
  { "name": "accounts", "api": "rdk:component:generic", "model": "viam:google-workspace:accounts", "attributes": {} },
  { "name": "chat", "api": "rdk:component:generic", "model": "viam:chat-agent:agent",
    "attributes": { "chat_models": ["vllm"], "tool_components": [{ "name": "mail" }, { "name": "gmail" }] } }
]
```

The agent gets the mail tools from `mail` and `calendar_events` from `gmail` (when `calendar` is on).
A local model server such as [`viam:vllm:vllm`](https://github.com/viam-modules/vllm) keeps
everything on the machine.

## gmail-syncer (`viam:google-workspace:gmail-syncer`, API `rdk:component:generic`)

Keeps a MongoDB database in sync with a Gmail mailbox using the Gmail API (no Google Takeout):

1. **Backfill**: lists every message (including Spam/Trash by default) and fetches each one as raw
   RFC 822 with parallel workers, rate limited to stay under Gmail's per-user quota
   (default 95 units/s. Google caps each user at 6000 units/minute and a raw messages.get costs 60 units, so about 1.6 messages/s, roughly 5,700 an hour or 135,000 a day). Quota errors pause all workers and retry. Resumable: a restart skips what is already stored.
2. **Incremental**: replays Gmail's history API every `poll_interval_sec` for new messages,
   deletions and label changes. If the history bookmark expires, it rescans automatically.

Mail only moves between Gmail and the Mongo you configure. Nothing else sees message content.

### What gets stored

| Where | What |
| --- | --- |
| `messages` collection | One doc per Gmail message, `_id` = `<account>/<gmail id>`, plus `account` and `gmailId`: `threadId`, `labelIds`, `internalDate`, parsed `from`/`to`/`cc`/`bcc`/`replyTo`, `subject`, `date`, `messageId`, `inReplyTo`, `references`, all `headers`, decoded `textBody` and `htmlBody` (capped at 2 MB each, `bodyTruncated` set if cut), `attachments` metadata, `deleted`/`deletedAt` |
| `raw` GridFS bucket | The full original message (same `_id` as the message doc), so nothing is ever lost |
| `attachments` GridFS bucket | Every attachment and inline part (images, PDFs, forwarded `.eml`, ...), `_id` = sha256 of the bytes, deduplicated across messages. `messages.attachments[].sha256` points here |
| `labels` collection | Label id to name |
| `sync_state` collection | Per-account bookmark (`historyId`, backfill status) |

Messages deleted in Gmail are kept and flagged `deleted: true`.

### Multiple Gmail accounts

Add one `gmail-syncer` component per account, all pointing at the same `mongo_uri`/`database`.
Everything is keyed by account (messages, raw files, labels, sync state), attachments are
deduplicated across accounts, and each component keeps its own token
(`gmail-token-<component name>.json` in the module data dir), so run the auth wizard on each.

### Setup

1. **Google Cloud**: create a project, enable the Gmail API, configure the OAuth consent screen
   (External, add yourself as a test user), then create an OAuth client of type **Desktop app**.
   Note its client id and client secret.

   > While the consent screen is in **Testing** mode, Google expires refresh tokens after 7 days.
   > The syncer says so in its status when it happens; just run the auth wizard again.
   > Switching the app to "In production" (unverified is fine for personal use) avoids the weekly expiry.

2. **MongoDB**: a local `mongod` (default `mongodb://localhost:27017`) or any URI you control.

3. **Viam config**: add the module, then a generic component:

   ```json
   {
     "name": "gmail-syncer",
     "api": "rdk:component:generic",
     "model": "viam:google-workspace:gmail-syncer",
     "attributes": {
       "client_id": "<id>.apps.googleusercontent.com",
       "client_secret": "<secret>",
       "mongo_uri": "mongodb://localhost:27017",
       "database": "google_workspace"
     }
   }
   ```

   Instead of `client_id`/`client_secret` you can point `credentials_file` at the client JSON
   downloaded from Google. Optional attributes: `token_file` (defaults to
   `gmail-token-<component name>.json` in the module's data directory), `workers` (8), `quota_units_per_second` (95; Google does not allow more than 6000/minute per user),
   `poll_interval_sec` (60), `include_spam_trash` (true), `query` (Gmail search to limit the backfill),
   `refresh_token_days` (7: how long a Google sign-in lasts while the OAuth app is in Testing mode; set 0 once it is
   published. Only used to report when the sign-in expires), `calendar` (false: also ask for read-only
   Google Calendar access, see `calendar_events` below; turning it on needs one new sign-in and the
   Google Calendar API enabled in the Google project).

4. **Authorize.** Easiest is the **Google accounts** page (`http://<machine>:8887/`, see
   `viam:google-workspace:accounts` below): it lists every syncer, says which need signing in (including expired
   tokens), and has a **Sign in with Google** button. Opened as `http://localhost:8887/`
   (on the machine, or through `ssh -L 8887:localhost:8887 <machine>`), Google sends you straight back
   to the page and sign-in finishes by itself. From any other address Google lands on the
   `127.0.0.1:8085` page below; paste its address into the box the page shows.

   Or use the wizard in the Viam UI, on the component's DoCommand panel:
   1. Send `{"command": "auth_url"}` and open the returned `url` in a browser. Approve read-only Gmail access.
   2. The browser lands on an `http://127.0.0.1:8085/?state=...&code=...` page that fails to load.
      That's expected. Copy the whole URL from the address bar.
   3. Send `{"command": "auth_code", "code": "<the URL you copied>"}`. The token is saved and syncing
      starts immediately; it survives restarts.

### DoCommand

- `{"command": "status"}`: phase (`needs_auth`, `backfill`, `incremental`, `idle`), `needs_auth`
  (also true when Google rejects an expired token), `signed_in_at` and `auth_expires_at` (RFC 3339, recorded
  at sign-in in `<token file>.meta.json`; missing for tokens signed in before that), progress counters, last
  error, and stored message/attachment counts. The Gmail accounts page shows the expiry and warns two days ahead.
- `{"command": "sync_now"}`: start a sync pass immediately.
- `{"command": "auth_url"}` / `{"command": "auth_code", "code": "..."}`: the auth wizard above.
  `auth_url` also takes `redirect_url`, any `http://` loopback URL (127.0.0.1, [::1], localhost; any
  port and path), which the accounts page uses to have Google return to itself.
- `{"command": "calendar_events", "start", "end", "query", "calendar"}` (needs `calendar: true`): Google
  Calendar events in a time range (default the next 24 hours), in the machine's local time, with
  location, meeting rooms, the user's response, and the current time.
- `{"command": "tools"}` / `{"command": "call_tool", "name": "calendar_events", "arguments": {...}}`: the
  same as a tool for a `viam:chat-agent:agent`. List the syncer in the agent's `tool_components` and
  the agent gets `calendar_events` (nothing while `calendar` is off). Give that agent only the switches
  it needs (chat-agent 0.0.4+: `"viam_access": "off", "viam_switches": ["trafficlights"]`), and a job
  calling its `prompt` DoCommand every few minutes can act on the schedule, e.g. "if I'm in a meeting
  in room A1 now, set trafficlights to red, otherwise green". Don't combine the calendar with
  `viam_access: full`: anyone can send you an invite, and its title and location reach the model
  (see chat-agent's [Limiting a chat](https://github.com/viam-modules/chat-agent#limiting-a-chat)).

## photos-syncer (`viam:google-workspace:photos-syncer`, API `rdk:component:generic`)

Copies your whole Google Photos library (original photos and videos plus Google's metadata) to a
local folder, one copy of each file however many albums and exports it shows up in.

**Why Takeout:** since March 31, 2025 the Google Photos Library API only lets an app read what
that app uploaded ([Google's notice](https://developers.google.com/photos/support/updates)), so no
tool can list your library through the API any more. Google Takeout is the one supported way to
get all of it. Takeout can deliver straight to Google Drive and repeat every two months for a year;
the syncer watches Drive, downloads each archive part, unpacks it, and deletes its local copy.
Archives you download yourself can be dropped into an inbox folder instead.

### Setup

1. **Takeout:** at [takeout.google.com](https://takeout.google.com) deselect all, select only
   Google Photos, then choose *Add to Drive*, *Export every 2 months for 1 year*, `.zip` and the
   largest part size (50 GB). The first export can take hours to a day or two. Make sure Drive has
   room for it.
2. **Google Cloud:** in the same project as gmail-syncer, enable the **Google Drive API**, add
   the `.../auth/drive.readonly` scope to the consent screen, and reuse the Desktop app client.
3. **Config:**

   ```json
   {
     "dest_dir": "/data/photos",
     "client_id": "....apps.googleusercontent.com",
     "client_secret": "..."
   }
   ```

   Optional: `inbox_dir` (default `<dest_dir>/takeout-inbox`), `drive_folder_id` (only look in one
   Drive folder), `mongo_uri`/`database` (default local `google_workspace`), `poll_interval_sec` (default
   3600), `token_file`, `refresh_token_days`. Leave out the client to only import the inbox.
4. **Sign in** on the web app's *Google accounts* page, or with DoCommand `{"command": "auth_url"}`
   then `{"command": "auth_code", "code": "<redirect URL>"}`, as for gmail-syncer.

DoCommands: `status` (phase, current archive, download progress, counts), `sync_now`,
`auth_url`, `auth_code`.

### What gets written

| Where | What |
| --- | --- |
| `<dest_dir>/<year>/<file name>` | Each photo or video, the year from Takeout's "Photos from <year>" folder or its metadata, file time set to when it was taken. A different file with a taken name gets `-<first 8 of sha256>`. Files only seen in an album so far wait in `unknown-date/` and move once their year is known |
| `photos` collection | One doc per file, `_id` = sha256: `file` (path under dest_dir), `size`, `takenAt`, `title`, `description`, `geo`, `people`, `albums`, `favorited`/`archived`/`trashed`, `url`, `accounts`, `takeoutPaths` |
| `photos_sidecars` collection | Takeout's JSON metadata by file, kept because a file and its metadata can be in different archive parts |
| `photos_imports` collection | Archives imported completely (Drive file id or local file), with counts |

Later exports contain the whole library again: files already imported from the same path with the
same size and checksum are skipped without being written, but each export is still downloaded in
full. Nothing is ever deleted from `dest_dir` or from Google.

## mail (`viam:google-workspace:mail`, API `rdk:component:generic`)

Read-only tools over the gmail-syncer `messages` collection, for a `viam:chat-agent:agent` that lists
this component in `tool_components`: `search_mail`, `read_message`, `read_thread`, and
`read_attachment`. It hands the agent the matching system prompt text, and builds the full-text index
(`messages_text`; an existing text index on `messages` is reused) and the attachment text
index in the background. Attachment text is extracted locally: poppler, tesseract (apt-installed when
missing and running as root), and Go for Office files.

Attributes, all optional: `mongo_uri` (`mongodb://localhost:27017`), `database` (`google_workspace`), `accounts`
(limit which mailboxes it sees), `include_spam_trash`, `ensure_text_index` (default true; on a million
messages this takes a while, and full-text search errors until it's done), `attachments`
(`{"off": true}`, `index` (default true), `ocr` (default true), `workers` (4)).

DoCommand: `tools` and `call_tool` (the chat agent's tool protocol), and `status` (text index build,
attachment index progress).

## accounts (`viam:google-workspace:accounts`, API `rdk:component:generic`)

The **Google accounts** page: it finds every gmail-syncer and photos-syncer by asking each generic
component for its status (or pass `?syncers=a,b`), shows which need signing in, and signs them in to
Google. It's TypeScript on the Viam TypeScript SDK ([`webapp/src`](webapp/src)), served on port 8887
by default with the machine's credentials in cookies, and also a Viam application. Attributes, all
optional: `port`, `host` (`127.0.0.1` keeps it on the machine), `password` (HTTP basic auth). The page
hands out the machine's API key, so set `password` or bind to `127.0.0.1` unless you trust everyone on
the network.

```json
{ "name": "accounts", "api": "rdk:component:generic", "model": "viam:google-workspace:accounts", "attributes": {} }
```

## Development

```sh
make build          # bin/google-workspace (builds the web page first; needs Node.js)
make webapp         # just the web page, into webapp/dist (embedded by the binary)
MONGODB_TEST_URI=mongodb://localhost:27017 make test
```

`go build` and `go test` work without Node: an unbuilt `webapp/dist` embeds a placeholder page.
Tests that need Mongo are skipped without `MONGODB_TEST_URI` locally and required in CI.

## License

Apache 2.0, see [LICENSE](LICENSE).
