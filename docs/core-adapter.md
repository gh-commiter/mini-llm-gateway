# The core adapter: what a gateway must do itself

Machine publication uses context kind `machine`, with `encrypted` set only from the actual Noise session and `agentPeer` set for gateway agents and run-port callers. Both adapters dispatch any Authorization containing the machine scheme after health and before admin, settings or member routes. They forward all Authorization values and the presence of API-key/cookie credentials so core can refuse combinations. No caller-supplied context headers are trusted. Core validates the machine secret on each operation; the context itself grants no authority. The Mac adapter first checks `GET /internal/machine-capability` through the authenticated helper channel and requires `{"machine":1}`; absent or incompatible helpers fail closed. Machine publication uses begin/chunk/commit only, as documented in [Project graphs](graph.md).

The Mac and Go owner commands both forward `gw project machine-token <project> issue|list|revoke [id]|reset` through the existing admin API. Reset requires terminal confirmation or `--yes` on both clients. Issuance prints only the one-time credential; list and revoke print the core's JSON response unchanged. Shared command and machine-scope fixtures cover both implementations.


Everything that turns "a request and who is asking" into "status, headers, body" for projects, notes, usage and the
core's admin routes is in the Go package `client/coreapi`. `minigw serve` calls it in-process; the Mac helper
(`minigw-core`) hosts the same package behind a socket, and the Mac app forwards requests to it with a trusted context. A gateway
(the **adapter**) does only what is listed under "Stays in the adapter"; everything else goes through `coreapi`.

KB and graph browser pages are rendered only in `client/coreapi`. Both member adapters forward an explicit header allowlist: `Idempotency-Key`, `X-Minigw-Page-Nonce`, `X-Minigw-Page-Token`, `X-Minigw-Page-Lang` and `X-Minigw-Page-Graph`. Other headers, including the relay's page event, are not forwarded to the helper. Device and approval context still comes from the authenticated tunnel. The shared renderer calls the same member JSON routes, refuses archived projects, and budgets the entire encoded response against `coreapi.MaxFrame` (4 MiB).

## Entry point

```go
func (a *API) Handle(ctx context.Context, c Context, r Request) Response
```

| Type | Fields (JSON) |
|---|---|
| `Context` | `kind` (`member`, `admin`, `run`, `internal`), `device`, `approved`, `agentPeer`, `run` (a `RunCap`) |
| `Request` | `method`, `path`, `query`, `header` (`Idempotency-Key` and the page headers below), `body`, `bodyTooLarge`, `bodyUnreadable` |
| `Response` | `status`, `header`, `body` (JSON or an HTML page; empty for 204). Admin: `status` 0 = not a core route, the adapter goes on |
| `RunCap` | `runId`, `userId`, `deviceId`, `projectId`, `epoch` |

What the adapter vouches for in the `Context`:

