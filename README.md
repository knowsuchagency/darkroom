# darkroom

An MCP server that makes and edits raster images with one of two engines:

- `agy`: Antigravity's native image tool (Google's image model).
- `codex`: the Codex CLI's built-in image tool (OpenAI's image model).

They differ in style and draw on different subscriptions. `generate_image`'s `engine` picks one
for a new session; without it the session gets `DARKROOM_ENGINE`. A session keeps its engine,
since a conversation lives in one CLI's history. Install and sign in to each CLI you want, as
the account running darkroom; only the default engine's CLI is required. Results come back with
a card (MCP Apps) that shows the images side by side.

For an edit, call `generate_image` with `reference_images` (image ids, HTTPS URLs or base64
data URIs) and describe what to change and what to preserve. Reuse `session_id` for a follow-up.

## Tools

| Tool | What it does |
|---|---|
| `generate_image` | Start a job. New session (`engine`: `agy` or `codex`), or `session_id` to iterate in an existing one. `count` for several takes. Shows the card. A finished job's result carries its first 4 images as 768 px thumbnails (`include_images: false` leaves them out). |
| `wait_for_job` | Wait for a job that outlasted `generate_image`'s wait. |
| `cancel_job` | Stop the job's CLI process and keep completed outputs. |
| `show_images` | Show a session, a job or chosen image ids in the card. |
| `get_image` | Return one image to the model, as a preview JPEG or the original. |
| `list_sessions`, `get_session` | What exists and which engine each uses; `include_screen` returns the engine's current step. |
| `close_session` | End the session; `delete_files` removes its Darkroom files, not the CLI's own history. |

Ids are readable: session `k7f2q9xa`, job `k7f2q9xa-2` (turn 2), image `k7f2q9xa-2-1`. An image id
written in a prompt is attached as a reference automatically.

## How a job runs

Each turn gets a brief in `sessions/<id>/turns/<nnn>/BRIEF.md` and one CLI process in the
session's folder:

| Engine | Process | Resumes with | Images come from |
|---|---|---|---|
| `agy` | `agy --print --output-format stream-json` | `--conversation <id>` | `~/.gemini/antigravity-cli/brain/<id>/` |
| `codex` | `codex exec --json` | `codex exec resume <thread>` | `$CODEX_HOME/generated_images/<thread>/` |

Darkroom reads the JSON event stream and saves the conversation or thread id in `session.json`.
Only the id from the CLI's own start event is trusted, never paths in the model's reply. Idle
sessions have no running process. Sessions written before there was an engine choice are `agy`
sessions.

Darkroom imports the raster files written to that directory during the turn, saves numbered
PNGs and builds JPEG previews. An exact `size` center-crops and scales
the result. Restarting the server interrupts active jobs; saved outputs remain available
and interrupted requests are not automatically resubmitted.

## HTTP

| Route | |
|---|---|
| `/mcp` | Streamable HTTP, stateless |
| `/s/<session>` | The gallery in a browser; `#<image id>` opens one image |
| `/files/<image id>` | The original; `?v=preview` the preview, `?download` as an attachment |
| `/api/sessions/<id>`, `/api/jobs/<id>?wait=N` | JSON behind the gallery page |
| `/healthz` | |

The card inside a chat client cannot load images by URL (its sandbox allows only `data:` images), so
it fetches previews through `get_image`. The gallery page uses `/files`.

## Listeners and auth

darkroom verifies, it never logs anyone in.

- `-listen` (default `127.0.0.1:8120`): trusts whoever connects, so it must be a loopback address.
  Requests whose `Host` is not a loopback name, and cross-site browser requests, are refused. In the
  deployed stack it exists only inside the container, for the health check.
- `-listen-access`: every request must carry a `Cf-Access-Jwt-Assertion` signed by the team for this
  application's AUD tag; anything else is 403. It will not start without `DARKROOM_ACCESS_TEAM` and
  `DARKROOM_ACCESS_AUD`. Because it verifies everything, it may listen on any address.

Whoever Access admits can prompt an agent. Restrict access to trusted callers. Run the
server in a dedicated container, separate from personal files and MCP integrations.

## Settings

