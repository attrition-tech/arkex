# arkex

A terminal AI agent for your own models. Read, edit, and run code with
OpenAI-compatible APIs, local model servers, or a ChatGPT subscription.
One binary. No telemetry. MIT licensed.

## Install

**macOS / Linux**

```sh
curl -fsSL https://get.arkex.dev/install.sh | sh
```

[Inspect the installer](https://get.arkex.dev/install.sh) before running it.
Installs to `~/.arkex/bin`. Releases include signed checksums; set
`ARKEX_REQUIRE_SIGNATURE=1` to require installer signature verification.

Supported: macOS Apple Silicon/Intel and Linux ARM64/x64.
Update with `arkex update`.

On Linux, shell and write-capable tools require distro-provided Bubblewrap at
`/usr/bin/bwrap` and enabled unprivileged user namespaces. Ubuntu releases that
restrict user namespaces through AppArmor also need an AppArmor profile that
permits `/usr/bin/bwrap` to create them; keep the system-wide restriction
enabled. On macOS, arkex uses the built-in `/usr/bin/sandbox-exec`. If the
platform sandbox is unavailable, affected tool execution is blocked. Windows is
not supported.

### Reinstall or start fresh

Close other Arkex processes before resetting state. These commands also work
when `config.json` is invalid:

| Command | Effect |
| --- | --- |
| `arkex config reset --dry-run` | Show the exact global configuration paths; change nothing. |
| `arkex config reset` (or `config flush`) | Reset settings, connections and configured API keys; keep ChatGPT sign-ins and sessions. |
| `arkex config reset --all` | Also reset local sign-ins and saved sessions for **all workspaces**, including history snapshots. |
| `arkex update --reinstall` | Download, verify and replace the binary even at the same version; keep all data. |
| `arkex update --fresh` | Reinstall, then perform the full reset only after installation succeeds. |

Reset requires typing `reset` at the prompt, or passing `--yes` explicitly.
Selected entries move to a private `.reset-backup-*` directory inside
`~/.arkex` (or `$ARKEX_HOME`); the command prints its exact path. To restore,
close Arkex and move those entries back, preserving any newer state first.
**Backups retain credentials and conversation contents.** This is a recoverable
reset, not secure erasure or remote OAuth revocation; disconnect Arkex in ChatGPT
Settings if you also want to revoke access.

Neither reset scope changes your executable, workspace files, project-local
`.arkex/config.json`, unrelated files, or previous backups. Project settings
continue to apply. Reinstall refuses to downgrade a newer installed release.

If the binary cannot run, rerun the installer to replace it while preserving
data. To explicitly request a fresh install instead, pass `--fresh --yes`:

```sh
curl -fsSL https://get.arkex.dev/install.sh | sh -s -- --fresh --yes
```

## Configure

Run `arkex` in your project and open `/connections`. There are two kinds:

- **LLM server → Other:** enter an OpenAI-compatible base URL and an API key if
  your server requires one. **Add connection** imports all returned model IDs
  and discovers their reasoning options automatically. Servers without a model
  list still allow entering IDs. This covers local, private and hosted endpoints
  without vendor-specific presets.
- **Subscription → ChatGPT:** sign in through the browser and choose a model
  available to your account.

Config v5 converts existing `api-key` and `runtime` kinds to `llm-server` without
changing their URLs, credentials, models, reasoning settings, or selectors.
Loading does not rewrite the file; the next config edit or `arkex config migrate`
saves the upgrade and keeps a backup. Existing LLM servers and subscriptions stay
as configured.

Configuration and sessions stay in `~/.arkex/`. API keys can reference environment
variables instead of being stored directly, for example `"apiKey": "$MY_API_KEY"`.
Prompts and relevant project content are sent to the model provider you choose.

### Disconnects, retries and timeouts

Transient connection errors, including failures after partial output, restart
the current response from completed conversation history. They do not resume at
the last character. Arkex allows up to three transient retries, or two for
incomplete/malformed responses, sharing one counter and a 30-second automatic
backoff budget per response. This budget covers waits, not generation time.
Backoff starts near one second and doubles with jitter; `Retry-After` can extend
it. If the retry count or wait budget is exhausted, the TUI offers **Try again**
or **Cancel**; noninteractive runs return an error. A manually approved retry
still honors the remaining server delay. Authentication and invalid-request
errors do not enter this retry loop. Esc twice cancels, including during backoff.

The TUI shows the failure reason, retry count and countdown, then a recovery
notice only after a replacement response completes. Partial text from failed
attempts is discarded on restart. Local tools run only after a complete response;
completed tool results remain in history and are not re-executed by the retry
loop. This is not an exactly-once guarantee for newly generated tool calls or
provider-side effects.

Inference has separate timeouts: **five minutes to receive response headers**
and **15 minutes waiting for stream bytes**. Heartbeats count as activity. There
is no total-generation deadline, so an active long response can finish. Override
these per connection with positive Go duration strings such as
`"headerTimeout": "2m"` and `"idleTimeout": "5m"`; `arkex config check` validates
them. Compaction, connection tests and reasoning discovery keep their own limits.

### Automatic reasoning options on a custom server

Arkex checks every enabled model saved on an **LLM server** connection and saves
its available effort/toggle choices automatically. `/effort` only selects an
effort; there is no check, preview or apply workflow. ChatGPT continues to use
its account catalog rather than synthetic checks.

Discovery runs in the background when adding/editing a connection, opening or
resuming a session, switching models, and after turns. Results are cached per
model for **24 hours**; failures retain previous settings and defer another
attempt for **15 minutes**, at the next boundary. Changed endpoint, credential
configuration, headers or controls invalidate that cache. Disabled entries are
not checked. Concurrent Arkex processes share the cache and do not duplicate
an in-progress check. Quitting cancels background work.

Noninteractive calls refresh only their selected model before inference when
its cache is stale. This can delay a first call; subsequent calls reuse the
cache. Discovery failure does not prevent using the connection.

Checks use the configured endpoint, key and headers and send only a synthetic
prompt, never history, attachments or tools. They can incur provider charges:
at most **35 requests per model**, each requesting **64 output tokens**, with a
15-second request timeout and a three-minute limit per model. Models are checked
sequentially; there are no HTTP retries or redirects. The configured reasoning
format is tried first, then other formats Arkex supports, preferring effort
levels over toggle-only results.

Choices are reported as **accepted by server** only when valid settings are
accepted and a deliberately invalid control is rejected with a relevant validation
error. A permissive server is **inconclusive**, not assumed to ignore the field.
Request acceptance does not prove that the model uses a setting or that High
reasons more than Low. Authentication, rate-limit and transport failures discard
partial results. Fixed request/control overrides in `compat.extraBody` block the
check rather than being silently removed.

An inconclusive result offers only **Default**, not guessed controls. **Default**
leaves effort to the provider; checking cannot discover its default effort.
Refreshed options apply only while idle, never during an active run. A valid
session choice is retained; a choice no longer offered falls back to Default
with a notice. Saved sessions with an unavailable effort still require choosing
a replacement when resuming. Discovery preserves history, the default model,
other model metadata and unknown config keys. Edits/deletions prevent stale
results from overwriting newer settings. No data wipe or migration is needed.

### Sign in with ChatGPT

Choose **Subscription → ChatGPT → Continue with ChatGPT** in `/connections`.
Arkex uses OpenAI's official open-source Sign in with ChatGPT flow and public
Responses API, not the private Codex backend. Existing ChatGPT connections need
a fresh browser sign-in; old credentials cannot be reused. Your saved sessions
and connection settings remain. Refetch models after signing in to see the
models currently available to your account.

Signing in and granting ChatGPT plan usage are separate. If the browser grants
only identity access, Arkex keeps the registration but blocks inference and
offers **Enable ChatGPT plan usage**. Availability and limits depend on OpenAI's
preview and your account; manage usage at `https://chatgpt.com/settings/usage`.
For an API key instead, use **LLM server → Other** with a Chat Completions endpoint.

Credentials, account-bound client IDs, and the installation's stable host ID
live in `~/.arkex/auth.json` with owner-only permissions. Refresh tokens rotate
under a cross-process lock. **Sign out** attempts remote revocation and clears
local tokens while keeping the registration and configured models. Deleting a
connection also attempts revocation, then forgets its local registration. If
revocation cannot be confirmed, disconnect the app in ChatGPT Settings.

Inference streams with `store=false` and explicit conversation/tool history.
Failed, incomplete, and disconnected streams are not treated as completed
responses. The current model SDK retains reasoning metadata locally but does
not replay encrypted reasoning; visible messages and tool results are replayed.

For terminal sound/visual alerts, add `"ui": {"bell": true}` to your config.
Alerts fire when retry input is needed and when a run completes, fails, or
pauses—not when you cancel. Off by default; your terminal controls the sound
and may need its bell enabled.

## Use

```sh
arkex                                 # interactive session
arkex -c                              # resume the latest session here
arkex -p "explain this project"        # one-shot answer
```

While the interactive agent is working, **Enter steers** its next model/tool
step; it does not interrupt the current response or cancel running tools.
**Shift+Enter (or Ctrl+J) inserts a newline. Option+Enter (Alt+Enter) queues** a
separate follow-up turn without conflicting with Ghostty's macOS fullscreen
shortcut. Forwarded Cmd+Enter remains supported for existing terminal overrides.
If your terminal cannot distinguish modified Enter keys, use Ctrl+J for a newline
and search for **Queue current draft** in the command palette. Tab still completes
`@file` names. With an empty composer, Tab selects older messages and replies;
Shift+Tab selects newer ones, then returns to the composer. Enter opens the
selected message's actions; `e` edits a selected sent prompt.

The command palette (`/` on an empty composer, or Ctrl+P) starts with common
actions. Search finds the full catalog, including `/rename`, `/compact`, timing,
and **Copy draft**. Unavailable actions explain what is needed. Escape goes back
without losing your search or selection. Settings groups theme, mouse support,
and reasoning effort.

The footer keeps only **model and effort** visible; the session name stays in
the terminal window title. Hover the model for context usage, cumulative
input/output tokens (including naming), and response timing. Click the model or
effort to change it. `/stats` pins the details for keyboard access, including
with mouse support off; Page Up/Down or the wheel scrolls a short panel, and
Escape closes it without stopping a run. `/timing` shows per-request details.
Timings are local to the current session and are not restored on resume.
Approvals, errors, compaction, and pending-message status remain visible.

Click **Copy code** above a code block or **Reply actions** below a reply to copy
its original source, without terminal wrapping. The same actions are available
through Tab then Enter; search **Copy reply or code** for older replies. Sent
messages offer copy, edit/resend, and removal actions. **Copy selection** appears
only when text is selected; existing selection auto-copy behavior is unchanged.

Click a web link in a reply to open it; hover to see its destination in the footer.
Dragging still selects and copies text without opening the link. **Reply actions
→ Links** offers **Open in browser** and **Copy URL**. Over SSH, use Copy URL or
your terminal's link gesture to open it locally; Arkex does not launch a remote
browser. Native terminal hyperlinks remain available when mouse support is off.

Pending messages and their attachment contents are saved locally before the
composer clears. The footer distinguishes **Steering pending** from **Queued**;
the transcript confirms when steering enters context. `/queue` lets you review,
promote, delete, or restore a pending message to the composer. Queued messages
run FIFO, one turn at a time, after successful completion. Stop, errors, safety
pauses and restarting Arkex leave pending work paused for explicit resumption.
Messages retain their selected model; switch back before resuming if it changed.
Current permissions apply at execution. A recorded message is not proof that
the provider received or followed it, and interrupted external effects are not
automatically replayed.

Plain `-p` output buffers each assistant response until it completes, keeping
abandoned attempts out of stdout; retry and recovery notices go to stderr.
Use `--json` with `-p` for live newline-delimited events. JSON consumers should
discard the current attempt's deltas on `request_restart`; `retry_wait` includes
the reason, attempt, limit, deadline and whether output was partial, and
`request_recovered` confirms that the replacement completed.

Tools do not require routine per-call approval. Permission policy uses only
`"allow"` and `"deny"`; known tools are allowed by default and unknown tools are
denied. Set global policy in `~/.arkex/config.json` and optionally tighten it in
`.arkex/config.json` in the project. Project configuration cannot relax a deny.
Config v4 migrates legacy `"ask"` entries to `"allow"` and renames the old
`install_dependency` permission to `packages`, preserving denies under either name.

Reads may access paths outside the workspace. Ordinary writes—including shell
changes—are limited to the fixed workspace and active, run-owned scratch
directory; changing a command's working directory does not expand those roots.
Shell commands run in private copies, never writable binds of live host files.
After completion, arkex captures output into separate trusted files and publishes
changed entries using fresh-file replacement. Existing outside hard links keep
their contents and permissions; subprocesses cannot create new hard links. The
startup probe checks this restriction. Missing confinement blocks execution.

Linux mounts the copies at the original paths. On macOS, use relative paths in
shell code and `$TMPDIR` for scratch: Seatbelt cannot remap paths, so original
absolute workspace/scratch paths remain read-only. The structured `workdir`
field is mapped automatically. Private execution paths expire after the call;
builds embedding absolute paths and absolute symlinks may need adjustment.

Publication preserves regular-file contents, permission bits and modification
times, directories, and symlink entries. Unchanged files are left alone. Host
edits conflicting with command changes stop preflight before any publication;
unrelated edits survive. This is optimistic, **not a multi-file transaction**:
an editor can race the final check/rename, and application failures can leave
earlier entries applied. Avoid editing the same files while a command runs.
Nonzero command exits still publish valid changes; cancellation discards
unpublished changes. Unsupported entries (devices, sockets, FIFOs), directory
type transitions, and symlinks into private execution paths block publication.
Publication does not reproduce ownership, ACLs, arbitrary xattrs or hard-link
identity. Each root is staged before execution and content-hashed afterward,
without a default size/count cutoff. Only changed regular files receive a second,
trusted capture; unchanged trees need no further host scan. On macOS, eligible
files use APFS copy-on-write clones when supported, including trusted capture;
other files and Linux use ordinary copies. Clones have separate inodes and may
retain source extended attributes, but are never directly promoted into the live
workspace. Preparation and hashing still cost time on large projects. The shell
timeout covers execution, not preparation or publication; caller cancellation
applies throughout.

This boundary assumes a trusted host that does not move authorized roots,
insert mount aliases, or inject host inodes into private execution directories.
Replacing an inside hard link can still change shared link-count/ctime metadata.
It is not remote, network or availability protection: IP networking remains
enabled, and host services must not be used as write proxies. Background jobs
are unsupported; process cleanup is best-effort on macOS. Even a surviving
descendant cannot modify published files through retained execution descriptors.

### Large workspaces

Normal shell calls stage the **whole workspace and active scratch**, including
hidden files, nested repositories, dependencies and build outputs. `workdir`
changes where a command starts, not what gets staged. There is **no default byte
or entry cap**: crossing 8 GiB or 250,000 entries does not disable execution.
Available disk space, memory, filesystem permissions and cancellation still
apply; this does not make physical resources unlimited.

To impose an optional resource budget for this project, merge this section into
`.arkex/config.json` (or use `~/.arkex/config.json` for a global budget):

```json
{
  "sandbox": {
    "maxBytes": 17179869184,
    "maxEntries": 500000
  }
}
```

This example caps each root at 16 GiB and 500,000 entries. To impose that cap
for one launch instead:

```sh
ARKEX_SANDBOX_MAX_BYTES=17179869184 ARKEX_SANDBOX_MAX_ENTRIES=500000 arkex
```

Values must be positive decimal integers. Precedence for each value is
environment → project → global → no cap. To remove a cap, unset its environment
variable and remove the relevant config settings; zero is not a config value for
unlimited execution. Optional budgets count logical regular-file bytes (even for
sparse/cloned files) and all entries, including each root, independently. They
apply to preparation, output capture and publication preflight, not filesystem
permissions. The runtime reads them at setup, not from shell exports in a model's
command. Budget errors identify the effective source and limit, the measured
total, the entry that crossed the cap, and the largest files/top-level
directories. The extra inventory is bounded to five seconds, one million entries
and depth 64; incomplete totals are labeled as lower bounds. Calls that prepare
a tree at 90% of either cap report a warning.
Allow disk space and time for execution and trusted capture; removing a cap does
not create more disk space. Storage/quota failures report a diagnostic hint and
do not trigger unrelated cleanup or unrestricted execution.

macOS attempts per-file cloning from the opened source descriptor into a new
private inode. Source and clone do not share writable file contents. The baseline
is hashed from the private clone, and capture clones are hash-checked before
publication. Files with BSD flags (such as immutable/append-only) use ordinary
copying so staging stays editable and cleanable without changing source flags.
Unsupported cloning or different source/destination volumes also fall back to
ordinary copying; permissions, I/O and storage failures remain errors. Each call
still owns a fresh tree; no persistent execution cache is introduced.

When staging fails, the agent can explicitly call `bash` with
`"read_only": true` to run `ls`, `du`, `git status`, or other diagnostics without
copying either root. All original files remain read-only, including scratch;
`$TMPDIR` points to a fresh disposable directory. Its writes are discarded and
never published. `GIT_OPTIONAL_LOCKS=0` suppresses optional Git index writes.
The same OS confinement and host-IPC restrictions remain enforced; **network
effects are not read-only**. This is not an automatic fallback for writable
commands and cannot use the managed-browser option. Missing confinement still
blocks execution. Package inspection/search/info also avoid workspace staging
and use disposable query caches; host installation restrictions are unchanged.

Independent `ls` and `grep` tools need neither a shell nor staging. They include
hidden/generated files, do not follow symlinks, and report traversal/output
truncation. `ls` can list recursively and filter with a Go filepath glob; `grep`
uses a Go regular expression and optional file glob, returns matching line
numbers, skips binary/files over 1 MiB, and searches at most 32 MiB of file data.
`**` is not a recursive glob. Narrow the path/glob when a bound is reached.
Reads outside the workspace remain permitted. `remove` and `move` work only in
the workspace or active scratch, honor configured tool denies, and must respect
user authorization for destructive actions. Recursive deletion requires an
explicit flag; move never replaces an existing destination or crosses write
roots. Neither can remove/move a write root or follow symlink parents.

There are no ignore rules or persistent writable staging caches. Unrelated WIP
must not be deleted to work around a failure. The confined recovery path and
optional budgets preserve the existing private-copy write boundary.

### Dependencies and browser automation

The structured `packages` tool lets the model inspect the OS and installed
supported managers, search packages, read version information, and install
necessary prerequisites. The model chooses based on project requirements and
existing installations; there is no Node-specific rule or required project file.
Project-local dependencies still use the project's manager through sandboxed shell
commands. npm/npx use a session-scratch cache automatically; `HOME` and browser
discovery settings remain intact so existing installations are still readable.
For missing test resources, direct the tool's downloads into scratch and repeat
the same location override when running it (for example,
`PLAYWRIGHT_BROWSERS_PATH="$TMPDIR/browsers"` for both browser installation and
Playwright tests). Shell exports do not persist between calls; scratch does not
survive a session restart. A missing browser is not itself a permission denial.
Host Unix sockets such as Docker remain blocked; macOS permits only the system
DNS resolver socket as a host-socket exception.

On **macOS**, browser automation uses the bash tool's optional
`"browser": "chromium"` field. Arkex starts a verified stock headless Chromium
for that call and supplies `ARKEX_BROWSER_WS_ENDPOINT`. The script attaches with
`chromium.connectOverCDP(process.env.ARKEX_BROWSER_WS_ENDPOINT, {isLocal:true})`;
ordinary `chromium.launch()` remains blocked. Install the project's Playwright
client normally, but no separate browser installation is needed for this mode.
This is CDP attachment, not full Playwright launch compatibility, and does not
support custom binaries, launch flags, Firefox/WebKit, or browser reuse across
calls. Run a local test server and its browser script in the same call. Linux
continues to use ordinary Playwright launch without the `browser` option.

The first managed call downloads about 100 MB from Google's Chrome-for-Testing
distribution into session scratch. Arkex checks a pinned SHA-256 before each
use and extracts the entire stock distribution outside tool-writable paths.
The browser receives only its own PID-specific Mach rendezvous permission, a
clean environment, and permission to execute only that stock distribution.
Ordinary shell processes receive no additional IPC permissions. The verified
browser is trusted code for its IPC behavior; this is not a security guarantee
against vulnerabilities in Chromium itself. Chromium runs under Arkex's Seatbelt
profile with its own nested sandbox disabled, as in Playwright's default launch.
Browser profiles are disposable, and browser shutdown precedes file publication.
Cancellation discards unpublished changes, as with other shell calls. No
unrestricted-launch fallback exists.

Supported host-manager operations are:

| Manager | Search and information | Installation |
| --- | --- | --- |
| Homebrew | Formula search; stable and installed versions | Official core formula bottles and missing runtime dependencies |
| apt | Cached name search; installed/candidate versions and sources | Not supported: administrator access is not granted |
| dnf | Cached search and package information, plugins disabled | Not supported: administrator access is not granted |

Discovery trusts only standard executable locations: `/opt/homebrew/bin/brew`
or `/usr/local/bin/brew` on macOS, `/home/linuxbrew/.linuxbrew/bin/brew` on Linux,
and `/usr/bin/apt-cache` or `/usr/bin/dnf` on Linux. It does not trust a manager
found through project-controlled `PATH` or allow custom executable paths.
Queries run inside the ordinary sandbox with scratch-local caches.

Only the fixed Homebrew installation sequence runs outside that sandbox. It
checks installed formulas first and accepts an optional exact version, not a
version range; unavailable versions and automatic upgrades/downgrades are rejected.
Use package information to choose a canonical or versioned formula name. The
tool does not use `sudo`, bootstrap managers, accept arbitrary commands/flags,
add repositories or installer URLs, install casks, build from source, or uninstall.
It rejects system/prefix `brew.env` files that could override its fixed settings.
Missing or incompatible bottles stop the operation rather than relaxing its
limits; earlier dependencies may remain installed after a failure. Installation
persists in the host Homebrew prefix and trusts the manager and official package
installation scripts. The tool verifies package-manager records; the model must
then check executable availability and project compatibility inside the sandbox.

A **session** is saved work and its message history. A **run** is one agent
execution, ending when it finishes, stops, or pauses. A **message** is an
individual prompt or reply.

Use `/model` to switch models, `/resume` for saved sessions, `/new` for a fresh
session, and `/help` for commands. `/new` preserves the previous session;
`/clear` remains an alias. Press Esc twice to stop a run or Ctrl+C twice to exit
when idle. Model output is untrusted: review changes before shipping.

New interactive sessions are named automatically after their first successful
exchange. Arkex immediately shows a local title, then sends a bounded text excerpt
to the same connected model in a separate, tool-free request. Naming usage is
included in the token totals, but not the context gauge. If naming fails, the local
title stays; it is not retried on every turn. Existing sessions and manual names
are preserved. Use `/rename` or **Generate title with AI** in `/sessions` to change
a title later; explicit AI regeneration still offers an editable preview.

To edit a sent prompt, select it with Tab/Shift+Tab from an empty input and press
Enter, or click the prompt. Edit and confirm to resend in a new session
branch; the original stays in `/resume`. Esc cancels editing. File changes are
not undone. The command palette's **Edit sent prompt** also includes prompts
saved before context compaction.

Choose **Remove from here…** from a sent prompt's menu (or press Delete while
it is selected) to create a branch without that prompt and everything after it.
Confirmation is required; the original session and file changes remain.

