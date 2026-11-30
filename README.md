# darkroom

An MCP server that makes and edits raster images with the Codex CLI. Each session is an interactive
Codex conversation running in its own [herdr-core](https://herdr.dev/core/) terminal. darkroom starts
Codex in a terminal, sends each request as a written brief, waits for the turn to end, collects the
images, and parks or resumes the terminal as needed. Nobody watches these terminals; `hc attach` is
there for debugging. Results come back with a card (MCP Apps) that shows the images side by side.

## Tools

| Tool | What it does |
|---|---|
| `generate_image` | Start a job. New session, or `session_id` to iterate in an existing one. `count` for several takes. Shows the card. A finished job's result carries its first 4 images as 768 px thumbnails (`include_images: false` leaves them out). |
| `wait_for_job` | Wait for a job that outlasted `generate_image`'s wait. |
| `cancel_job` | Interrupt a running job (sends Esc to Codex). |
| `show_images` | Show a session, a job or chosen image ids in the card. |
| `get_image` | Return one image to the model, as a preview JPEG or the original. |
| `list_sessions`, `get_session` | What exists; `include_screen` returns the Codex terminal's last lines. |
| `close_session` | Close the terminal and end the session; `delete_files` removes its images. |

Ids are readable: session `k7f2q9xa`, job `k7f2q9xa-2` (turn 2), image `k7f2q9xa-2-1`. An image id
written in a prompt is attached as a reference automatically.

## How a job runs

1. The request is written to `sessions/<id>/turns/<nnn>/BRIEF.md`: the prompt, the exact output
   paths, reference images by path, and the rules (image tool only, no code or SVG).
2. If the session has no live terminal, darkroom starts Codex in a new one (`hc run --bg`, named
   `dr-<session>`, labelled `darkroom=<session>`, in the session's folder), resuming the session's
   Codex conversation by id when it has one. Codex runs with `--no-daemon` so its commands stay in
   that terminal. The directory is trusted with a `-c projects."<dir>".trust_level` override, so Codex
   never opens on its trust screen.
3. One line is typed into Codex: read the brief and do what it says. Only that line reaches the
   terminal; the caller's text stays in the file.
4. `hc send --wait` returns when the turn ends. Codex reports its own status to herdr-core (OSC
   7501), so nothing is installed into Codex for this. darkroom finds the conversation's id in
   Codex's session logs (the newest whose working directory is the session's folder), lists the
   turn's folder (falling back to `~/.codex/generated_images/<conversation>/`), makes a 1536 px
   preview of each image, and reads Codex's closing message from that log.

State is `session.json` in each session folder, so a restart loses nothing: a job that was running
is followed to its end, since Codex kept working in its terminal.

Sessions idle for `DARKROOM_IDLE_TTL` are parked (terminal closed). At most `DARKROOM_MAX_LIVE` terminals are
open; opening one more parks the idle session used longest ago. A parked session resumes on its next
turn. darkroom only ever closes a terminal labelled with that session and sitting in its directory.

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

Whoever Access admits can prompt a Codex agent. That agent runs inside the stack's container: it sees
the session folders, Codex's home and the one mounted login file, and nothing else of the host.

## Settings

| Variable | Default | |
|---|---|---|
| `DARKROOM_LISTEN` | `127.0.0.1:8120` | Local listener; empty turns it off |
| `DARKROOM_LISTEN_ACCESS` | | Access listener |
| `DARKROOM_ACCESS_TEAM`, `DARKROOM_ACCESS_AUD` | | Zero Trust team name, application AUD tag(s) |
| `DARKROOM_PUBLIC_URL` | | https origin of the Access hostname |
| `DARKROOM_DATA` | `~/.local/share/darkroom` | Sessions and images |
| `DARKROOM_HC` | `hc` | The herdr-core CLI |
| `DARKROOM_MAX_LIVE` | `4` | Codex terminals open at once |
| `DARKROOM_IDLE_TTL` | `2h` | Idle time before a session is parked |
| `DARKROOM_JOB_TIMEOUT` | `20m` | A job still running after this is interrupted |
| `DARKROOM_CODEX_SANDBOX` | `workspace-write` | `none` runs Codex with no sandbox of its own, for inside a container |
| `DARKROOM_CODEX_MODEL`, `DARKROOM_CODEX_EFFORT` | | Model and reasoning effort passed to Codex |
| `DARKROOM_EGRESS_CONFINED` | | `1` when the network already limits this process to public hosts (an isb egress list) |
| `DARKROOM_DEV_HOST` | | `1` adds `/dev/host`, a minimal MCP Apps host for viewing the card |

## Deployment

darkroom runs as the isb stack `darkroom` in the org `default`, one container built from the
`Dockerfile`: darkroom, herdr-core (`hc serve`) and the Codex package, started together by
`deploy/entrypoint.sh`. `deploy/stack.yaml` is the stack and `alchemy.run.ts` deploys it with
[Alchemy](https://alchemy.run) through isb's provider.

| What | Where |
|---|---|
| Sessions and images | volume `data`, at `/home/dev/.local/share/darkroom` |
| Codex's home (its conversations, which parked sessions resume) | volume `codex`, at `/home/dev/.codex` |
| The host's Codex login | `~/.codex/auth.json`, bind-mounted read-write as that one file |
| Network | `egress: ["*:443"]`: the public web on 443 only |
| Access listener | container `:8121`, published on the host's `127.0.0.1:8121` for the tunnel |

Codex rewrites `auth.json` in place when it refreshes its token, so the host and the container
always hold the same login. A copy would go stale, and its next refresh would log the other side
out. Mounting it takes two settings on the host, both naming the file's directory:

- the org's bind roots: `isb org create default --bind-root ~/.codex`,
- the daemon's, for deploys that arrive over its API: `ISB_SERVE_BIND_ROOTS` in
  `~/.config/isb/serve.env`.

Codex runs with `DARKROOM_CODEX_SANDBOX=none`, since the container is its sandbox.

```sh
isb up -d            # the dev sandbox in isb.yaml: Go, bun and Alchemy run in it
mise run check       # go vet and go test
mise run plan        # what a deploy would change
mise run deploy      # build the image in isb, then alchemy deploy
mise run logs
```

`mise run deploy` builds `registry:darkroom:<VERSION>` and deploys it by digest, so an unchanged
image restarts nothing. Settings are in `deploy.env`. Alchemy's state is `.alchemy/` in this
checkout. Undo a deploy with `isb --org default stack rollback darkroom`.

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