| Variable | Default | |
|---|---|---|
| `DARKROOM_LISTEN` | `127.0.0.1:8120` | Local listener; empty turns it off |
| `DARKROOM_LISTEN_ACCESS` | | Access listener |
| `DARKROOM_ACCESS_TEAM`, `DARKROOM_ACCESS_AUD` | | Zero Trust team name, application AUD tag(s) |
| `DARKROOM_PUBLIC_URL` | | https origin of the Access hostname |
| `DARKROOM_DATA` | `~/.local/share/darkroom` | Sessions and images |
| `DARKROOM_ENGINE` | `agy` | Engine for a new session that names none: `agy` or `codex` |
| `DARKROOM_AGY` | `agy` | Antigravity executable |
| `DARKROOM_AGY_MODEL`, `DARKROOM_AGY_EFFORT` | | Optional model and effort overrides |
| `DARKROOM_CODEX` | `codex` | Codex executable |
| `CODEX_HOME` | `~/.codex` | Codex's home, where its threads and generated images live |
| `DARKROOM_CODEX_SANDBOX` | `read-only` | `none` runs Codex with no sandbox of its own, for inside a container |
| `DARKROOM_CODEX_MODEL`, `DARKROOM_CODEX_EFFORT` | | Model and reasoning effort passed to Codex |
| `DARKROOM_MAX_LIVE` | `4` | Concurrent jobs, both engines together |
| `DARKROOM_JOB_TIMEOUT` | `20m` | Time limit for one turn |
| `DARKROOM_EGRESS_CONFINED` | | `1` when the network already limits this process to public hosts (an isb egress list) |
| `DARKROOM_DEV_HOST` | | `1` adds `/dev/host`, a minimal MCP Apps host for viewing the card |

## Deployment

darkroom runs as the isb stack `darkroom` in the org `default`, one container built from the
`Dockerfile`: darkroom, the pinned Antigravity CLI and the pinned Codex package, initialized by
`deploy/entrypoint.sh`. `deploy/stack.yaml` is the stack and `alchemy.run.ts` deploys it with
[Alchemy](https://alchemy.run) through isb's provider.

| What | Where |
|---|---|
| Sessions and images | volume `data`, at `/home/dev/.local/share/darkroom` |
| Antigravity conversations, artifacts and credentials | volume `agy`, at `/home/dev/.gemini/antigravity-cli` |
| Antigravity login | isb secret `darkroom-agy-login` at `/run/secrets/darkroom-agy-login` |
| Codex threads and generated images | volume `codex`, at `/home/dev/.codex` |
| Codex login | the host's `~/.codex/auth.json`, bind-mounted read-write as that one file |
| Network | `egress: ["*:443"]`: the public web on 443 only |
| Access listener | container `:8121`, published on the host's `127.0.0.1:8121` for the tunnel |

Set `AGY_AUTH` to the host's `~/.gemini/antigravity-cli/antigravity-oauth-token-unified`
(or `antigravity-oauth-token` for a fresh login). The first deploy creates the isb secret
from this file. No host directory is mounted. After signing in again, rotate the secret
with `isb --org default secret set darkroom-agy-login "$AGY_AUTH"` after sourcing
`deploy.env`.

Codex rewrites `auth.json` in place when it refreshes its token, so the host and the container
share the one file (`CODEX_AUTH`); a copy would go stale, and its next refresh would log the other
side out. Its directory must be one of the org's bind roots (`isb org create default --bind-root
~/.codex`) and of the daemon's (`ISB_SERVE_BIND_ROOTS` in `~/.config/isb/serve.env`). Codex runs
with `DARKROOM_CODEX_SANDBOX=none`, since the container is its sandbox. `ENGINE` in `deploy.env`
sets the default engine.

```sh
isb up -d            # the dev sandbox in isb.yaml: Go, bun and Alchemy run in it
make setup           # the pinned Go and bun, and the dependencies, in the sandbox
make check           # go vet and go test
make test            # go test
make build           # bin/darkroom
make image           # build the image in isb
make plan            # what a deploy would change
make deploy          # build the image in isb, then alchemy deploy
make logs
```

`make deploy` builds `registry:darkroom:<VERSION>` and deploys it by digest, so an unchanged
image restarts nothing. Settings are in `deploy.env`. Alchemy's state is `.alchemy/` in this
checkout. Undo a deploy with `isb --org default stack rollback darkroom`.

A claude.ai cloud session runs `make setup` as it starts, and `check`, `test` and `build` run there
directly. The image, plan, deploy and logs targets need isb and 1Password, so they do not work there.

The deploy talks to isb at its public hostname, which is behind Cloudflare Access, so it carries two
credentials. `scripts/alchemy.sh` reads both from 1Password for that one command:

| 1Password key | What it is |
|---|---|
| `ISB_TOKEN_DARKROOM` | An isb API token for the org, scoped to the stack, project, environment and secret tools. It decides what the deploy may do. |
| `DARKROOM_CF_ACCESS_CLIENT_ID`, `DARKROOM_CF_ACCESS_CLIENT_SECRET` | An Access service token that isb's Access application admits. It only gets the request to isb. |

The Cloudflare side is an Access application for the hostname (its AUD tag is `ACCESS_AUD`) and a
tunnel ingress rule sending the hostname to `http://127.0.0.1:8121`.

To look at the card without a chat client, run the binary with `DARKROOM_DEV_HOST=1` and open
`/dev/host?tool=show_images&args={}&theme=dark&log=1` on the local listener.
