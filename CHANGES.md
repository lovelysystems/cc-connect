# Changes

Downstream-only changes on top of upstream cc-connect, grouped by the upstream base
they sit on (newest first). See `DOWNSTREAM.md` for the versioning scheme and how
this file evolves across re-bases. Inline `(upstream: …)` marks each item's
upstreaming status: `pending` (not submitted) · `submitted chenhg5/cc-connect#N` ·
`merged` · `superseded by chenhg5/cc-connect#N` (upstream fixed it in another PR) ·
`withdrawn chenhg5/cc-connect#N` (PR closed by us; the change is dropped
downstream).
`(backport: chenhg5/cc-connect#N)` marks an upstream PR we carry early — not ours to
upstream; it drops when that PR lands upstream and we re-base.
Both marks show today's status and sit on a change's newest listing: for a carried
change that is the current base section. Older base sections list what shipped; only an
entry that graduated upstream at the re-base keeps its final marker there.

## v1.5.0

### Unreleased

### 2026-11-30 / v1.5.0-ls.7

#### Fix

- **core**: with `run_as_user`, run `/shell`, `!`, custom-command, cron, timer and webhook `exec`,
  `[[hooks]]`, `/diff`, the workspace clone and `signoff_exec` as the target user, and read skill,
  command, `HEARTBEAT.md` and `/memory` files only when that user owns them; the agent keeps
  `CC_PROJECT`, `CC_SESSION_KEY` and `CC_DATA_DIR` (upstream: pending)
- **tts**: pass `--` before the text to pico2wave (upstream: pending)

#### Feature

- **claudecode**: every rate-limit event logs `claude usage limit` with status, window,
  utilization, reset time and overage status; a turn Claude Code ends in an error logs
  `claude turn failed` (upstream: pending)
- **core**: the API socket reads each caller's uid; a project's `run_as_user` may act only for
  its own projects, and with such a project the socket is `0666` (upstream: pending)
- **core**: a `run_as_user` project stops startup when its user cannot reach the API socket or
  other users can write the socket's folder (upstream: pending)
- **core**: `POST /signoff/withdraw` takes back a signoff card nobody clicked yet (upstream:
  pending)
- **core**: a replaced signoff card no longer sends the agent a report turn (upstream: pending)

### 2026-11-26 / v1.5.0-ls.6

#### Feature

- **core**: `[log] transcript = true` logs every user message and reply in full and every
  tool call with its redacted input, outcome and duration (upstream: pending)
- **core**: `RedactToolText` masks secrets in free-form tool text
  (backport: chenhg5/cc-connect#2160, with downstream additions)
- **claudecode**: tool events carry the call ID; tool results report only real exit codes
  (upstream: pending)

### 2026-11-26 / v1.5.0-ls.5

#### Feature

- **core**: `session_max_age_days` deletes sessions older than the given age with their history,
  names and leftover user metadata, and downloaded attachments older than it, swept hourly
  (upstream: pending)

### 2026-11-20 / v1.5.0-ls.4

#### Fix

- **claudecode**: with `run_as_user`, read and run settings hooks, run the usage readout and
  write inbound attachments as the target user; hooks in the supervisor's `~/.claude` no
  longer run (upstream: pending)

#### Feature

- **core**: signoff cards — `POST /signoff/send` posts an Approve/Cancel card into a
  session's thread, Approve runs `signoff_exec`, the agent gets the outcome; drawn on
  Teams (upstream: pending)

### 2026-11-09 / v1.5.0-ls.3

#### Fix

- **teams**: give inbound images the type their bytes sniff as, never `image/*`
  (upstream: pending)
- **teams**: send `card_loading_text` as written, without the added italic underscores
  (upstream: pending; follow-up to chenhg5/cc-connect#1518)

#### Feature

- **teams**: hand images pasted into channel messages to the agent
  (upstream: pending)

### 2026-11-05 / v1.5.0-ls.2

#### Fix

- **teams**: retry inbound attachment downloads that fail transiently
  (upstream: pending; follow-up to chenhg5/cc-connect#1518)
- **teams**: tell the agent which inbound attachments could not be read and why
  (upstream: pending; follow-up to chenhg5/cc-connect#1518)

#### Feature

- **teams**: send a message with links or formatting to the agent as Markdown
  (upstream: pending; follow-up to chenhg5/cc-connect#1518)

### 2026-10-06 / v1.5.0-ls.1

#### Fix

- **claudecode**: AskUserQuestion reaches its interactive prompt in `dontAsk` /
  `bypassPermissions` modes instead of being auto-decided
  (upstream: superseded by chenhg5/cc-connect#1880, merged)
- **claudecode**: resume sessions against the agent's real working directory
  (upstream: submitted chenhg5/cc-connect#1581)
- **core**: stop duplicating pre-boundary text on non-preview streaming cards
  (upstream: submitted chenhg5/cc-connect#1528)
- **display**: quiet mode delivers only the text after the last tool call and handles
  NO_REPLY on streaming cards; `[display].prepend_pre_tool_text = true` keeps the text
  before it (upstream: submitted chenhg5/cc-connect#1919; completes chenhg5/cc-connect#1320)
- **slack**: ignore edited @mentions instead of re-running the agent
  (upstream: merged)
- **slack**: working-indicator reactions target the summoning message, not the
  thread root (backport: chenhg5/cc-connect#1523, merged)

#### Feature

- **teams**: Microsoft Teams connector — inbound/outbound messaging, streaming
  Adaptive-Card replies, interactive permission/question card buttons, inbound
  1:1 files/images, outbound inline images, and proactive sends via serviceURL
  reconstruction (upstream: submitted chenhg5/cc-connect#1518)
- **teams**: read files attached to the bot in a channel via Microsoft Graph
  (upstream: pending; follow-up to chenhg5/cc-connect#1518)

#### Revert

- **core**: API control socket access for `run_as_user` agents
  (upstream: withdrawn chenhg5/cc-connect#1580)

## v1.5.0-beta.2

### 2026-07-17 / v1.5.0-beta.2-ls.1

#### Fix

- **claudecode**: AskUserQuestion reaches its interactive prompt in `dontAsk` /
  `bypassPermissions` modes instead of being auto-decided
- **claudecode**: resume sessions against the agent's real working directory
- **core**: open the API control socket to `run_as_user` agents
- **core**: stop duplicating pre-boundary text on non-preview streaming cards
- **display**: quiet-mode streaming-card NO_REPLY handling
- **slack**: ignore edited @mentions instead of re-running the agent
- **slack**: working-indicator reactions target the summoning message, not the thread root

#### Feature

- **teams**: Microsoft Teams connector — inbound/outbound messaging, streaming
  Adaptive-Card replies, interactive permission/question card buttons, inbound
  1:1 files/images, outbound inline images, and proactive sends via serviceURL reconstruction
- **teams**: read files attached to the bot in a channel via Microsoft Graph