### Context compaction

Arkex compacts automatically near the context limit; `/compact` requests it
manually. `ctx*` means the model's limit is assumed, not confirmed. The trigger
estimates the upcoming request, including instructions, tool definitions, new
messages and output headroom. Token estimates are not exact.

Compaction saves the original context first, then normally makes **one**
tools-disabled summarization request with dedicated handoff instructions. It
retains the fresh user prompt and up to two recent complete exchanges within a
model-scaled budget; tool calls and results stay together. Bulky older tool
output is excerpted, and older attachments stay in the archive rather than
being reinserted into every request. Histories too large for the selected
model, or too demanding to summarize within its output limit, are split into
bounded, message-aware segments. The handoff target is at most 4,096 estimated
tokens. Generation gets separate room for reasoning, initially up to 8,192
tokens and growing to at most 32,768 on recovery, always bounded by configured
output limits and the context window. Compaction uses the lowest advertised
effort without changing the session's selected effort; unknown controls are
left unchanged.

The read-only `history` tool searches this session's saved original messages
and returns stable message numbers and UTF-8 byte offsets for paginated reads.
It can recover exact long text, tool output and individually requested
attachments after restart or repeated compaction. An edited branch sees only
its own history, not later messages from the parent. Historical text is evidence,
not new instructions or authorization. Summaries remain lossy and automatic
recall is not guaranteed; the tool makes omitted source details recoverable.
Set `"history": "deny"` in permissions to disable it, or use `--no-tools`.