- **member**: `device` is the device key proven in this tunnel (empty = none); `approved` = that device is in the approved list **now**
  (not the model routes' loopback or "allow any device" exceptions); `agentPeer` = the caller is a process of one of the gateway's agents.
  Routes: `GET /minigw/v1/projects[?archived=1]`, `GET /minigw/v1/projects/{id-or-slug}`, `POST …/{id-or-slug}/link-check`,
  `POST …/projects/by-remote`, `…/projects/{id}/remotes` (GET, POST), `GET …/projects/{id}/kb/faq`,
  `…/projects/{id}/notes[/{note}]` (GET, POST, PUT, DELETE), `GET /minigw/v1/usage?project=&days=`. Shapes: docs/admin-api.md. All of them
  already match the `/minigw/v1/projects` prefix: no allow-list entry is needed.
- **admin**: the owner has been authenticated (loopback, Host, `MGW-Admin` proof, agent peers refused). `path` is the escaped path **below**
  the admin prefix. Core routes: users, bindings, projects (also `projects/{id}/remotes`), members, grants, audit, `core/backup`, `usage/events`.
  `coreapi.IsAdminPath(method, path)` says whether a path is the core's.
- **run**: the run port's token and peer checks passed; `run` is the capability, `approved` the device's approval now. Routes:
  `GET /minigw/v1/notes[?class=&after=&limit=]` and `GET /minigw/v1/notes/{id}`; nothing else.
- **internal**: a call of the gateway itself, `POST /internal/<name>` with a JSON body (below).

Inside `coreapi` (not the adapter's business): the principal (binding, active user), authorization order (visible, allowed, archived,
revision, rate limit, size), 404 before validation, the `no_project_access` body (fixed, except that the two device
conditions name the missing one), `Retry-After`, the error envelope
`{"error":{"type","message"}}`, body limits (`coreapi.MaxBody` = 512 KiB; the adapter reads at most that and sets `bodyTooLarge`),
idempotency, rate limits, usage reports and gap visibility, the usage recorder (queue, spool file, replay, retention).

## Project session history

Member `GET /minigw/v1/projects/{id}/sessions` accepts `days`, `model`, `device`, `limit` and `after`.
Owner `GET /usage/sessions` (below the admin prefix) takes the same filters and requires `project` (ID or slug).
It is dispatched separately from `/usage/events`. Only `KindAdmin` authorizes the owner route; neither a query flag
nor a user's owner marker does. The member query checks the principal and role again inside its read transaction;
readers and developers see their own recorded user ID, project admins see all project rows. Parent edges are joined
only within the same recorded project, user and device. Run capabilities do not authorize either route.

The response is `{"sessions":[...],"next":"opaque cursor"}`; `next` is absent on the last page. Rows are metadata only:
root ID, frozen project/user/device IDs, current user name, sorted model IDs, UTC start/end, wall duration, request
count, nullable per-metric totals with unknown counts, exact USD cost and reported/estimated subtotals, unknown-cost
count, outcome and incomplete flag. See [usage.md](usage.md#project-session-history) for selection and retention rules.

After a successful core query, each gateway enriches only the returned device IDs from its existing registry.
Names are current labels, with the ID as fallback for removed or unnamed devices. Do not provide members a device
directory or use current bindings to reattribute history. The Go adapter enriches in `sessionNames`; Swift does the
same after helper forwarding. Neither adapter reads conversation state to construct these rows.

## Internal calls

All answers are 200 with the JSON shown, unless noted. Errors use the member envelope.

| Call | Request | Answer |
|---|---|---|
| `epoch` | `{}` | `{"epoch":N}` |
| `admit` | `{"device","approved","project":"<header value or empty>"}` | `{"ok":true,"user","project","runId","epoch"}` or `{"ok":false,"status":403\|429\|503,"type","message","retryAfter"}`. Empty `project`: `{"ok":true}`. A refused agent request must **never** run without the project; the adapter shows the refusal in its own error shape |
| `scope` | `{"site":"agent"\|"cli","fields":[…],"project":{"user","project","epoch"}?}` | `{"key"}`: the conversation key. No project: the fields joined by `\|` (the 0.5.26 key). With a project: its own namespace (`\x00project\x00` + JSON array) |
| `agent-home` | `{"kind","user","project","epoch"}` | `{"dirName","relative":"proj/<u>-<p>-e<e>/<kind>","prefix":"<u>-<p>-e","epoch","maxHomes":20}`: the home of an agent run with a project; homes with `prefix` and a lower epoch are dead |
| `device-revoked` | `{"device"}` | `{"ok":true}`; raises the epoch (500 if it cannot) |
| `reconcile` | `{"devices":[…]}` | `{"done":[…]}`: epoch raised for each, in order; the first failure stops the list |
| `ensure-owner` | `{"name":"<OS account>"}` | `{"ok":true}`: creates the owner user once, when there is no user |
| `bound-user` | `{"device"}` | `{"user":N}`: attribution only, from an in-memory snapshot (the last binding seen when the core is down) |
| `event-lost` | `{"count","from","to"}` | `202 {"queued":true}`: events the adapter could not deliver (its own queue overflowed while the helper was down); shown as a gap like those the recorder drops itself. Count under 1 is refused (400) |
| `event-labels` | `{"id","phase","activity","phaseScore","activityScore","revision"?}` | `{"updated":N}`: the labels a model chose for the root event `id` (and its children where their own label is empty). Stored only for an empty label of a phase in plan\|do\|check\|act or an activity of the owner's list; never over a label that has a source (an explicit label always wins); never on an event of the gateway's own (source `internal`). Scores are per mille (1-1000, 667 or 1000). `404` when the event is not a root or does not exist yet (the adapter may retry); `400` for extra fields `revision` (optional, the settings revision the worker decided under) makes a result of older settings store nothing (`updated` 0). |
| `label-agreement` | `{"kind":"phase\|activity","bucket":"667\|1000\|unknown","agree":bool,"revision"?}` | `{"ok":true}`: one shadow comparison, counters only (400 for another value; a `revision` of older settings counts nothing) |
| `label-settings` | `{}` | the settings flat (`enabled`, `backend`, `threshold`, `maxPerHour` and `shadowRate` as strings, `shadow`, `activities`, `lastError`): what the label worker reads |
| `label-error` | `{"message"}` | `{"ok":true}`: why the worker idles (an error class, never prompt text; cut to 200 characters; "" clears it) |
| `label-decision` | `{"id","provider":"apple-fm","model","start","end","tokensIn","tokensOut","failed"}` | `{"ok":true}`: the Mac worker's own usage event of one decision: no user, device `gateway`, `ops`/`usage-labels`, all sources `internal`, never any text (400 for another provider, an unsafe model or id) |
| `event-begin`, `event-finish` | `{"event":{"id","parentId","start","end","userId","projectId","deviceId","provider","model","outcome","tokensIn","tokensOut","tokenSource"}}` | `202 {"queued":true}`; never blocks. `tokensIn/out` -1 = unknown; `outcome` `ok\|error\|cancelled`; `tokenSource` `reported\|estimated\|unknown` |

`coreapi.API.Call(ctx, name, in, out)` makes these calls in-process through the same path.

## Wire form (helper socket)

Length-prefixed JSON frames, in order, one request at a time per connection: a 4-byte big-endian length, then the JSON.
Request frame `{"v":1,"id":N,"context":Context,"request":Request}`, response frame `{"v":1,"id":N,"response":Response,"error":""}`.
`v` is `coreapi.ProtocolVersion`; a frame over `coreapi.MaxFrame` (4 MiB) is refused before its payload is read; the answer
carries the id of its request. Go: `coreapi.WriteRequest/ReadRequest/WriteResponse/ReadResponse`, `API.Serve(ctx, conn)`,
`NewClient(conn).Do(ctx, context, request)`. A body travels base64-encoded inside the JSON.

### Callouts (0.7.21, the upstream gateway)

The helper has no network and no credential store. While it handles ONE request it may send the app a **callout** frame on the same
connection and wait for the answer (client/coreapi/callout.go): `{"v":1,"id":N,"callout":{op,upstream,address,token,method,path,header,body}}`
and back `{"v":1,"id":N,"callout_result":{status,body,retryAfter,error,device,where}}`, `id` being the request being handled. The ops are
`connect` (store the upstream's token line and make this gateway's device key for it; the token is sent once and not kept by the helper),
`info` (the public device ID), `forget` and `do` (one request to the upstream as that device). The app says `"callouts":true` in its hello
when it can answer them (`CoreHelper.callouts`); for any other peer the upstream routes answer 501, and a protocol version bump is not
needed. The app runs the handler on its helper queue (a plain thread), never on the cooperative pool. A request has 30 seconds, so a push
runs with a budget of 10 seconds and ends with `more` (and the wait the upstream asked for, and `next`, the last note done); the CLI
asks again. A `do` callout carries the remaining budget (`budgetMs`): the app's request has a hard TOTAL deadline of at most that long (not
an idle timeout), and the helper waits a little longer for the answer. A `callout_result` that arrives after the helper stopped waiting is
recognised by its kind and dropped, never read as a request. The callouts of one request are numbered (`seq`) and an answer carries the
number back: a late answer of an earlier callout is dropped, one from the future ends the connection, and a callout read that fails or
hits its deadline (perhaps inside a frame) closes the connection (the lane): the app finds it closed and starts the helper again. The app
admits only the requests a push makes (method and path patterns, `client/testdata/upstream-requests.json`, asserted by Go and Swift).

**The lane.** A callout waits for the network and the Keychain, and a connection serves one request at a time. So the upstream routes
(`/upstreams...`, `/upstream-push`, `/upstream-auto`, `/upstream-reconcile`, `/upstream-resolve`) have a connection of their own: the app starts the helper with `-lane` and a second socketpair on fd
5, handshakes both with the same secret, says `callouts` only on the second, and sends the upstream routes there (their own queue,
`CoreHelper.laneIO`). A slow upstream can then never hold up a member read, a KB read or a device revocation on the first connection. The
host of a connection is passed to the API with the request (`coreapi.WithUpstream`), so an upstream route that arrives on the first
connection answers 501 and never uses the lane's host. Chosen over letting the helper serve several requests on one connection because
the one-at-a-time invariant of the first connection stays whole. **A lane failure takes down only the lane**: the app closes it, the
upstream routes answer 503 (`upstream_unavailable`, with the reason) and the helper is NOT restarted while its first connection is
healthy; a new helper start makes a new lane (a running helper cannot be given a second connection afterwards). The Keychain reads behind
the callouts are non-interactive (`kSecUseAuthenticationUISkip`): a locked login keychain gives "the upstream's credentials cannot be read:
unlock the login keychain" at once instead of a prompt that outlasts the helper's wait.

## Stays in the adapter (the Mac app's list)

1. **Tunnel and device proof**: the Noise tunnel, the Ed25519 device proof, so that `device` is trustworthy.
2. **The approved-device list** and its changes; on removal call `device-revoked` before answering the admin call, and keep a
   durable pending-revocation mark next to the device list when the core cannot be reached; at the next core open call
   `reconcile` with the pending list **before** project routes are enabled, then clear the marks that are `done`.
3. **Admin authentication** (loopback, Host, the proof bound to the tunnel, agents refused) and all admin routes that are not the core's
   (devices, providers, settings, status, quota, 0.5.x counters).
4. **The gateway token** for member routes, the exclusion of requests that come through a run port, and the detection of agent peers
   (`agentPeer`).
5. **Reading the body** with a limit of `coreapi.MaxBody` and a deadline, then building the `Request`; writing the `Response` (headers, status, body).
6. **Agent runs**: launch and sandbox; the run port (listener, token, process-tree check, GET-only paths) and the run's lifetime; the
   run's `RunCap` comes from `admit`; a nested run inherits the root's. Notes are reachable only where the sandbox allows the run port.
7. **Project admission of an agent request**: read the client's project header (set by minigw's own proxy), call `admit`, refuse in
   the gateway's own error shape, put the result into the run. Conversation keys through `scope`, agent homes through
   `agent-home` (the registries and the folders themselves are the adapter's).
8. **Usage events**: decide when a model request is *dispatched* (never for a local refusal), freeze user (`bound-user`),
   device, project and parent at admission, and send `event-begin` and `event-finish`. Token counting and streams are the adapter's.
   Freeze `upstreamModel` at provider dispatch, leaving the requested `model` intact. Finish may include nullable
   `costUsdNanos` (nonnegative integer nanodollars) and `costSource` (`reported`, `estimated`, `unknown`); absent cost
   stays unknown. This slice emits only reported provider cost, never subscription CLI nominal cost or estimates.
   Both adapters scan bounded JSON/SSE usage objects, preserve zero counters, and keep cumulative maxima without
   counting repeated terminal counters twice. SSE accepts LF, CRLF and CR line endings. Cost rounds once to the
   nearest nanodollar, with halves rounded up; numeric spellings over 128 bytes or exponents outside ±400 are unsupported.
   Input tokens retain the upstream `input_tokens` meaning; separate cache-read/write counters are not added in this slice.
   Text and tool payloads are skipped. Usage objects over 64 KiB or
   nesting beyond 128 levels are unsupported and leave missing metrics unknown. Partial objects supply no metrics;
   earlier complete usage objects in a partial stream remain available. A malformed SSE event does not prevent
   collecting usage from later events. Legacy `/usage` counting is unchanged.
   The Go helper uses the same event shape for begin, finish and durable spool replay; first finish wins.
9. **Quota** probes and their settings (they run CLIs and provider HTTP).
10. **Opening the store** (`core.Open` with the private-folder and backup-file protection of the platform) and closing it; the
    OS account name for `ensure-owner`.
11. **Keeping agents out of the core data folder** (#106): every agent launch denies the folder by its real path (read and
    write, all files in it) or the agent kind does not run; allowed folders around it are refused; where an agent cannot be
    denied (no sandbox) the store opens only with the owner's `acceptAgentsCanReadNotes`, and the check is repeated at each
    launch. See gateway.md, "The core data folder is closed to every agent".

## The Mac column: which duties are done

The Mac app is the adapter of the helper `minigw-core` (`client/cmd/minigw-core`; Swift: `Sources/RouterCore/CoreHelper.swift`,
`CoreForward.swift`). The helper is started with fd 3 = a socketpair end and fd 4 = a pipe with a 32-byte per-start
secret (both fixed); it checks that the peer of fd 3 is its parent (`LOCAL_PEERPID`, `LOCAL_PEERCRED`, parent pid
captured at start), then a mutual HMAC handshake proves the secret both ways and negotiates the protocol version
(`hello`, `hello_ok`, `auth`, `ready`; frames of at most 1 KiB), then `coreapi` frames follow. It has no listener, logs
reasons only (never bodies), answers a request within 30 s or with the `core_unavailable` 503, and exits on EOF (0),
when its parent changes (3), or when the peer is refused (1). A store that cannot be opened is not an exit: every
request is answered with the 503. `testdata/unavailable.json` and `testdata/no_project_access.json` (the two bodies the
app may answer itself), `testdata/paths.json` (`IsMemberPath`, `IsAdminPath`) and `testdata/access_errors.json` (the
two named device refusals) are asserted by the Go and the Swift tests.

| # | Duty | Mac, 0.6.0 task "core helper" |
|---|---|---|
| 1 | Tunnel and device proof | existing Noise code; `device` of a member request is the one proven in this tunnel |
| 2 | Approved list, revocation | done: `AppState.apply` marks every removal in the same save (`RouterConfig.pendingRevocations`), the admin route calls `device-revoked` before it answers (`CoreHelper.revoke`), the next ready sends `reconcile` before project routes are served |
| 3 | Admin authentication, non-core admin routes | unchanged; core routes (`IsAdminPath`) are forwarded after it |
| 4 | Token for member routes, run port exclusion, `agentPeer` | done (`Router.memberHTTP`; a request that comes through a run port never reaches it: `AgentRun.current`) |
| 5 | Body reading and the `Request` | done (`MaxBody`, `bodyTooLarge`; `bodyUnreadable` never occurs because the body is complete when routing starts) |
| 6 | Agent runs, run port, `RunCap` | done: `AgentRun` (`Sources/RouterCore/AgentRun.swift`) opens the port when the agent may ask other models **or** the run has a project; the `run` kind (`Router.runNotes`, `ProjectRun.swift`) serves `GET /minigw/v1/notes[/{id}]` only, forwarded with the run's `RunCap` and `approved` = the device on the approved list now; every other method or path is the 404 of the run port, the models' routes only with "May ask other models"; the capability ends with the run (`stop()`: port closed, token file removed); token and process-tree checks unchanged. A nested run inherits the root's capability; the project header is dropped from a nested call |
| 7 | Project admission of an agent request, `scope`, `agent-home` | done: `Router.admitProject` reads `x-minigw-project` (set by minigw's own proxy; refused with the fixed 403 `no_project_access` or 503 `core_unavailable` in the Anthropic error shape, never run without the project), in `Router.syncRun` for all four agent kinds after `count_tokens`; `conversationScope` (`scope`) for Claude CLI, Codex, Grok and Copilot; `projectHome` (`agent-home`): `<Scratch>/state/<device hash>/proj/<user>-<project>-e<epoch>/<kind>` for Codex (`CODEX_HOME`, login and settings as links), Grok (`GROK_HOME` with its `minigw-core` profile) and Copilot (its session store); Claude CLI keeps its home and is keyed by the scope only (as Go). The folder `<Scratch>/state` is in every agent's deny list |
| 8 | Usage events | done: `RequestState` (task-local) holds the admission context (`bound-user`, parent id of a nested call); `Router.dispatched` sends `event-begin` where the work really starts (provider request, agent process, Foundry, Apple FM, Siri), `endEvent` sends `event-finish` (outcome, tokens, token source `reported`/`estimated`); a local refusal never dispatches. `UsageSender` queues off the request path (4096, oldest dropped, `event-lost` when the helper is back); the helper now starts the usage recorder (bounded spool in the core folder, replay by event id) when its store is open |
| 9 | Quota | not part of the core |
| 10 | Opening the store | done in the helper (`core.Open`, folder 0700 made by the app); `ensure-owner` at the first ready |
| 11 | Agents out of the data folder | done: Codex always in its permission profile with the folder denied, the folder in the hidden list of Claude CLI, `minigw run` and Copilot, Grok is not supported on the Mac gateway (it was cut from the Mac in the 0.7.x line: its kernel profile could not keep it out of the folder and let it read its own); allowed folders around the folder refused (`RouterConfig.overlapsCoreFolder`), hard-link aliases refused at open and at every run (`RouterConfig.coreLinkProblem` in `syncRun`), backups only in `<core>/backups` |

Known differences from `minigw serve`:

- While the helper is down an agent peer gets the 503 (the helper is what would answer 403 first); the gateway has the store in-process and answers 403.
- A request with a project header while the helper is down is refused with the 503 (never run without the project); models without a project keep working.
- Usage events of requests made while the helper is down wait in the app's memory (at most 4096; an overflow becomes a gap) and are sent when it is back; an app that quits meanwhile loses them without a gap. In Go the recorder is in the gateway process and spools them to disk.
- `approved` of a run is read from the settings the Router was built with; a settings change restarts the Router, and a removed device ends its runs through the epoch bump (`device-revoked`, before the admin call answers), not through this flag.

## What resisted the split

- Tests that pause a request after admission (the revocation barrier) use `Options.AfterAdmission`, a Go hook; the helper has none.
- The member envelope and the Anthropic-shaped refusal of an agent request differ; `admit` therefore returns the refusal as data.

## Known limits

- The Mac helper serves one request at a time (one serial queue, 35 s timeout per call), so a slow admin call (backup, restore, audit) delays the `admit` of every project run (and every other helper call) queued behind it, for up to that timeout. No change is planned for 0.6.0.

Page adapters forward `X-Minigw-Page-Graph` alongside nonce, token and language. The relay sends `1` on every page request; the shared renderer exposes graph forms and links only with that value. Without it, pages show `graph views need minigw 0.12.3 or newer`.
