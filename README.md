# claudio

Spawn, list, and delete [Claude Code](https://claude.com/claude-code) sessions from your phone.

No Anthropic API key, ever. Claudio is a thin wrapper around the `claude` CLI
itself — it shells out to the binary you already have logged in on your
machine, so every session it starts runs on your existing Claude Pro/Max
subscription, the same as if you'd typed `claude` in a terminal.

## What it does

- **Spawn** — start a full, persistent `claude --bg --remote-control` session
  in a folder of your choice. Not a one-shot `-p` call: a real background
  session you can keep talking to. Optionally set a model, effort level,
  permission mode, or an initial prompt — leave any of them blank and
  `claude` falls through to your own `~/.claude/settings.json`, exactly as
  if claudio weren't in the way.
- **Worktree-isolated by default** — every new session gets its own git
  worktree (`claude --worktree`), so two sessions spawned in the same repo
  never stomp on each other's uncommitted work. Skipped automatically for
  non-git folders or a folder that's already a worktree; can be turned off
  per spawn.
- **List** — see every session currently running, via `claude agents --json`.
- **Stop** — pause a session while keeping its conversation, via
  `claude stop <id>`. Resume it later from a terminal with
  `claude attach <id>`. Unlike Delete, this leaves the worktree in place.
- **Park** — stop a session and save its conversation and git state to
  disk, so it leaves `claude agents` and the Remote Control app until you
  resume it. Parked work shows in its own list, each card tagged with a purple "parked" badge, with Resume and Delete buttons. The Disconnected and Parked lists show 10 at a time ("Show more" adds 10), sort newest first with a relative start or park time, and take a fuzzy filter above the list once they pass 10 entries.
  Parking uses the same files as the `rc-mgmt` skill in claude-skills
  (`~/.claude/handoffs`), so work parked by either tool is listed and resumed
  by both. Uncommitted files stay in the folder.
- **Delete** — permanently remove a session with `claude rm <id>`, which
  also removes its worktree if it has one.

Once a session is spawned with `--remote-control`, it's also visible and
controllable from Anthropic's own [claude.ai/code](https://claude.ai/code)
and the iOS/Android apps — claudio only handles the part those don't:
kicking off new sessions and tearing down old ones from a phone.

## Why not just kill the process?

Background sessions run under a `claude bg-pty-host` supervisor that
transparently respawns a killed worker (new pid, same session) within
seconds. `claude rm <id>` is the real, sanctioned way to end a session for
good — the same primitive the interactive agent view's `Ctrl+X` twice
binding uses under the hood.

## Running it

```bash
go build -o claudio .
./claudio -addr 127.0.0.1:8787 -roots ~/git,~/dev
```

Or via the flake:

```bash
nix run github:bashfulrobot/claudio -- -addr 127.0.0.1:8787
```

Then open `http://127.0.0.1:8787` — the frontend is a single embedded page,
laid out for a phone screen. Bind `-addr` to a Tailscale IP (or put it behind
`tailscale serve`) rather than `0.0.0.0` if you want it reachable from your
phone without exposing it to the whole LAN.

### Flags

| Flag | Default | Description |
|---|---|---|
| `-addr` | `127.0.0.1:8787` | Listen address |
| `-claude-bin` | `claude` | Path to the `claude` CLI binary |
| `-git-bin` | `git` | Path to the `git` binary, used to decide whether a new session can be worktree-isolated |
| `-roots` | `~/git,~/dev` | Comma-separated project root dirs offered in the folder picker |
| `-host-name` | short hostname | Label for this host in the session list |
| `-allow-shell` | off | Show a `>_` button that runs shell commands on this host (see Host commands) |
| `-peers` | none | Other claudio instances, `name=http://tailscale-ip:8787`, comma-separated |

### Multiple hosts

Run claudio on each machine (Linux or macOS), each logged in to `claude` as its own user. Give one instance, the one your phone talks to, a `-peers` list:

```bash
claudio -addr 100.64.0.1:8787 -host-name nix -peers mac=http://100.64.0.2:8787
```

- `GET /api/sessions` merges its own sessions with every peer's, each tagged with a `host` field. An unreachable peer is skipped, so an offline machine does not blank the list.
- Any `/api/*` request with `?host=<name>` is forwarded to that peer unchanged, so spawn, stop, resume, delete, bulk, output and folders all work remotely. The target address comes only from `-peers`.
- `GET /api/hosts` lists this host and each peer with an `online` flag. The UI shows a host picker and a host badge only when a peer is configured.
- Peers answer `?local=1` with their own sessions only, so two instances listing each other do not loop.
- A non-GET `/api` request gets a 403 when its browser `Origin` differs from its `Host`, or its `Sec-Fetch-Site` is not `same-origin` or `none`. A web page in your phone's browser cannot spawn or delete sessions. Requests with neither header (curl, a peer instance) pass.
- DNS rebinding is not blocked: a page on a hostname an attacker rebinds to your tailnet IP is same-origin to itself. Reach claudio through `tailscale serve` (HTTPS, tailnet certificate) rather than a plain-http tailnet IP bind.
- On NixOS set `services.claudio.hostName` and `services.claudio.peers` (name to base URL).
- There is no auth between instances. Restrict the port with Tailscale ACLs to your phone and the main host.
- Favorites are stored in the browser and apply to every host, so a favorite from one host may not exist on another.

### Host commands

For things claude can't run itself (sudo, an auth flow). Off by default; start with `-allow-shell` (`services.claudio.allowShell = true` on NixOS) and a `>_` button appears in the header.

- Runs `bash -c <command>` as the claudio user, in a folder under `-roots` (blank = home). Output is polled; a reply line writes to stdin; Stop kills the process group. Jobs time out after 30 minutes; the last 256 KB of output and 20 jobs are kept in memory.
- No terminal (stdlib only): anything that needs a tty, such as a password prompt or vim, will not work. Use `sudo -n` or a command that reads stdin.
- There is no auth, so anyone who can reach the port gets a shell as that user. Restrict the port with Tailscale ACLs and prefer `tailscale serve`. The cross-origin check applies, DNS rebinding does not.
- `?host=<peer>` works as for other routes, but each peer needs its own `-allow-shell`. The button shows only when this host has it on.

### Workspace trust

`claude --bg` has no terminal for the workspace trust dialog, so an untrusted folder fails with `Workspace not trusted`. Before each spawn, claudio sets `projects["<path>"].hasTrustDialogAccepted` to `true` in `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`). The path is the git repo root (the main checkout for a worktree) or the folder itself outside a repo. Spawns are refused for folders outside `-roots`, and for the home directory, where claude never saves trust. Trusting a repo activates its hooks and allow rules, so only point `-roots` at repos you wrote or reviewed.

