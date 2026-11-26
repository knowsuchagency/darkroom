# darkroom

An MCP server that makes and edits raster images with the Codex CLI. Each session is an interactive
Codex conversation running in its own herdr tab. darkroom opens the tab, starts Codex, sends each
request as a written brief, waits for it to settle, collects the images, and parks or resumes the
terminal as needed. Results come back with a card (MCP Apps) that shows the images side by side.

## Tools

| Tool | What it does |
|---|---|
| `generate_image` | Start a job. New session, or `session_id` to iterate in an existing one. `count` for several takes. Shows the card. |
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
2. If the session has no live pane, darkroom opens a tab in the `darkroom` herdr workspace and starts
   `codex -a never -s workspace-write` there, resuming the session's Codex conversation by id when it
   has one. The directory is trusted with a `-c projects."<dir>".trust_level` override, so Codex
   never opens on its trust screen.
3. One line is typed into Codex: read the brief and do what it says. Only that line reaches the
   terminal; the caller's text stays in the file.
4. `herdr agent prompt --wait` returns when Codex settles. darkroom lists the turn's folder (falling
   back to `~/.codex/generated_images/<conversation>/`), makes a 1536 px preview of each image, and
   reads Codex's closing message from its session log.

State is `session.json` in each session folder, so a restart loses nothing: a job that was running
is followed to its end, since Codex kept working in its pane.

Sessions idle for `DARKROOM_IDLE_TTL` are parked (tab closed). At most `DARKROOM_MAX_LIVE` panes are
open; opening one more parks the idle session used longest ago. A parked session resumes on its next
turn. darkroom only ever closes a tab whose pane is still in that session's own directory.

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

darkroom verifies, it never logs anyone in. Both listeners must be loopback.

- `-listen` (default `127.0.0.1:8120`): trusts whoever connects from this machine. Requests whose
  `Host` is not a loopback name, and cross-site browser requests, are refused.
- `-listen-access`: for the Cloudflare tunnel. Every request must carry a `Cf-Access-Jwt-Assertion`
  signed by the team for this application's AUD tag; anything else is 403. It will not start without
  `DARKROOM_ACCESS_TEAM` and `DARKROOM_ACCESS_AUD`.

Whoever Access admits can prompt a Codex agent that runs as this user: its sandbox limits writes to
the session folder, but it can read this machine's files. Keep the Access policy to people you
would give a shell.

To put it behind Access:

1. Add an Access application for the hostname and copy its AUD tag.
2. Route the hostname in the tunnel's ingress to `http://127.0.0.1:8121`.
3. Write `~/.config/systemd/user/darkroom.service.d/access.conf`:

   ```ini
   [Service]
   Environment=DARKROOM_LISTEN_ACCESS=127.0.0.1:8121
   Environment=DARKROOM_ACCESS_TEAM=<team>
   Environment=DARKROOM_ACCESS_AUD=<aud tag>
   Environment=DARKROOM_PUBLIC_URL=https://<hostname>
   ```

4. `systemctl --user daemon-reload && systemctl --user restart darkroom`

`DARKROOM_PUBLIC_URL` is what puts image and gallery links in tool results.

## Settings

| Variable | Default | |
|---|---|---|
| `DARKROOM_LISTEN` | `127.0.0.1:8120` | Local listener; empty turns it off |
| `DARKROOM_LISTEN_ACCESS` | | Access listener |
| `DARKROOM_ACCESS_TEAM`, `DARKROOM_ACCESS_AUD` | | Zero Trust team name, application AUD tag(s) |
| `DARKROOM_PUBLIC_URL` | | https origin of the Access hostname |
| `DARKROOM_DATA` | `~/.local/share/darkroom` | Sessions and images |
| `DARKROOM_WORKSPACE` | `darkroom` | Label of the herdr workspace holding the tabs |
| `DARKROOM_MAX_LIVE` | `4` | Codex panes open at once |
| `DARKROOM_IDLE_TTL` | `2h` | Idle time before a session is parked |
| `DARKROOM_JOB_TIMEOUT` | `20m` | A job still running after this is interrupted |
| `DARKROOM_DEV_HOST` | | `1` adds `/dev/host`, a minimal MCP Apps host for viewing the card |

Codex's model and reasoning level are whatever `~/.codex/config.toml` says.

## Build and run

Go runs in the isb sandbox, not on the host.

```sh
isb up -d            # the sandbox in isb.yaml
mise run build       # vet, test, bin/darkroom
mise run install     # copy to ~/.local/bin, install the user unit, restart
journalctl --user -u darkroom -f
```

Add it to Claude Code on this machine:

```sh
claude mcp add --transport http darkroom http://127.0.0.1:8120/mcp
```

To look at the card without a chat client, run with `DARKROOM_DEV_HOST=1` and open
`/dev/host?tool=show_images&args={}&theme=dark&log=1` on the local listener.