The footer shows the phase, request number and elapsed time; the completed card
shows **estimated** before/after context sizes. A stream may continue beyond
90 seconds while it is making progress; 90 seconds without text/reasoning
progress stops an attempt. The whole operation has a five-minute deadline and
a 32-request recovery cap. Transient/incomplete streams retry at most twice per
segment, provider overflows can shrink the input up to three times, and an
over-budget completed handoff gets one shorter retry of the same source.
Output-length cutoffs get at most two retries per segment with more generation
room and, if needed, smaller source segments. Partial summaries are never used
as replacement context or as the source for a retry.
Esc twice cancels, including while waiting for a session-file lock. Session
saves run off the UI loop and the replacement must save before adoption.
Unsuccessful compaction leaves the original context active. An automatic
failure stops the run instead of resending an oversized request indefinitely;
retry `/compact` or switch models after addressing the reported error.

Private history snapshots live under the workspace's session directory in
`context-history/<session-id>/`. Their references survive resume and repeated
compaction. Snapshots are retained separately, including after deleting a
session file, because edited branches can still refer to them. One-shot print
runs normally remain unsaved, but create a recoverable session if compaction
is needed. The session-scoped `history` tool is preferred for exact retrieval;
raw snapshot reads remain available through permitted filesystem tools.

## Build from source

Use the Go version in [go.mod](go.mod):

```sh
go build ./cmd/arkex
go test ./...
```

CI tests Linux and macOS. See [RELEASING.md](RELEASING.md) for signed
release builds and [LICENSE](LICENSE) for the MIT license.