## API

| Method | Path | Description |
|---|---|---|
| `GET` | `/api/sessions` | List all sessions (`claude agents --json --all`); `disconnected: true` marks ones with no process |
| `POST` | `/api/sessions` | Spawn a session — see body below |
| `POST` | `/api/sessions/{id}/stop` | Stop a session, keeping its conversation (`claude stop <id>`) |
| `POST` | `/api/sessions/{id}/resume` | Restart a disconnected session under the same id (`claude respawn <id>`) |
| `DELETE` | `/api/sessions/{id}` | Permanently delete a session and its worktree (`claude rm <id>`) |
| `POST` | `/api/sessions/bulk` | `{"action":"remove"\|"resume"\|"park","ids":[…]}` (max 50); returns one result per id, so a refused delete does not hide the others |
| `POST` | `/api/sessions/{id}/connect` | Attach Remote Control to a running session that has none: stops it and reopens its conversation with `--remote-control`, under a new id, for any running session whatever its folder. Cuts off a turn in progress |
| `POST` | `/api/sessions/{id}/park` | Stop a session and save a snapshot plus handoff file; it then leaves the session list |
| `GET` | `/api/history` | Past conversations on this host and every peer that no other list shows (transcripts under `~/.claude/projects`, last 90 days, newest 300 per host) |
| `POST` | `/api/history/{uuid}/resume` | Fork a past conversation into a new background session in its folder (folder must exist and sit under a root) |
| `GET` | `/api/parked` | List parked work on this host and every peer |
| `DELETE` | `/api/parked/{slug}` | Remove the handoff and its saved conversation (exact slug only; the project folder is untouched) |
| `POST` | `/api/parked/bulk` | `{"action":"resume"\|"remove","ids":[slugs…]}`; one result per slug |
| `POST` | `/api/history/bulk` | `{"action":"resume","ids":[uuids…]}`; one result per conversation |
| `POST` | `/api/parked/{slug}/resume` | Respawn the stopped session, or fork the saved conversation into a new one in the same folder |
| `GET`/`POST` | `/api/shell`, `/api/shell/{id}[/input\|/stop]` | Host commands, 403 unless `-allow-shell` |
| `GET` | `/api/folders` | List immediate subdirectories of the configured roots |

`POST /api/sessions` body:

```json
{
  "cwd": "/home/you/git/some-project",
  "name": "optional session name",
  "worktree": true,
  "model": "opus",
  "effort": "high",
  "permissionMode": "acceptEdits",
  "prompt": "optional first message"
}
```

Only `cwd` is required. `worktree` defaults to `true` when omitted — every
new session is isolated into its own git worktree unless you explicitly set
it to `false`, the target folder isn't a git repo, or it's already a
worktree. `model`, `effort`, `permissionMode`, and `prompt` are all optional;
leaving any of them out omits the matching `claude` flag entirely rather than
sending some default value, so `~/.claude/settings.json` decides.

The response reports what actually happened:

```json
{ "name": "some-project", "worktree": "some-project" }
```

or, when isolation was skipped:

```json
{ "name": "some-project", "worktreeSkipped": "not a git repo" }
```

## NixOS

The flake exposes `nixosModules.default` (`services.claudio`) for running
this as a systemd service:

```nix
{
  inputs.claudio.url = "github:bashfulrobot/claudio";

  outputs = { claudio, ... }: {
    nixosConfigurations.myhost = nixpkgs.lib.nixosSystem {
      modules = [
        claudio.nixosModules.default
        {
          services.claudio = {
            enable = true;
            user = "you"; # must be the user that ran `claude login`
            listenAddr = "127.0.0.1:8787";
            roots = [ "/home/you/git" ];
          };
        }
      ];
    };
  };
}
```

`services.claudio` runs as the given user rather than a sandboxed
`DynamicUser`, because `claude`'s subscription auth lives under that user's
`~/.claude` — claudio itself never touches credentials.

## License

MIT — see [LICENSE](LICENSE).
