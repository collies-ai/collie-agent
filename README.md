# poimo-agent

poimo-agent connects your own machine to [poimo](https://poimo.ai), so poimo can wake coding agents
(Claude Code, Codex, Grok Build) on its tasks with your own subscription, from behind NAT, without pasting tokens or
opening ports.

It runs as one background service per OS user: it holds the machine's pairing and its outbound connection to collie.

> Status: this version installs, pairs, keeps the machine online, reports the repos it finds, syncs its bindings,
> receives dispatches from collie and runs them as Claude Code, Codex or Grok Build sessions in their own git worktree.

## Install

macOS or Linux, amd64 or arm64:

```sh
curl -fsSL https://github.com/poimo-ai/poimo-agent/releases/latest/download/install.sh | sh
```

The script picks the build for your OS and CPU, verifies its SHA-256 against the release's `checksums.txt` and
installs `poimo-agent` to `~/.local/bin` (`/usr/local/bin` as root). Set `POIMO_AGENT_VERSION=v0.1.0` for a given
release or `POIMO_AGENT_INSTALL_DIR` for another directory. Running it again upgrades in place; then run
`poimo-agent service restart` so the service runs the new binary.

## Renamed from collie-agent

poimo-agent was called collie-agent, and poimo was called collie. A machine set up before the rename keeps working
and moves over by itself the first time its service runs a release from after it (an update does that):

- **Binary:** `collie-agent` is renamed `poimo-agent`, and `collie-agent` becomes a link to it, so scripts and your
  PATH keep working. Run under its old name the binary says `collie-agent` in `version`, which is what the updaters of
  older releases check; releases keep publishing `collie-agent_<os>_<arch>.tar.gz` for them.
- **Service:** `ai.poimo.poimo-agent` (launchd) or `poimo-agent.service` (systemd) is installed pointing at
  `poimo-agent`, and `sh.collies.collie-agent` or `collie-agent.service` is removed. The new service waits for the
  profile's lock while the old one hands over, so two never run the same profile. Logs go to
  `~/Library/Logs/poimo-agent.log` from then on.
- **Config:** a profile directory collie-agent made (`~/.config/collie-agent[-<profile>]`) stays where it is: the
  pairing, settings and suspended sessions keep working. New machines use `~/.config/poimo-agent`.
- **Environment:** every `POIMO_AGENT_*` variable can still be given as `COLLIE_AGENT_*`.
- **Sessions:** the MCP server sessions get is `poimo_agent` (its tools are `mcp__poimo_agent__*`, before
  `mcp__collie_agent__*`), and every session variable is set as `POIMO_*` and, for scripts written before, as the
  same `COLLIE_*`.
- **Branches:** a new session's branch is `poimo/session-<id>`, before `collie/session-<id>`. A session started before
  keeps its branch, also when it is resumed.
- **Unchanged:** the server a machine paired with and the OAuth client id `collie-agent`.

`POIMO_AGENT_NO_MIGRATE=1` in the service's environment leaves the binary and the service as they were.

## Pair and run

```sh
poimo-agent pair               # shows a code and opens collie in the browser; approve it there
poimo-agent roots add ~/code   # optional: only to work in checkouts of yours, or with cloning off (see Discovery below)
poimo-agent service install    # launchd user agent on macOS, systemd user unit on Linux
poimo-agent status             # pairing, connection, roots, repos, git, bindings and service: what is wrong and how to fix it
```

`pair` uses the OAuth device flow (RFC 8628): it prints a code and a link, opens the browser when there is one
(`--no-browser` only prints them, e.g. over SSH), and waits while you approve the machine in collie. The complete link,
with the code in it, is always printed (`Or open https://...`). Use `--server https://your-collie` for another collie
and `--name` to name the machine (default: the hostname).

A `pair` that is stopped while it waits can be run again: while the code is valid (10 minutes) it goes on with the same
link and code, so a link you already have, or already approved, still pairs the machine. The waiting request is kept in
`pairing.json` in the profile's folder (`0600`: it holds the device code, which is a secret) and deleted once it is
used, denied or found expired; it is never sent to another server. `--name` does not change a request already made. Only
one `pair` per profile polls at a time: a second one shows the same link and waits for the first.

Before the link, `pair` says that **poimo-agent will clone the repositories you start in poimo**, where, and how to turn it
off: approving the link is your yes to that too. Once paired it writes `"clone_repos": true` to `config.json`, only when
the file has no `clone_repos` yet, so an earlier answer stays (also with `--force`). `--clone off` pairs without it,
`--clone acme,you` allows only the repositories of those GitHub owners, and `--clone on` turns it on over an earlier
answer. A `pair` that goes on with an earlier one's link keeps the `--clone` that one had, unless it has its own. See [Repository access and clones](#repository-access-and-clones).

Once paired, `pair` asks **"Use the repos you already opened with Claude Code or Codex? [Y/n]"** (Enter means yes).
The answer goes to `config.json` as `"discover": ["claude", "codex"]` (or `[]` for no) and can be edited there later.
With it, poimo-agent finds the repos you already trust in Claude Code or Codex without any root folder, and those
exact repo folders may be bound (see Discovery below). It asks only on a terminal (stdin redirected from a file or
`/dev/null` is not one), and only when `config.json` has no answer yet, so `pair --force` keeps an earlier one. No
answer (end of input) leaves it unset. `--discover claude,codex` (or `claude`, `codex`, `none`) answers
it from a script.

Without those repos no folder is needed either while cloning is on: `pair` ends saying that poimo-agent makes its own
clones once you say yes in poimo. With cloning off, repositories are found only under root folders, so it asks you to add one
with `poimo-agent roots add <folder>`.

#### From a script or a coding agent

```sh
poimo-agent status --json
poimo-agent pair --no-browser --discover none --timeout 60s
```

`pair --timeout <duration>` (`90s`, `5m`) stops waiting after that long. It exits 0 when paired, **3 when still waiting**
(run it again to go on with the same link), 1 when it failed (denied, expired, already paired) and 2 on a wrong flag. A
request to collie already on its way is let finish, so it can take a little longer.

`status --json` prints one JSON object and exits 0 whenever the state could be read, paired or not; otherwise it exits 1
with the reason on stderr. It never prints a token or a pairing code. Every field is always there:

| Field | What it is |
| --- | --- |
| `version` | This binary's version. |
| `paired`, `server`, `machine` | Whether it is paired, with which server and as which machine: `{"id": 42, "name": "..."}`, the id being collie's and the name the one given at pairing. `null` when not paired. |
| `running` | Whether an agent runs this profile now, as a service or in a terminal. |
| `revoked` | collie rejected this pairing's token: pair again with `--force`. |
| `last_heartbeat` | When it last reached collie (ISO 8601, UTC), or `null`. |
| `roots` | The root folders. |
| `repos` | How many repos matching a codebase the last scan found. |
| `cloning` | Whether `clone_repos` lets poimo-agent clone repositories. |
| `clones` | poimo-agent's own clones: `repo`, `state` (`cloning`, `ready` or `failed`), `reason`, `folder` (once ready), `at`, and `repo_setup_under`, the repository's earlier name when `repo_setup` still has that one. |
| `agents` | Each agent CLI: `name`, `installed`, `version`, `login` (`ok`, `failed` or `unknown`), and `message` or `blocked` when there is something to say. |
| `browser` | The QA browser: `status` (`ok`, `failed` or `checking`), `reason`, `engine`, `checked_at`, and `message` when there is something to say. See **QA browser and test account**. |
| `qa_accounts` | The `project` and `codebase` (`null` for the whole project) of each stored test account. For a [named account](#passwords-of-named-accounts) also its `account` name, `site` and `hosts`, `null` for the others. `readable` says whether its password can be read now and `reason` why not. Never the user or the password. |
| `qa_passkeys` | The saved [passkeys](#passkeys-of-named-accounts) of named accounts: `project`, `account`, `origin` (the address it was made at, empty when not known), `rp_id`, `created_at`, `last_used_at` (or `null`), `readable` and `reason`. Never the key. |
| `qa_store` | Where the passwords and passkeys of named accounts are: `backend` (`keychain`, `secret-service`, `file`, or `null` until one is chosen), `state` (`ok`, `locked`, `denied`, `unavailable`, `not_chosen` or `error`) and `message`. |
| `service` | `name`, `installed`, `running`, the OS's own `detail` and a `warning`; `null` on an OS without one. |

The machine id and token are stored in `~/.config/poimo-agent/credentials.json` (or under `$XDG_CONFIG_HOME`)
with `0600` permissions. The token belongs to you, not to a project: in collie you choose which projects the
machine serves. Revoke the machine in collie to cut it off; the agent logs that collie rejected its token and stops
without retrying. To pair again, run `poimo-agent pair --force`.

| Command | What it does |
| --- | --- |
| `pair [--server URL] [--name NAME] [--no-browser] [--force] [--discover claude,codex\|none] [--clone on\|off\|OWNER,...] [--timeout DURATION]` | Pairs this machine with collie, turns cloning on unless you say otherwise, and asks about discovery. Run again after it was stopped, it goes on with the same link. |
| `unpair` | Forgets the local pairing and a waiting request (revoke the machine in collie too). |
| `service install` | Installs and starts the background service (re-run it after an upgrade or a new pairing). On Linux it also turns on lingering (`--no-linger` to skip). |
| `service uninstall` | Stops and removes it. |
| `service status` | What launchd or systemd says about it (exit 0 when running). |
| `service start\|stop\|restart` (or `start`, `stop`, `restart`) | Starts, stops or restarts the installed service. Like `install` and `uninstall`, refused when it uses [another config folder](#the-service). A stopped service starts again at the next login. |
| `roots add\|remove <folder>`, `roots list` | Manages the root folders. A running agent picks the change up within a minute. |
| `clones [list]`, `clones on [owner ...]`, `clones off` | Shows or changes whether poimo-agent may use this machine's GitHub login on the shared repositories and clone them, its own clones, and what it can do in each repository (see [Repository access and clones](#repository-access-and-clones)). A running agent picks the change up within a minute. |
| `clones clean [--yes]` | Removes poimo-agent's own clones that no use needs and that hold no unsaved work, after listing them and asking (see [Removing clones](#removing-clones)). |
| `status [--json]` | Pairing, last heartbeat, how dispatches arrive, the sessions restored at startup, roots, discovery, repos, poimo-agent's own clones, the folders the last scan skipped and why, each agent CLI as ready, not installed or not signed in (with the command that fixes it), whether git works for the sessions, the QA browser, which projects have a test account, bindings, last error and the service, with a `fix:` line where there is one. |
| `browser install\|check\|apparmor` | Installs the QA browser, opens a page in it (exit 0 when it works, 1 with the reason and the fix), or prints an AppArmor profile for it. |
| `browser chrome on\|off\|status` | Lets QA sessions use your own Chrome on this machine, after a warning and your `yes` at a terminal, or not (the default). See [Your own Chrome](#your-own-chrome). |
| `qa set --project SLUG [--codebase NAME] [--url URL] [--user USER]`, `qa list`, `qa remove --project SLUG [--codebase NAME]` | Manages the test accounts. `SLUG` is the project's slug in poimo. The password is asked for or read from stdin. |
| `qa allow-site --project SLUG [--codebase NAME] --site SITE [--remove]` | Lets QA sessions type an account on one more site than its own, or no longer. See [Where the account is typed](#where-the-account-is-typed). |
| `qa set --project SLUG --account NAME [--url URL] [--user EMAIL]`, `qa remove --project SLUG --account NAME [--url URL]` | Saves or forgets the password of a test account the project has in poimo. See [Passwords of named accounts](#passwords-of-named-accounts). |
| `qa store [keychain\|secret-service\|file]` | Shows or chooses where those passwords are kept. |
| `run` | Runs in the foreground: what the service runs. |
| `update [--version vX.Y.Z]` | Installs the latest release (or that one) over this binary. A running service keeps the old version until `restart`. |
| `version` | Prints the version. |

### The service

- **macOS:** `~/Library/LaunchAgents/ai.poimo.poimo-agent.plist`, started at login, restarted if it crashes.
  Logs: `~/Library/Logs/poimo-agent.log`. It runs as `ProcessType` `Interactive`, the priority of an app: as
  `Background` or `Standard` launchd runs it and every session's tests and builds at a daemon's lower priority, up to
  twice as slow on a busy Mac.
- **Linux:** `~/.config/systemd/user/poimo-agent.service`, restarted on failure. Logs:
  `journalctl --user -u poimo-agent -f`. A user service stops when your last session ends (an SSH logout
  included) unless lingering is on, so `service install` turns it on with `loginctl enable-linger`; it then runs
  with no one logged in and starts at boot. Where polkit refuses, install warns and prints the `sudo` command to
  run; pass `--no-linger` to leave lingering off. `status` and `service status` warn while it is off.

The service gets the `PATH` of the shell that ran `service install`, so it finds the same agent CLIs you do.
When poimo-agent stops on purpose (the machine was revoked, or the profile is not paired) it exits cleanly and the
service manager does not restart it.

**Whose service it is.** The service's name comes from the profile's name only, so a poimo-agent with another config
folder (another `POIMO_AGENT_CONFIG_DIR`, `XDG_CONFIG_HOME` or `HOME`: a test copy, say) finds the machine's real
service under the same name. It never changes it:

- `run --service` rewrites or moves the service only when launchd or systemd says that this process is the service's
  main process. Any other `run --service` logs that it left the service alone, and keeps running.
- `service install`, `uninstall`, `start`, `stop` and `restart` refuse when the installed service uses another config
  folder. They change nothing, name that folder and print the command that works on that service.
- They also refuse when they cannot tell the folder (a damaged plist or unit, a folder set in an `EnvironmentFile`):
  the message names the file and how to remove it by hand. There is no flag to force them.
- They refuse as well while the service manager has something else loaded than the file says, after a plist or unit was
  edited by hand: the message has the command that loads the file again (`systemctl --user daemon-reload`, or
  `launchctl bootout` on macOS, which stops the service).

To move the service to another config folder, uninstall it with the old one and install it with the new one:

```sh
POIMO_AGENT_CONFIG_DIR=/old/folder poimo-agent service uninstall
POIMO_AGENT_CONFIG_DIR=/new/folder poimo-agent service install    # paired there before
```

### Updating

In collie, **Settings → Machines** shows when a machine runs an older poimo-agent than the latest release, with an
**Update** button for its owner. collie asks the agent in the heartbeat answer (and nudges it over the cable to send a
heartbeat right away). The agent then:

1. refuses, and changes nothing, while sessions that cannot be suspended are running (coordinator, loop and QA sessions,
   or sessions whose agent has not recorded its session yet): try again when they end;
2. downloads `poimo-agent_<os>_<arch>.tar.gz` and `checksums.txt` of exactly the requested tag, checks the SHA-256,
   writes the binary next to the running one and checks that it prints the expected version;
3. keeps the old binary as `poimo-agent.prev` and renames the new one over it in one step;
4. suspends its running sessions, as on a stop, and starts the new binary in the same process (same PID, arguments,
   environment and profile), under launchd, systemd or a terminal alike. The new binary resumes the sessions.

It reports each step to collie (`downloading`, `installed`, or `failed` with the reason: `download`, `checksum`,
`not_writable`, `replace`, `version_check`, `sessions_running`). On a failure the old binary stays and keeps running,
and that request is not retried: press Update again. Profiles share the binary: the first one to update downloads it,
and another one asked for the same version only restarts on it.

An update can also change the service itself (the plist or unit `service install` writes). When `run --service`
starts and finds the installed one is not what its version writes, it rewrites it, keeping the binary it names, and
has the service manager reload it before any session starts: systemd restarts the unit; launchd only rereads a plist
when the job is loaded again, so a one-shot helper job (`ai.poimo.poimo-agent.reload`, its plist in the profile's
directory) boots the agent out and loads it again. Only the service's own process does this.
`POIMO_AGENT_NO_SERVICE_REFRESH=1` in the service's environment keeps a plist or unit edited by hand.

poimo-agent tells collie it cannot update itself (and why) for a `dev` build, an OS other than macOS and Linux, a
binary installed by Nix or Homebrew, and a binary in a folder it cannot write to (e.g. `/usr/local/bin` installed as
root while the service runs as you). Update those by hand: the install command, or `poimo-agent update` and
`poimo-agent restart`. To roll back, move `poimo-agent.prev` over `poimo-agent` and restart.
`POIMO_AGENT_RELEASES_URL` points both at another release server (default
`https://github.com/poimo-ai/poimo-agent/releases`).

### A second instance: profiles

One instance per OS user is the default, and only one `run` per profile can run at a time. For a second one, with
its own pairing, config and service, pass `--profile <name>` (or set `POIMO_AGENT_PROFILE`) to every command:

```sh
poimo-agent --profile work pair
poimo-agent --profile work service install   # ai.poimo.poimo-agent-work / poimo-agent-work.service
```

Its files live in `~/.config/poimo-agent-work`. For strong isolation, run the second instance as another OS user
instead.

## What `run` does

- **Discovery.** It finds the agent CLIs it knows (`claude`, `codex`, `grok`) and their versions, and reports them in the
  heartbeat. `grok` counts only when its `--version` is Grok Build's: other programs have that name. One installed,
  updated or removed while poimo-agent runs shows within a heartbeat, with no restart. It looks for git repos in:
  - the root folders (source `root`), up to 4 levels, skipping hidden and dependency folders;
  - with `"discover"` including `claude`: the folders in `~/.claude.json` whose trust dialog you accepted (source
    `claude`); their last use (`lastStartTime`, or the mtime of `~/.claude/projects/<folder>`) ranks clones. That file
    is not a documented interface, so when it is missing or unreadable poimo-agent scans `~/Projects`, `~/code`,
    `~/src`, `~/dev` and `~/work` instead, up to 4 levels (source `scan`);
  - with `"discover"` including `codex`: the `[projects."<path>"]` of `~/.codex/config.toml` with
    `trust_level = "trusted"` (source `codex`), read with a conforming TOML decoder: a file TOML rejects trusts
    nothing.

  Missing folders, temp dirs (`/tmp`, `/var/folders`) and worktrees (`*/.claude/worktrees/*`) are skipped, and repos
  without a remote are ignored. Each folder is read with a 10-second limit (2 minutes for the walk of a root folder):
  a folder the OS keeps poimo-agent from reading can block instead of failing (on macOS, privacy protection on an
  external disk or a protected folder), and one such folder must not stall the rest. A folder that blocks, a repo
  whose `.git/config` cannot be read and a root folder that does not exist are logged and listed by `status`
  (`Skipped:`); one still blocked from an earlier scan is skipped right away. It then asks collie for the codebases of the projects granted to this machine, and
  reports only the repos whose remote matches one. A remote matches when it is a github.com repo with the codebase's `owner/name` (https, `ssh://` or `git@host:`
  remotes; for ssh remotes the host is resolved through `~/.ssh/config` as ssh does, so an alias whose `HostName` is
  github.com counts and a `Host github.com` sent elsewhere does not): a gitlab.com remote with the same `owner/name`
  does not. After a repo is renamed on GitHub, collie also sends the names it had (`former_repo_full_names`), and a
  remote that still has one matches too, unless another codebase in the answer has that name now: you don't have to
  change the remote, and poimo-agent never does. Every remote is read from `.git/config` without running git; `origin` wins, and a
  clone matched through another remote (the `upstream` of a fork) is reported as such. A folder inside a repo, or a
  linked worktree, counts as its main checkout, and symlinked paths to one clone count once (a worktree whose main
  checkout lies outside the root folders is left out). When a codebase has several clones, all are reported, the
  preferred first: one whose remote has the repo's current name over one with a former name, a main checkout over a worktree, the most recently used, the one on its default branch, then one
  matched through `origin` over one matched through another remote. Each codebase is reported once: the chosen clone,
  where it was found and the remote that matched, with the other clones as alternatives. It scans again every 10
  minutes, and right away when collie says the codebases changed (a project enabled for this machine, a codebase added
  or its repo changed): over the cable (`codebases_changed`), or through a newer `codebases_version` in the heartbeat
  answer while the cable is down. A burst of changes makes one rescan, and a report that fails is retried after 5
  seconds, doubling up to 2 minutes, instead of waiting for the next interval.
- **Git check.** Before every scan it checks git as its sessions will run it, with the service's PATH and
  permissions: git is in PATH, the global config files (`GIT_CONFIG_GLOBAL`, or `~/.gitconfig` and
  `$XDG_CONFIG_HOME/git/config`) can be opened (git skips one it cannot read without a word), and `git --version` and
  `git config --list --show-origin` work (an `include.path` git cannot read makes every git command fail). A failure is
  logged with what to do, and `status` shows the agent's last check (`Git:`). On macOS a session runs git with
  poimo-agent's permissions, not the terminal's: a git config on an external disk needs Full Disk Access for the
  poimo-agent binary.
- **Bindings.** In collie you bind a codebase found on this machine to an agent. poimo-agent fetches the bindings
  whenever collie's `bindings_version` changes. **The machine has the last word**: a binding whose folder is outside
  the root folders (after resolving symlinks) is refused whatever collie says, unless discovery is on and the folder is
  exactly one of the repos discovery found (never a folder inside it, and only while that symlink-free path still
  resolves to itself: a discovered folder later replaced by a symlink is refused). A repo discovery no longer finds is
  refused from the next offer, even before collie's bindings can be fetched again, and the local config can pin or
  override any binding. A use that leaves its folder to poimo-agent works only in poimo-agent's own clone (see
  [Repository access and clones](#repository-access-and-clones)); discovery never reports those clones.
- **Dispatches.** It holds a cable connection to collie (`wss://<server>/cable`, `MachineChannel`) and reconnects
  with backoff; while the cable is down it long-polls `GET /machine/v1/dispatches`. Each offer is only a job
  reference. poimo-agent accepts it when the binding is usable and there is room (machine-wide and per binding), and
  declines it with a reason otherwise (also when the binding's agent CLI is not installed). Reviews count only against
  their binding's `max_concurrency`, not the machine's: builds waiting for their reviews never keep the reviews from
  starting.
- **Coordinator.** A project can run its coordinator (the agent that plans goals and reacts to their events) on this
  machine instead of collie's own Anthropic API loop. In collie, an owner binds this machine with the purpose
  `coordinator` and picks its agent (`claude` or `codex`) in the project's settings. That binding belongs to the whole
  project: it has no codebase and no folder, so it needs no root folders and no repo, and a pinned `folder` is
  ignored. collie dispatches `collie coordinate #<run>` to it, and poimo-agent runs it as a coordinator session:
  - in an empty scratch dir, `<profile dir>/sessions/<id>/work` (0700), never in a repo, with no worktree or branch;
  - with collie's coordinator prompt (it calls `get_coordinator_run`, acts with collie's coordinator tools and closes
    with `finish_coordinator_run`) and the job reference in `<routine-fire-payload>`;
  - with collie's MCP tools only, whatever permission mode the binding has, and isolated from your own agent setup
    (the session's environment holds its token, so nothing of yours runs inside it):
    - **Claude Code** runs headless (`claude -p --output-format stream-json --verbose`, no Remote Control) with
      `--setting-sources ""` (none of your settings files: no hooks, plugins, permission rules or env of yours),
      `--settings` turning every hook off (`disableAllHooks`), `--tools "Read"` (no other built-in tool: shell,
      writes, web, subagents; they are also in `--disallowedTools`), `--strict-mcp-config` with only collie's server,
      `--allowedTools` with `mcp__poimo_agent` and one Read rule, and `--permission-mode dontAsk` when the CLI has it. That
      rule lets it read only `<claude config dir>/projects/*/<session id>/tool-results/**`: where Claude Code saves a
      collie tool result too long to show and hands the agent only its path. A Read anywhere else is refused. Your claude.ai login still
      works (it is not a setting; an `apiKeyHelper` in your settings is not used). It exits as soon as the run is
      done, and the usage of its final `result` event goes to collie with the session's end;
    - **Codex** runs `codex exec --json --sandbox read-only --skip-git-repo-check` with approvals off,
      `--ignore-user-config` (none of your `config.toml`: your MCP servers, profiles and hooks; sign-in still comes from
      `CODEX_HOME`) so collie's server is its only MCP server, `--ignore-rules`, `--disable shell_tool`, and the
      newer exec shell, apps, plugins, hooks, browser and computer use, image tools, subagents and web search off;
    - a CLI too old for these flags refuses to start, and the session ends with that exit code: it never runs with less
      isolation;
  - outside the machine-wide `max_concurrency`, like reviews: builds waiting to be planned or unblocked never keep the
    coordinator from starting. Its binding allows one run at a time.

  Coordinator sessions are never resumed after a restart: a stop reports them finished and collie runs the
  coordinator again. `session_setup` runs for them too, under the `coordinator` purpose, in the scratch dir.

  **A goal's next run resumes its Claude session.** A coordinate dispatch names its goal (`goal_id`) and, when the
  goal's previous run ended recently on this machine and agent, that run's Claude session (`resume_agent_session`;
  collie decides the time window, poimo-agent applies none). A Claude Code coordinator then launches with
  `--resume <id>` instead of `--session-id <new id>` (never `--fork-session`: the id stays the same, and so does the
  tool-results rule), so it keeps the goal's context from the earlier runs. It resumes only when all of these hold:
  - the id is in `<profile dir>/coordinator-sessions.json` (0600) for the same project and goal. poimo-agent writes an
    entry `{"<id>": {"project", "goal_id", "created_at"}}` every time a coordinator session starts, and drops entries
    after 30 days (when Claude Code deletes old transcripts). An id that is not there, such as one of your own Claude
    sessions, is never resumed with collie's MCP;
  - Claude Code still has the session's transcript;
  - no other running coordinator session holds the id.

  Otherwise it starts a fresh session. The resumed run works from its own new scratch dir, which is removed at its
  end as always: Claude Code finds a session from any working dir. A resume that ends before its first turn ("No
  conversation found with session ID", or a failed result with no turn) is launched once more with a new
  `--session-id`, in the same collie session, so the run still answers. The `started` event of a coordinator session
  carries `agent_session_id`, `resumed` and, when collie named a session and a fresh one started instead,
  `resume_error` (why). A resumed run waits for Claude's `init` event before it sends `started`, so a failed resume
  sends none of its own. The usage on `finished` covers only that process. Its transcript is shipped from where the
  file was when it resumed: the earlier runs went with their own sessions. Codex coordinators always start fresh.
- **Loops.** A collie loop (a recurring job a person sets up: on a schedule or on a collie event) can run on this
  machine. collie dispatches each run as `collie loop #<run>` (kind and purpose `loop`), and its `loop_workspace` says
  where the session runs:
  - **A loop targeted at the machine** (`loop_workspace` `"repoless"`, or none from an older collie) goes to a binding
    with the purpose `loop` (like the coordinator's, it has no codebase and no folder, needs no root folders and
    ignores a pinned `folder`; it takes loops only). poimo-agent runs it exactly like a coordinator session, see
    **Coordinator** above: in an empty scratch dir, never in a repo, headless with no Remote Control, with collie's MCP
    tools only and isolated from your agent setup: **no repo, no shell, no files**. Its prompt is collie's repoless
    loop prompt (`LOOP_PROMPT_REPOLESS`): it can create goals (in planning) and store memories, and never claims tasks,
    changes code or opens pull requests.
  - **A loop targeted at a codebase** (`loop_workspace` `"codebase"`) goes to that codebase's `code` binding and runs
    there like a build: in its own worktree of the binding's folder on a new `poimo/session-<id>` branch from the
    default branch (see **Sessions** below), **with shell, file reads and writes** and collie's MCP, under the
    binding's permission mode, on the binding's `loop` agent (or its `code` agent when it names none). It runs
    headless, with no Remote Control, so it ends when its run is done (Claude Code `-p`, with collie's MCP tools
    allowed; Codex `exec` under the binding's sandbox), from the default branch collie names in `default_branch`
    (fetched from `origin`, whatever the clone's `origin/HEAD` says). Headless, nothing can answer a permission
    prompt: what the mode would ask you about is refused. With `auto` on a Claude Code without auto mode, which falls
    back to `acceptEdits`, that includes shell commands: allow the scripts the loop runs with a permission rule in your
    Claude Code settings, or set `full` for that binding in this machine's `config.json` (see
    [Permission modes](#permission-modes)). Its prompt is collie's codebase loop prompt
    (`LOOP_PROMPT_CODEBASE`): it reads the files and runs the scripts its instructions ask for, never claims tasks,
    and commits, pushes or opens pull requests only when its instructions say so. Its worktree and branch are
    removed when the run ends. A loop binding (no folder) declines it.

  Either way it calls `get_loop_run`, reports with `report_loop_progress` and closes with `finish_loop_run`. Unlike
  the coordinator, a loop run counts against the machine-wide `max_concurrency`. Loop sessions are never resumed after
  a restart: a stop reports them finished and removes their worktree, and the loop runs again on its next trigger.
  `session_setup` runs for them under the `loop` purpose, in the scratch dir or the worktree. A coordinator, reviewer
  or other binding declines loops, and a loop binding declines everything else.
- **Ops.** A binding with purpose `ops` operates one environment of its codebase (collie binds ops per codebase ×
  environment, and the binding's `environment` says which: `production`, `staging`...). collie hands it an ops task
  (`collie ops #N`): an action on that environment, such as a configuration change, a command, a restart or a
  backfill, never a code change. The session runs like a build, in a worktree of the binding's folder, so it has the
  shell and the repo's own ops scripts, on the binding's `ops` agent: an ops dispatch never falls back to the code
  agent, and a binding without an `ops` agent declines it. Its prompt is collie's ops runner prompt (`OPS_PROMPT`):
  claim the task with purpose `ops`, do only what its risk level allows, never change the code, commit, push or open
  a pull request, and never write a secret, or where one is kept, into poimo. The environment comes from the
  dispatch's `environment`, else the binding's, and reaches `session_setup` and the agent as `POIMO_ENVIRONMENT`:
  that is where your own setup gives the session access to that environment (credentials stay on this machine; poimo
  never sees them). An older collie that sends no environment still works: `POIMO_ENVIRONMENT` is then the binding's,
  or empty.
- **Sessions.** An accepted dispatch runs as one agent session:
  - a git worktree of the bound repo in `<repo>/.claude/worktrees/collie-session-<id>` (where Claude Code's own
    `--worktree` puts them; poimo-agent adds `/.claude/worktrees/` to the repo's `.git/info/exclude` when it is not
    ignored already, so it never shows in `git status`), on a new branch
    `poimo/session-<id>` from the remote's default branch: `origin/HEAD`, or what `origin` says its HEAD is, and
    never the branch the repo happens to be on. When neither tells, the session fails with that reason (fix it with
    `git remote set-head origin --auto`). A `poimo/session-<id>` branch that already exists is never reused or
    deleted;
  - a review whose dispatch names its pull request (`pull_request`: `repo`, `number` and, when collie knows it,
    `head_sha`) starts its `poimo/session-<id>` branch at the PR's head instead. poimo-agent fetches
    `pull/<number>/head` itself, outside any agent sandbox (so it works for a branch this machine never had, a stale
    one or a fork's), from the remote whose configured URL is the PR's repo: `origin` when it is, else another one
    (the `upstream` of a fork's clone); the binding's repo, when collie names it, must be the PR's too. After a
    rename on GitHub the binding and the remote may still have one of the names in `former_repos`; a remote that has
    one is used only when none has the current name and the dispatch has a `head_sha`, since someone else may have taken
    the old name. It lands in a
    temporary ref, `refs/collie-agent/session-<id>/pr-head`, deleted as soon as the branch exists (and by cleanup and
    the startup sweep, if a crash came in between): no lasting ref per PR. The fetched commit must be `head_sha` or a
    descendant of it (the PR moved on); with no `head_sha` it is taken as it is. The reviewer's prompt then says its
    worktree is already at that PR and commit, and that for that PR at that commit it must review and post from there
    without fetching or cloning, and to name that commit as the head it reviewed (in `review_head_sha` and in the
    review file's `reviewed_heads`); any other PR the session reviews (a stack's, the next review it is handed) is not
    checked out. A PR head is code nobody vetted yet, so the agent starts without the repo's own agent configuration,
    on a resume too: Claude Code with `--setting-sources user` (no project or local settings, so none of the PR's
    hooks; its `.mcp.json` is already ignored), Codex with the repo and the worktree marked untrusted for that run (no
    project `.codex/config.toml`) and `--ignore-rules`. Your own configuration, poimo-agent's and `session_setup`
    still apply (a `reviewer` setup command runs in the PR's checkout: keep it to identity setup). Everything else
    (record, cleanup, sweep, resume) is a code session's. When the dispatch has no `pull_request` (an older collie),
    no remote is the PR's repo, or the fetch or the sha check fails, the review starts from the default branch
    with the usual prompt, and the reason is logged: the session never fails for it. A Grok Build review is the
    exception: it fails with the reason (see **Grok Build sessions**);
  - the agent CLI runs there with collie's runner prompt for the binding's purpose (worker, `qa-browser` or
    `reviewer`, `ops`; a coordinator, a loop targeted at the machine or a QA session runs outside any repo, see **Coordinator** and **Loops** above and [QA browser and test account](#qa-browser-and-test-account)) and the job reference appended in `<routine-fire-payload>`;
  - it reaches collie's MCP server with a short-lived session token (1 hour, renewed 10 minutes before it expires)
    passed only in the `POIMO_SESSION_TOKEN` environment variable (also set as `COLLIE_SESSION_TOKEN`): Claude Code
    gets an MCP config that references the variable, Codex `bearer_token_env_var`. The server is named `poimo_agent`
    (its tools are `mcp__poimo_agent__*`), never `poimo` or `collie`: Claude Code remembers which MCP servers need a
    sign-in in `~/.claude/mcp-needs-auth-cache.json`, by server name only and for every session of yours, and skips a
    server marked there. Your own `poimo` or `collie` server (the one poimo's setup gives you) waiting for a sign-in
    would otherwise leave poimo-agent's sessions without poimo's tools; in Codex the name keeps
    `-c mcp_servers.poimo_agent.*` apart from a `[mcp_servers.poimo]` of yours;
  - a headless session (coordinator, loops) whose start event (`init`) says collie's server did not come up
    (`needs-auth` or `failed`) is stopped right away, and its `finished` event tells collie why (`collie MCP
    unavailable in the session: needs auth`): collie fails the run with that reason instead of a generic one;
  - the binding's permission mode (`auto` or `plan` from collie, any of the three from the local config, the only one that
    can set `full`: see [Permission modes](#permission-modes)) maps to Claude Code / Codex as:

    | Mode | Claude Code `--permission-mode` | Codex `--sandbox` |
    | --- | --- | --- |
    | `auto` (default) | `auto`: Claude decides what needs you and works on its own otherwise (`acceptEdits` on a Claude Code without auto mode, read from `claude --help`) | `workspace-write`, with the network on (tests that listen on localhost, `gh`) |
    | `full` | `bypassPermissions` | `danger-full-access` |
    | `plan` | `plan` | `read-only` |

  - **Claude Code** runs as an interactive session (`claude <prompt>`) in a pseudo-terminal. With
    `"remote_control": true` in `config.json` (off by default, see [Local config](#local-config)) it runs with Remote
    Control (`claude --remote-control <name> <prompt>`), so it shows in claude.ai/code and the Claude app, where you
    can watch it, answer its permission prompts or step in. In a repo you already trust in Claude Code the worktree asks nothing. In one you never
    opened there, Claude Code asks whether to trust the repository, and poimo-agent answers yes for you, moving to that
    option rather than pressing Enter on the default ("No, exit"). That yes is permanent and covers the repo's main
    checkout, not only the session's worktree: Claude Code keeps it in its own config, and it also holds for the
    sessions you start in that repo yourself. A trusted parent folder does not count for a git repo below it, so each
    repo is asked about once. poimo-agent answers only when the main checkout is inside the folders allowed on this
    machine (your root folders and the discovered repos) and is the folder the question names; otherwise it logs why and
    types no answer. It does not answer a dialog it does not recognize either. One of those is Claude Code's
    Bypass Permissions warning: before you use `full` mode, run `claude --permission-mode bypassPermissions` once
    yourself and accept it, because poimo-agent does not.
    A session stopped at a startup question poimo-agent does not answer ends in under 3 minutes: 2 minutes after Claude
    Code started (setup commands before that do not count), when it showed no sign of work (no prompt taken by its
    hooks, nothing new in its transcript), there is text on its terminal and the terminal has been silent for 30
    seconds. poimo hears `Claude Code stopped at a startup question: <the text on the screen>` with a non-zero exit code,
    and the log has the same line, with your home folder as `~` and keys left out. A start that is only slow keeps
    redrawing its screen and is not ended, and if you answer the question yourself in time the session goes on. A
    session that never began to work is always ended with a signal, never by typing: any key could answer the question.
    With Remote Control it reports the session's claude.ai link to collie;
    without it collie gets no session link. Remote Control needs a claude.ai login (`claude auth login`), not an API
    key; if `claude --remote-control` asks you to enable Remote Control, run it once yourself and accept. An
    interactive session does not exit on its own: hooks mark when it works and when it waits, and once it has waited
    15 minutes with nothing to do poimo-agent types `/exit` (then stops it if it has not exited 30 seconds later).
    A session whose agent stopped its turn while a background command it started still runs (a Bash
    `run_in_background`: a test run, a model check, a `sleep` it waits on) is busy, not idle: poimo-agent sees the
    agent's descendant processes that left its process group (Claude Code runs a background command in a session of
    its own; its stdio MCP servers stay in its group), logs that it keeps the session alive,
    and lists it in the heartbeat's `busy_sessions` so collie keeps the lease of the task it holds. Claude Code's own
    git helper does not count: on macOS it keeps `git … fsmonitor--daemon run` going, under a shell in a process group
    of its own, to watch the repo's files. poimo-agent leaves it out only when the shell's script is exactly the one it
    knows (Claude Code 2.1.352 to 2.1.355) and Claude Code itself started it; anything else counts as the agent's
    command. If a Claude Code update changes the helper, stopped sessions stay open for up to the busy cap again, and
    the log says that a process mentions git's `fsmonitor--daemon` but is not the helper poimo-agent knows (with its
    pid, never its command line). The helper ends with its session like any other process. Once the command
    exits, the 15 minutes start again from then. A command that never ends (`bin/dev`, `tail -f`) does not hold the
    session forever: once the agent's turn has been stopped for 2 hours (the busy cap, counted from its last turn
    activity, not from when the command started), the session is ended anyway, its whole process tree is killed and
    it is no longer reported busy. A command that daemonizes (double fork) leaves the agent's tree and is not seen;
    the worktree's process sweep still stops it when the session is cleaned up. With its hooks turned off, the
    agent counts as stopped once its output stays quiet for the idle timeout, and a background command keeps it alive
    the same way.
    When collie says the session has nothing left to do (its work_goal session was told `finished`, or its one task
    or run closed), over the cable (`{"type":"session_done","session_id":…}`) or in a heartbeat answer
    (`done_session_ids`), poimo-agent does not wait the 15 minutes: it types `/exit` as soon as the agent stops, so
    the machine's slot frees right away. Busy never overrides done: background commands still running are killed
    with the agent's process tree. An agent still working then, or working again (you typed into it over
    Remote Control), is left alone until it stops again; without its hooks it counts as stopped after 30 seconds
    with no output. Headless sessions (Codex, the coordinator, loops) exit on their own and are not affected.
    When collie cancels a session's task while it runs (a review whose build was sent back on red CI, a cancelled
    goal), it asks to stop the session now, over the cable (`{"type":"session_stop","session_id":…,"task_id":…,
    "reason":…}`) or in a heartbeat answer (`stop_sessions`). This works for every agent, Codex and Claude Code
    alike, mid-turn or idle: poimo-agent stops the agent at once (SIGTERM to its process group, SIGKILL after 10
    seconds; no `/exit` is typed) and kills its whole process tree, background commands included. The session is
    reported finished with exit code -1 and the reason `stopped by poimo: <collie's reason>`, it is never suspended,
    and a review it may already have written is deleted, not sent. A stop for a session not running here, or a
    repeated one, does nothing. A session whose token collie no longer renews is stopped the same way and sends no
    review either.
    A session whose agent cannot log in (Claude Code writes `authentication_failed` in its transcript when its
    OAuth session expired and could not be refreshed, or when it is not logged in) is ended as soon as its turn
    stops, not 15 minutes later, and reported as an auth failure (see **Agent logins**). A session whose agent hit
    its usage limit is ended the same way, and reported as a usage limit (see **Agent usage limits**).
    A turn that stops on a passing API error (Claude Code writes an API error entry with error `server_error` in its
    transcript: "Connection lost mid-response", "Can't reach the API server"…) waits for a person to say go on, so
    poimo-agent says it: after 30 seconds, then 2 and 5 minutes, it types a message telling the agent to check what
    it already did and continue. A turn that stops on one again after the third retry ends the session at once, with
    the reason `claude API error after 3 retries: <the error>`. A turn that ends normally starts the count again.
    Claude reports its own usage to collie;
  - **Codex** runs headless (`codex exec --json`), and the token usage of its turns goes to collie with the session's
    end. Every Codex session, of any purpose and also when resumed, keeps `approval_policy="never"` (it never waits
    for a person) and pre-approves poimo's MCP server as a whole
    (`-c mcp_servers.poimo_agent.default_tools_approval_mode="approve"`): codex asks before calling a tool marked
    destructive, such as `propose_plan`, and with nobody to answer it refused the call, so a coordinator never saved
    its plan. The session's token already limits what it may do on poimo;
  - **Grok Build** (formerly Cursor CLI) runs headless (`grok --output-format stream-json`), for the purposes `code`,
    `research` and `reviewer` only, limited to poimo's MCP server: see **Grok Build sessions**;
  - a review session, whatever its agent, gets `POIMO_REVIEW_FILE` and `POIMO_REVIEW_SCHEMA`: where to write its verdict
    in collie's review shape (verdict, summary, reason, findings with file, line, whether it blocks, severity and
    origin, and `reviewed_heads`: one `{pr_number, head_sha}` per PR the review read, every PR of a stack, the head it
    reviewed, which collie needs to auto-merge an approved PR at that head), as collie's review steps ask. Codex is also held to that shape (`--output-schema` / `-o`). poimo-agent
    checks the answer (Grok Build's against the whole shape) and sends it to collie with the session's end;
  - output goes to `<profile dir>/sessions/<id>/agent.log`, next to the session's private files (MCP config, hooks)
    and its record, `session.json` (0600: repo, worktree, branch, the dispatch, agent, permission mode and where it came from, and the agent's
    own session id; never the session token). When the agent exits (or the token dies, or it sat idle) poimo-agent
    reports the exit code, stops the processes still running in the worktree (whatever the agent left outside its process group, such as a `nohup … &` or a dev server that daemonizes: SIGTERM, then SIGKILL after 5 seconds) and removes the worktree and the branch it created.
    Lifecycle reports never hold the agent up.
  - **Restarts and reboots.** Claude Code sessions start with `--session-id <uuid>`, and poimo-agent notes the Codex
    thread id (`thread.started`), so a session can be resumed. When the service stops (SIGTERM/SIGINT: a restart, an
    upgrade, a reboot) poimo-agent stops each agent and reports it to collie as *suspended*, keeping its worktree,
    branch and record. When `run` starts again, before it takes new work, it picks up every session the last run left
    (after a graceful stop or a crash): it lists them in its first heartbeat so collie keeps them, stops whatever still
    runs in their worktrees, asks collie for a new session token (`POST sessions/:id/token/reissue`), checks that the
    worktree, its branch and the agent's transcript are still there, and runs the agent again in the same worktree
    with the same flags: `claude --resume <uuid> …` (plus `--remote-control <name>` when `remote_control` is on) or
    `codex exec resume <thread> --json …`, or `grok -r <uuid> …`. The prompt is "continue", with the instruction to first check with collie
    (`claim_task`, `get_goal`) that the task is still its own and to stop if it is not. collie hears *resumed* (with
    Remote Control, with the new claude.ai link once it shows, waiting up to 30 seconds for it). A session that
    cannot be resumed is reported as *resume_failed* with the reason and cleaned up; one collie no longer holds is only
    cleaned up. Resumed sessions count against `max_concurrency`. `poimo-agent status` lists them (`Restored:`).
  - **Transcripts.** poimo-agent streams what each Claude Code, Codex or Grok Build session does to collie, where its task shows it live
    and replays it for 7 days. It needs no change or flag on the agent: poimo-agent follows the transcript Claude
    Code already writes, `<claude config dir>/projects/<project>/<session uuid>.jsonl`, and the rollout Codex writes,
    `<codex home>/sessions/YYYY/MM/DD/rollout-<time>-<thread>.jsonl` (waiting for it to exist and reading only
    complete lines), for every session it runs: interactive, headless (coordinator, loops) and resumed. For Codex the
    rollout is followed rather than the `codex exec --json` stream: it holds the prompt too, it is a file that outlives
    a poimo-agent restart, and `codex exec resume` appends to the same one, so a resumed session stays one transcript.
    For Grok Build it is the opposite: its own transcript (`agent-transcripts/<id>/<id>.jsonl` in the session's
    `GROK_HOME`) has no tool results, thinking or timestamps, so poimo-agent follows what `grok --output-format
    stream-json` prints, which it already writes to the session's `<profile dir>/sessions/<id>/agent.log`. That file is
    opened for appending, so a session resumed after a poimo-agent restart goes on in it, from where the last run left
    shipping.
    - **What is streamed**: the user and assistant messages, thinking, each tool call with its input, each tool result,
      the token usage (Claude Code: of every assistant message, sent again when it grows, with its `message_id`: the
      last one counts; Codex: of every turn, from its `token_count` events, cached input apart) and lifecycle events
      (`started`, `suspended`, `resumed`, `finished`), as collie's agent-agnostic event schema v1 (`{v, ts, type, ...}`).
      Codex's reasoning summaries are its thinking; its shell, `apply_patch` and other tool calls are tool calls (a
      shell result is an error when its exit code is not 0). Grok's thinking comes one token per line: the tokens of a
      block are sent as one thinking event, at the time of its first one, when the block completes (or with the next
      event, when Grok never said it completed); its tool calls (`tool_call` started and completed, paired by
      `call_id`) are tool calls and results, an error when Grok says `failure` or `error` or a command exited with
      another code than 0. No token usage is sent for Grok, and the lines it prints that are not JSON are skipped.
      Each agent's own bookkeeping is not streamed: Claude
      Code's file history, titles, request shapes and meta messages; Codex's session and turn context, developer
      instructions, the environment and AGENTS.md messages it adds, and the UI copies of its events.
    - **What is redacted**, before anything leaves the machine or is written to disk, in every text, tool input and
      tool output (keys included): the session token (and the token a resume reissues), the machine token, any collie
      token by its shape (`cms_…`, `cm_…`, matched anywhere, even glued to other characters: a resumed session's
      earlier tokens are only known that way), GitHub tokens, AWS access keys and `aws_secret_access_key` values,
      Anthropic, OpenAI and Slack keys, `Bearer`/`Basic`/`token` credentials and private key blocks, each replaced with
      `[REDACTED]`. Credentials of no telling shape are found by their key: the value of a field named `lease_token`
      (collie's lease tokens are 32 hex characters, like any md5, so never matched by shape), `session_token`,
      `machine_token`, `upload_url`, `token`, `secret`, `password`, `authorization`, `api_key` or any `*_token`,
      `*_secret`, `*_password`, `*_api_key`, in a structured tool input or output and in JSON written inside a text
      (escaped or not); `key=value`/`key: value` for the compound names; and `token`, `sig`, `signature`, `key`,
      `secret` and `X-Amz-*` query parameters of URLs. The token of a collie upload URL (`/uploads/<token>`, from
      `create_upload_url`) is redacted by its route and learned, so a bare copy of it is redacted too. Counters such as `input_tokens`, call ids and what identifies an
      event are kept. A credential found by its key (16 characters or more, one word) is then redacted wherever it
      shows up, in that event and every later one of the session, after a restart too (the lines read again teach it, and so do the events of a line a batch ended in the middle
      of). A tool result's output is cut to 4 KB (`truncated: true`, the original size in `bytes`). No event
      is over 64 KB: a bigger one has its long strings cut to 8 KB, then its big fields replaced by a cut copy of their
      JSON, and at worst only what identifies it (`type`, `ts`, `call_id`, `name`…) is kept, marked `truncated`.
    - **How it is shipped**: the events are cut into ordered batches (`seq` from 1) of at most 500 events and 256 KB,
      at least every 2 seconds while events arrive and at once for a lifecycle event, and each batch is written to the
      session's outbox before it is sent. Batches go out one at a time, oldest first, retried with backoff (1 s
      doubling to 30 s); collie stores a `seq` once. A batch is always sent again exactly as it was cut, lifecycle
      events included: after a lost answer, a restart, or a 409 (collie is missing earlier batches: they are sent again
      from the outbox, which keeps the last 64 acked ones). A 410 stops shipping that session for good.
    - **Where its state lives**: the outbox, `<profile dir>/transcripts/<id>/` (0700, files 0600), apart from the
      session's own dir so it outlives it: `batches.jsonl` (every batch cut, already redacted) and `state.json` (the
      transcript's path, how far it was read, the last `seq` collie acked). Never a token. After a restart or a
      suspend/resume the session continues from there, with the adapter brought back to the state it had at that
      point (the lines before it are parsed again), so collie gets every event once and in order. When a session
      finishes, what collie has not acked within 5 seconds (an outage) is sent in the background, and by the next run
      of poimo-agent if it stops first; the outbox is removed once collie has it all.
    - Shipping never touches the agent: when collie cannot be reached the session goes on and the transcript waits.
  - The agent runs as your OS user, with your access: bind only repos you trust collie's work in.
- A 401 anywhere, session endpoints included, means the machine was revoked: everything stops.

### Local config

`~/.config/poimo-agent/config.json` (0600) is the machine's own settings. It overrides collie:

```json
{
  "root_folders": ["~/code"],
  "discover": ["claude", "codex"],
  "max_concurrency": 2,
  "permission_mode": "auto",
  "bindings": [
    { "project": "collies", "codebase": "collie", "agents": { "code": "codex" }, "max_concurrency": 2 },
    { "runner_id": 12, "folder": "~/code/poimo-agent", "permission_mode": "plan" },
    { "runner_id": 13, "disabled": true },
    { "project": "collies", "codebase": "collie", "purpose": "ops", "environment": "production", "agents": { "ops": "claude" } }
  ]
}
```

**Which agent a session runs.** collie lists the agents of each purpose in order and names the one it chose for each
dispatch (`agent`). poimo-agent runs that agent when this machine can run it (its CLI is installed) and the binding's
`agents` pin allows it; otherwise it runs the binding's agent for the purpose, the one an older collie names in
`agents`. A dispatch with no `agent` (from an older collie) runs the binding's agent, as before. A binding's `agents`
pin takes one agent per purpose (`"code": "codex"`) or a list (`"code": ["codex", "claude"]`; the agents are `claude`, `codex`, `grok` and `agy`); an empty one (`"code": ""`) allows no agent, so the binding declines that purpose. The list is the agents
this machine allows for that purpose, and its first one runs when collie names none, or names one the pin leaves out.
A purpose with no pin runs whatever agent collie names. The heartbeat tells collie which pins narrow its list
(`allowed_agents`), so it stops naming agents this machine would replace. The agent that actually started is sent back in the ack and in
the `finished` event, so collie shows the right one.

`session_setup` runs a command in each session's worktree before its agent starts, by the dispatch's purpose (`code`,
`research`, `reviewer`, `qa-browser`, `ops`, `coordinator` and `loop`; a coordinator's, a machine loop's or a QA session's scratch dir), with `POIMO_SESSION_ID`, `POIMO_PURPOSE`, `POIMO_PROJECT`, `POIMO_CODEBASE`
and `POIMO_ENVIRONMENT` (the environment an ops session acts on; empty for the other purposes) (each also as its `COLLIE_*` name)
set: for example, a script of yours that gives the reviewer its own git and GitHub identity in that worktree, or one
that gives an ops session the access it needs to the environment in `POIMO_ENVIRONMENT`. Its output
goes to the session's log; if it fails (or runs past two minutes) the session stops before the agent starts, and poimo
gets the reason with the end of that output, credentials redacted. poimo-agent
knows nothing about what the command does. The agent gets the same variables, so a tool it runs (a `gh` wrapper
that picks the GitHub identity by purpose) knows its session even outside the worktree.

Once `session_setup` has run, poimo-agent asks the `gh` on `PATH`, in the worktree and with those same variables,
which GitHub login the session acts as (`gh api graphql -f query='{viewer{login}}'`, which also answers for a GitHub
App's installation token), and sends it in the session's `started` event as `github_login`, so collie knows who will
post the session's reviews. If `gh` fails, prints no login or takes more than 5 seconds, the event goes without it;
the session never waits on it.

```json
{ "session_setup": { "reviewer": "~/bin/use-review-identity", "ops": "~/bin/ops-access-for \"$POIMO_ENVIRONMENT\"" } }
```

`repo_setup` lets a repo prepare its own worktrees (install dependencies, say) before any agent CLI starts in them. The
repo says how in `.poimo/agent.json`, on its default branch:

```json
{ "setup": { "command": "bin/worktree-init", "timeout_seconds": 300, "purposes": ["code", "research"] } }
```

- `command` runs with `/bin/sh -c` in the new worktree, with the same variables as `session_setup` and never the session
  token;
- `timeout_seconds` is how long it may take, from 1 to 900 (300 when missing);
- `purposes` are the sessions it runs for: any of `code`, `research`, `qa-browser` and `ops`, or only `code` when missing.
  It never runs for a review, a coordinator or a loop, whatever the file says, nor for `qa-browser`, whose sessions have
  no worktree;
- any other key is ignored: the file cannot change what an agent may do.

The command is the repo's code and runs as your user, outside the agent's sandbox: it can read what you can. So it is off
until you turn it on in this machine's `config.json`, for the GitHub repos you name (the one git fetches each clone's `origin` from) or,
with `true`, for all of them. While it is off, a session of a repo that has the file starts without it, and the log says so:

```json
{ "repo_setup": ["poimo-ai/poimo"] }
```

When a repo you listed is renamed on GitHub, update its entry (and the clone's `origin`, if you change it) yourself and
restart poimo-agent. The list is compared only with the name in the clone's `origin`, never with the former names poimo
sends, because it lets a repo run code on this machine and nothing poimo sends may widen it: when only one of the two has
the new name, the setup does not run, and the log says so. While both still have the old name it keeps running, through
GitHub's redirect. Don't leave it like that: if someone else takes the old name, that entry lets their repo's setup run
here.

It runs after `session_setup` and does not replace it: `session_setup` is yours, for this machine's identity and
credentials. The file is read from the commit the worktree was created from, the default branch's, so one that is only in
a pull request never runs. It runs once per session, not again when a session is resumed. When the command fails or runs
out of time, or the file cannot be used (a link, more than 64 KB, not valid JSON, an empty command, a timeout out of
range), the session stops before the agent starts, and poimo gets the reason with the end of the output, credentials
redacted. A stop from poimo ends it at once. What a command that succeeds leaves running in the background is not killed
then; what still runs in the worktree when the session ends is. A broken file on the default branch stops every such session of that
repo here: push a fix, or turn `repo_setup` off and restart.

Claude Code sessions don't push to your phone: poimo-agent points `CLAUDE_CLIENT_PRESENCE_FILE` at a file in the
session's folder, so Claude Code acts as if you were at the terminal. Set `"phone_notifications": true` to get them.

Claude Code sessions run without Remote Control. Set `"remote_control": true` to start them with
`--remote-control <name>`: they then show in claude.ai/code and the Claude app, and collie gets each session's link.
Since this setting was added it is off by default, so a machine upgraded from an earlier version stops sending
session links until you turn it on. It applies after `poimo-agent service restart`.

`permission_mode` (`auto`, `full` or `plan`) is the mode of every binding on this machine: when it is set, the mode
chosen in collie is ignored (see [Permission modes](#permission-modes)). A pin matches a binding from collie by `runner_id`, or by `project` + `codebase`
(+ `purpose`, + `environment` for an ops binding: a pin without them matches any), and replaces the fields it sets, its `permission_mode` included (it wins over the machine's);
`disabled` turns that binding off on this machine. An unknown permission mode is an error, never a silent default.
`poimo-agent status` shows each binding's mode and where it comes from, and an ops binding's environment. A pinned folder must still be inside the root
folders or be a discovered repo. `discover` lists the discovery sources (`claude`, `codex`); `[]` turns discovery off.

The running agent rereads `config.json` at every heartbeat (30 seconds): new root folders or discovery sources make it
look for repos again right away, pins and `permission_mode` apply to the bindings, and `clone_repos` to the shared repositories. `max_concurrency`,
`session_setup`, `repo_setup`, `phone_notifications` and `remote_control` apply after `poimo-agent service restart`. A `config.json` that does not
load is logged and the settings in use are kept.

### Repository access and clones

`clone_repos` says whether poimo-agent may use this machine's GitHub login on the repositories poimo shares with it: to
find out which ones it can read and push to, and to clone the ones you start in poimo without a folder of yours:

```json
{ "clone_repos": ["poimo-ai", "your-user"] }
```

`true` is every owner, a list is only those GitHub users and organizations, and `false` is off. Without the setting, or
with any other value, it is off. Only `pair` and `poimo-agent clones` (or you, editing the file) write it: an update never
turns it on, so a machine paired before poimo-agent could clone stays as it was. A change applies at the next heartbeat,
and to new sessions at once.

```sh
poimo-agent clones on              # every repository poimo shares with this machine
poimo-agent clones on poimo-ai     # only the ones of these owners
poimo-agent clones off
poimo-agent clones                 # the setting, the clones, and each repository: read, push, why not and what to do
```

poimo-agent only touches a repository while the setting allows its owner and it is in poimo's latest list of codebases,
and always at `github.com`. For each one it asks `gh`, through git's credential helper, for the login git would use, and
makes the two requests git makes before a fetch and before a push. They change nothing. GitHub's answer to each is the
result; redirects are not followed. A yes to push does not cover branch rules, or whether a pull request can be opened.
Without a login that works it tries to read the repository without one, then over SSH (`git ls-remote`), and whether it can
push stays unknown. It checks when it starts, every 10 minutes, when the codebases or the setting change and when poimo asks
it to look again.

**`gh` has to work from the service**, not only in your terminal. On a server, a login kept in the desktop keyring is not
available while the keyring is locked. git and gh run with `COLLIE_PURPOSE=code` and `GH_REPO=<owner>/<name>`, so a `gh`
wrapper that picks the GitHub identity by purpose gives the one an agent session gets.

The login stays in memory: it is never written, logged, passed as an argument or sent to poimo. poimo gets whether the
setting is on and, per shared codebase, read, push, a reason code and when it was checked (see [Protocol](#protocol)). It
does not get your list of owners, folders, git's output or links. When an organization wants the login authorized for single
sign-on, `poimo-agent clones` shows GitHub's link, which works for one hour and is kept only in this profile's `state.json`.

#### poimo-agent's own clones

A use in poimo either works in a folder of yours or leaves the folder to poimo-agent. For the second kind (a **managed**
use) poimo-agent clones the repository itself and runs the sessions in worktrees of that clone. It needs no root folders, and
a checkout of yours of the same repository is not used, read or changed. Sharing a machine with a project clones nothing:
only a managed use does. A folder pinned in `config.json` still wins over the clone, and must be an allowed one as always.

- **Where:** `~/.local/share/poimo-agent/repos/<owner>/<repo>`, one clone per repository whatever the number of uses and
  projects. `$XDG_DATA_HOME` replaces `~/.local/share`, and `$POIMO_AGENT_DATA_DIR` replaces both. Another profile has its
  own (`poimo-agent-<name>`), and so has another config directory (`poimo-agent.<hash>`). `service install` passes both
  variables to the service: run it again after changing them.
- **Complete or not there:** a clone is made in `repos/.tmp`, marked (`.git/poimo-agent-clone.json`) and moved to its place
  once git finished. What a stop left half made is deleted at the next start, and a folder without the mark is never used.
- **When it fails:** a cut connection, a timeout or an interrupted clone is tried again by itself, waiting longer each time,
  for about an hour. A clone that says nothing for 10 minutes, or takes 2 hours, is stopped. No access, no login or a full
  disk need you: `poimo-agent clones` says what to do, then try again in poimo.
- **Settings of the clone:** it uses HTTPS with `gh`'s login (over SSH when `gh` gives none and your key can read the
  repository). The clone keeps its own rules for that address, so fetches and pushes from its worktrees work whatever your
  global git config says; that file is not changed, and no token is written. One rule cannot be beaten: a `url.*.insteadOf`
  for the repository's whole address. With one, poimo-agent neither clones nor starts sessions there (reason `other`).
- **Only for managed uses:** a use with a folder never works inside `repos`, not even when a root folder contains it, nor in
  a clone that another profile made.
- **Always the latest code:** before each new session poimo-agent fetches the default branch GitHub names now. When it
  cannot, no session starts on old code, and poimo gets the reason. (In a checkout of yours, offline, a session starts from
  the last fetch, as before.)
- **Renames:** when a repository is renamed on GitHub, poimo-agent updates its clone's remote. The folder keeps its name,
  because sessions may be running in it. It never does this in a checkout of yours. An entry of `repo_setup` with the old
  name stays off until you change it: `status` shows it.
- **Turning it off** stops new sessions in the clones too; the ones running finish. Only `poimo-agent clones clean` deletes a
  finished clone.

**A fresh clone has only what is in git**: no `.env` files, no installed dependencies, nothing you keep out of the
repository. A setup command that copies them from the main checkout finds none there. Two ways out:

- let the repository prepare its worktrees: a [`repo_setup`](#local-config) command that installs the dependencies and
  gets the files from somewhere else (a template in the repository, a folder of yours such as `~/.config/my-app`);
- or use your folder: choose it for the use in poimo, or pin it in `config.json`, and allow it with
  `poimo-agent roots add <folder>`.

#### Removing clones

```sh
poimo-agent clones clean         # lists what it would remove and why it keeps the rest, then asks
poimo-agent clones clean --yes   # the same without asking, for a script
```

It asks poimo which uses the machine has at that moment, so it needs a paired machine and a connection: without an answer
nothing is deleted. A clone is kept when any of these holds, and the list says which:

- a use needs it: a managed use of its repository (also one you disabled or pinned to another folder in `config.json`,
  since poimo-agent would only clone it again), a use whose folder is in it, or a session's record;
- it has a worktree, or a process is running in it (your shell counts, if you are in its folder);
- it has a change that is not committed, or a file git does not track or ignores, such as an `.env` you put there;
- it has a stash, or commits that are on no branch of `origin`, on any branch or on none;
- it has submodules, or git could not check something.

It never touches a folder without poimo-agent's mark, or outside this profile's clones. Each clone is checked again right
before it goes, with a lock that keeps a session from starting in it meanwhile, so it is safe while the agent runs. If you
start its repository again in poimo, it is cloned again. Without `--yes` and without a terminal it only prints the list,
and exits 2 when there was something to remove. It exits 1 when it could not ask poimo or could not remove a clone.

### Permission modes

`full` runs an agent without permission checks, and **only this machine's `config.json` can turn it on**. collie can choose
`auto` or `plan` for a use; anything else it sends, `full` included, runs in `auto`. The work is still taken, with one
exception: Antigravity cannot run in `auto` on a Linux that restricts user namespaces, so it declines the work there.

For every use on this machine, the ones added later in collie too:

```json
{ "permission_mode": "full" }
```

For one use, by its runner id (the `#12` in `poimo-agent status`):

```json
{ "bindings": [ { "runner_id": 12, "folder": "~/code/poimo-agent", "permission_mode": "full" } ] }
```

A pin by `runner_id` follows the use when its project or folder changes in collie. With `folder` in the pin, as above, the
use always runs in that folder.

- `poimo-agent status` shows each binding's mode, where it comes from, and when collie asked for `full` and did not get it:
  `permissions auto (poimo asked for full; only this machine's config.json can set it)`. The log says it too.
- A running session keeps its mode. One resumed after a restart keeps `full` only if `config.json` had set it; a session
  recorded by a version that did not save where its mode came from resumes in `auto`.
- **If you had chosen `full` in collie**, set it here. The uses that need it most are Grok Build reviews and Antigravity on
  macOS when it opens pull requests or posts reviews.

This limits what collie can ask for. It does not protect `config.json` from an agent that already runs as your user.

## Develop

Go 1.24 or newer:

```sh
go build ./cmd/poimo-agent
go vet ./...
go test -race ./...
shellcheck install.sh scripts/*.sh
```

Some tests run the machine's own agent CLI, signed in, so they spend a little of its plan and run only when asked:
`POIMO_TEST_REAL_GROK=1` for Grok Build, `POIMO_TEST_REAL_AGY=1` for Antigravity (`-run GoesOnAfterARefusedCommand` is
the session that goes on after a refusal), and for codex

```sh
POIMO_TEST_REAL_CODEX=1 go test ./internal/session -run TestRealCodex -v
```

which starts a coordinator session as poimo-agent builds it against a local stand-in for poimo's MCP server and
passes only when its destructive `propose_plan` call reaches that server (`POIMO_TEST_CODEX_OUT` keeps codex's
output in a folder).

`POIMO_TEST_REAL_CLAUDE=1` runs an interactive Claude Code session as poimo-agent does, in a temporary repo, to check
that it starts by itself in a repo Claude Code never opened, that one stopped at a question ends, that its own git helper does not keep a stopped session
open and that a background command does:

```sh
POIMO_TEST_REAL_CLAUDE=1 go test ./internal/session -run TestRealClaude -v
```

Run it on a Mac, and again when the log says the helper is not the one poimo-agent knows or a Claude Code update rewords
its trust question. It takes about 4 minutes. `-run 'TestRealClaudeSt(artsIn|oppedAt)'` runs the two about startup questions (a
few seconds, and a little over 2 minutes), which need no sign-in: their config folder, home, API and MCP server are
their own. For the others, a test is skipped, never passed, when Claude Code starts no helper (Linux). Claude Code keeps the transcripts and the
trust of the temporary folders in your own config folder.

Layout: `cmd/poimo-agent` (entry point) and `internal/`: `cli` (commands), `pairing` (device flow), `config`
(profiles, credentials, settings, state), `machine` (the `/machine/v1` API client), `discovery` (agent CLIs, repo
scan, remote matching), `bindings` (local overrides and the root-folder check), `cable` (ActionCable client),
`dispatch` (capacity and acks), `session` (worktrees, the Claude Code and Codex adapters, prompts, token renewal), `agent` (`run`: heartbeat, inventory, bindings sync, connection, single-instance
lock), `service` (launchd and systemd), `browser`, `version`, `clones` (which repositories the owner allows, what this machine
can do in them, poimo-agent's own clones; `clones/githubtest` is a stand-in github.com for tests with real git).

`site` decides which site an address is of, with a copy of the public suffix list in `site/list`. `secrets` keeps the
passwords of named accounts (keychain, Secret Service or file). Its tests run on a throwaway keychain on a Mac and, with
`dbus-daemon` and `gnome-keyring-daemon` installed, on a throwaway keyring on Linux.

The QA browser's tests use stand-ins for node and the browser. CI's `browser` job runs `browser install`,
`browser check` and the `TestRealQABrowser` tests for real; locally, run them with `POIMO_AGENT_CONFIG_DIR` set to a scratch folder. With that browser,
`POIMO_TEST_QA_BROWSER="<profile dir>/browser" go test ./internal/session -run TestRealQA -v` drives it behind
poimo-agent's guard and, with `POIMO_TEST_REAL_CLAUDE=1`, runs whole checks with your signed-in Claude Code against a
stand-in poimo: one with a sign-in page, and two that sign up and sign in at the test site (`cmd/qa-test-site`) with a
password poimo-agent makes, kept in a scratch file. With `POIMO_TEST_REAL_CHROME=1` as well, `TestRealQASessionInChrome` also runs one in
your own Chrome, on a local test page: a window may appear. To change the pinned
version, change `PlaywrightMCPVersion` and, in `internal/discovery/qabrowser`, `package.json`, then run
`npm install --package-lock-only` there.

The tests run the device flow and the heartbeat against fake collie servers, and render the launchd plist and the
systemd unit (checked with `plutil -lint` on macOS and `systemd-analyze verify` on Linux when available).

### Commits and releases

Commits follow [Conventional Commits](https://www.conventionalcommits.org): `<type>[(scope)][!]: <description>`,
with type `feat`, `fix`, `perf`, `revert`, `build`, `chore`, `ci`, `docs`, `refactor`, `style` or `test`. CI checks
every commit of a pull request (`scripts/check-commits.sh`).

Every merge to `main` releases by itself. `.github/workflows/release.yml` runs `scripts/release.sh`, which tags
every commit on `main` since the last `v*` tag that brings a releasable change, each with the version
`scripts/next-version.sh` picks from the commits it adds:

| Commits since the last tag | Release |
| --- | --- |
| a `!` after the type, or a `BREAKING CHANGE:` footer | major (minor while the version is `0.x`) |
| `feat` | minor |
| `fix`, `perf`, `revert` | patch |
| only `build`, `chore`, `ci`, `docs`, `refactor`, `style`, `test` | none |

There is one exception. GitHub may refuse the workflow's token a tag on a commit that `main` has left behind, when a later
merge changed the files in `.github/workflows` again. That commit then gets no tag of its own: the next commit tagged on
`main` releases its changes too, with the version the highest of them calls for. When the refused commit is the run's own,
the run ends green, says so in its log, and leaves the release to the run of the later merge. Any other failed tag push
fails the run and shows GitHub's message.

Then the workflow publishes, with [GoReleaser](https://goreleaser.com) (`.goreleaser.yaml`), every `v*` tag whose release is
missing or incomplete: `poimo-agent_<os>_<arch>.tar.gz` and `collie-agent_<os>_<arch>.tar.gz` for darwin and linux on amd64 and arm64, `checksums.txt` and
`install.sh`, with a changelog grouped by type. A release run that failed, was canceled or was dropped from the queue
is therefore finished by the next run (or by running the workflow by hand on `main`). Only the highest version is
marked latest. Before each build `scripts/refresh-suffix-list.sh` downloads the public suffix
list to a file git ignores; when that fails, or what came is no good, the release warns and uses the copy in the repo.
Finally it installs that release with `install.sh` on Linux and macOS. The first release is `v0.1.0`.
To pick a version by hand, push the tag yourself:

```sh
git tag v1.0.0 && git push origin v1.0.0
```

### Signing the macOS binary

Without a signing identity, the macOS binaries carry the ad-hoc signature Go's linker adds (`Identifier=a.out`,
`Signature=adhoc`). macOS then knows the binary only by its exact hash, so a permission granted to it (Full Disk Access,
needed when a repo or the git config lives on an external disk or in a protected folder) is lost with every update.
With a Developer ID signature the identity is the team and the identifier, which every release keeps.

GoReleaser signs and notarizes the darwin binaries (`notarize` in `.goreleaser.yaml`, with quill, on the Linux runner)
when the repository has these Actions secrets; without `MACOS_SIGN_P12` it skips the step. The three `MACOS_NOTARY_*`
are optional: without them the binaries are signed but not notarized, which is enough for permissions to survive
updates (notarization matters to Gatekeeper, and `install.sh` downloads with curl, which sets no quarantine). Secrets are not exposed to
pull requests from forks, and the release workflow only runs on `main` and `v*` tags, so a public repo is fine.

| Secret | Value |
| --- | --- |
| `MACOS_SIGN_P12` | The **Developer ID Application** certificate with its private key **and its whole chain** (the Developer ID G2 intermediate and Apple Root CA) as `.p12`, base64-encoded (`base64 -i cert.p12`). Without the root, quill writes a designated requirement that the binary does not satisfy (`certificate root[...]` instead of `certificate 1[...]`), and macOS permissions would not carry over between releases. |
| `MACOS_SIGN_PASSWORD` | The password given to that `.p12` export. |
| `MACOS_NOTARY_ISSUER_ID` | App Store Connect > Users and Access > Integrations > App Store Connect API: the Issuer ID. |
| `MACOS_NOTARY_KEY_ID` | The Key ID of a team API key with the Developer role, created there. |
| `MACOS_NOTARY_KEY` | That key's `AuthKey_<id>.p8`, base64-encoded. |

It needs a membership in the Apple Developer Program. The certificate can be made without Keychain Access: create a
key and a certificate signing request with openssl, upload the request at developer.apple.com > Certificates >
Developer ID Application, download the `.cer`, and build the `.p12` with the chain (GoReleaser's quill module ships
both Apple certificates, under `quill/pki/apple/certs`):

```sh
openssl genrsa -out developer-id.key 2048
openssl req -new -key developer-id.key -out developer-id.csr -subj "/CN=poimo-agent Developer ID"
# upload developer-id.csr, download developerID_application.cer
openssl x509 -inform DER -in developerID_application.cer -out developer-id.pem
cat DeveloperIDG2CA.pem AppleIncRootCertificate.pem > chain.pem
openssl pkcs12 -export -inkey developer-id.key -in developer-id.pem -certfile chain.pem -out cert.p12
```

`codesign -d -r- poimo-agent` on a signed binary must show `certificate 1[field.1.2.840.113635.100.6.2.6]`, and
`codesign --verify --strict` must pass. Then:

```sh
gh secret set MACOS_SIGN_P12 --body "$(base64 -i cert.p12)"
gh secret set MACOS_SIGN_PASSWORD
gh secret set MACOS_NOTARY_ISSUER_ID
gh secret set MACOS_NOTARY_KEY_ID
gh secret set MACOS_NOTARY_KEY --body "$(base64 -i AuthKey_XXXXXXXXXX.p8)"
```

The next release is signed, and the macOS smoke test checks it (`codesign --verify --strict` and a `TeamIdentifier`).
A machine that granted Full Disk Access to an ad-hoc signed poimo-agent has to grant it once more after the first
signed update; from then on it holds across updates.

### Agent logins

A session whose agent CLI cannot log in does no work, so poimo-agent tells collie instead of reporting what it left:
codex failing a turn on a token it could not refresh (its rollout's error event with `codex_error_info`
`unauthorized`, or its `--json` error "Your access token could not be refreshed…"), and Claude Code's
`authentication_failed` transcript entry. The session's `finished` event carries
`failure: {kind: "auth", agent, message}` (with the agent's exit code, as for any session) instead of a review, and
the log says which agent needs a login and the command to run (`codex login`, `claude auth login`), as the user
poimo-agent runs as. collie then sends that machine none of that agent's work until it can log in again.

poimo-agent re-checks each agent's login with the CLI's own status command, which makes no model call and spends no
tokens (`claude auth status`, `codex login status`, `grok whoami --format json`, `agy login --status`, 20-second timeout): every 3 minutes while the agent is failed,
every 30 minutes otherwise, apart from the heartbeat, so a hung CLI never holds it. A check that fails marks the
agent failed with no session run. The heartbeat's `agent_auth` reports the result. Neither check alone proves a failed
login works again, so:

- **claude** is back after 2 ok checks in a row (the first check after a failed refresh still answers logged in);
- **codex** is back when `codex login status` answers logged in **and** codex stored a login after the failure
  (`$CODEX_HOME/auth.json`, `~/.codex/auth.json` by default, is newer): `codex login status` never refreshes, so an
  expired login still answers logged in. A `codex login` done outside poimo-agent clears it on the next check; with
  keyring storage there is no file, and a person clears it in collie's Settings → Machines.

- **grok** is signed in only when `grok whoami --format json` answers `"isAuthenticated": true`. It exits 0 signed out
  too, so anything else, an answer poimo-agent cannot read or none in time included, is not signed in. A session that
  ends with "Not signed in" marks it failed as well (`grok login`).
- **agy** is signed in when `agy login --status` exits 0. A session checks it again with its own home before agy starts
  (a signed-out agy would wait a minute for a sign-in code), and one that ends with "authentication failed" marks it
  failed as well (`agy login`, or `agy login --no-browser` over SSH).

`poimo-agent status` lists each agent as ready, not installed or not signed in, with the command that fixes it.

poimo-agent never reads, logs or sends the agents' tokens: it only keeps the status commands' exit code and, when the
login failed, their first line.

### Grok Build sessions

A Grok account brings connectors (mail, calendar, drives…) that Grok loads by itself, and a repo can carry MCP servers,
hooks and plugins. A session on poimo's work gets none of them. On every start and every resume:

- it has a `GROK_HOME` of its own in the session's directory (`<profile dir>/sessions/<id>/grok`), removed with it. Of
  your own Grok only the login is used (`GROK_AUTH_PATH`, `~/.grok/auth.json` by default), which Grok refreshes in place;
  Grok also keeps its downloaded runtime in `~/.grok/runtime`. `GROK_*` variables of poimo-agent's environment are dropped;
- `GROK_AGENT_HOST_HOSTED_MCP=0` keeps the connectors from loading, a hook in its `config.toml` refuses any MCP tool but
  `poimo_agent`'s, the MCP servers and hooks of Claude Code and Cursor are off, plugins are disabled, and
  `--disallowed-tools` takes away the resource tools;
- the session token is only in the session's environment: never in an argument or a file. The prompt is passed as a file;
- the repo's folder is never trusted, so the repo's own MCP servers, hooks, skills and rules do not load. The
  `AGENTS.md`, `AGENT.md` and `CLAUDE.md` at its root go into the prompt instead (64 KB each at most). In a review they
  are the default branch's, never the pull request's: see **Code reviews** below.

Before the prompt is sent, and before any process has the token, poimo-agent checks two things:

- `grok inspect --json` in the worktree: the folder is untrusted, the hook is there, and `poimo_agent` is poimo's. **A
  repo that defines its own `poimo_agent` MCP server is refused**: the session ends as failed with that reason, because
  that definition hides poimo's even in an untrusted folder, and a model may then send the token to the repo's address.
- Grok's background process, started with a command that asks no model: its command line must not have
  `--hosted-mcp-routing`, which means the connectors load. The session's own process is checked again once it runs.

If that flag shows, or the process cannot be seen, the session is stopped and the machine declines Grok work with the
reason, which `poimo-agent status` shows. It is checked again after Grok is updated, after an hour, or when poimo-agent
restarts.

**What a session can reach:** what you can from a shell. Grok's built-in tools stay on: shell, reading and writing files, web
and X search, fetching pages, images, subagents. As with the other agents, a command it runs can read your files and the
session's environment, token included. **What it cannot reach through Grok:** your account's connectors, your own MCP
servers, plugins and hooks, and the ones in the repo.

Permission modes: `auto` is Grok's auto mode, `plan` its plan mode, both with poimo's tools allowed; `full` is
`--always-approve`.

Grok exits 0 with a successful result even when it never reached poimo, so a run counts as finished only with a final
`result` event, no error in it and at least one call to poimo's MCP server that worked. Otherwise it is reported failed,
with the reason. A command it refuses ends its turn: see **After a refused command** below. Its live transcript is streamed from `agent.log` (see **Transcripts**); no token usage is sent for
Grok. Offers for any other purpose (the
coordinator, loops, ops, qa-browser) are declined with the reason.

**Code reviews.** Grok Build takes them too, with what it needs to work on a pull request nobody merged:

- **The session starts at the pull request's head, or not at all.** The two checks above then see the pull request's own
  files, so one that defines its own `poimo_agent` is refused before any process has the token. When poimo-agent cannot
  fetch the head, the review fails with the reason; a Claude Code or Codex review starts from the default branch instead.
- **A pull request never instructs its reviewer.** The instructions in the prompt are the default branch's, and Grok is
  told that the ones in its folder are part of the change it reviews.
- **Its verdict is checked** against the whole review shape (`POIMO_REVIEW_SCHEMA`) before it goes to collie, because
  Grok cannot be held to a schema with a Cursor sign-in. An invalid one is not sent. A review that ends without a valid
  verdict says so in its reason, and keeps Grok's exit code.

Run a use with Grok Build reviews in **`full`** (recommended), which only this machine's `config.json` can set (see
[Permission modes](#permission-modes)), or in `auto`. A `full` chosen in collie runs in `auto`:

| Mode | A Grok Build review |
|---|---|
| `full` | Nothing is refused, so the review can finish. Grok is not confined: it can run any command as you. |
| `auto` | Usually finishes. Grok may refuse a command, such as posting the review with `gh`. It goes on up to twice (see **After a refused command**); if it still stops there, that review is lost and runs again. It is not a sandbox either. |
| `plan` | Declined: Grok could not read the pull request with `gh` or write its verdict. |

The mode applies to the whole use, so it applies to Claude Code and Codex too when they share it.

One session may go on to another pull request (a stack, or the next review). It holds the session token by then, and only
a resume checks the folder again. Grok Build 2.0.21 did not load a `poimo_agent` that showed up mid-session.

Grok's shell loads your shell profile. The `gh` it finds there must act as the same GitHub login as the one in
poimo-agent's `PATH`, which the session reports to collie: collie takes a verdict only from that login.

### After a refused command

Nobody can approve a command in a headless session, so in `auto` Grok Build and Antigravity refuse what they would ask
about, and may end their run there as if all went well. When that is how a run ended (exit code 0, and nothing the agent
did after the refusal), poimo-agent goes on in the same conversation, **at most twice per session**:

- the agent is told the command was refused and did not run, not to retry it or work around it, and to go on another way
  or report the task blocked. poimo-agent never runs or approves the command, and **the permission mode never changes**;
- it is the same session for poimo: same token, slot, worktree and transcript, and no new `started` or `resumed` event.
  Every check of a start runs again; `session_setup` and the repo's own setup do not. What the refused run left running
  in the worktree is stopped, and a review it wrote is dropped;
- any other ending wins: a stop, a shutdown, a dead token, another MCP server, a failed login, a usage limit, a crash, or
  poimo saying the session has nothing left to do. A shutdown between two runs suspends the session, and the count
  (`refusal_resumes` in its `session.json`) outlives a restart.

If it is refused a third time, the session ends as failed. The reason names the command's programs, only those found in
`PATH` or the worktree and shell builtins, and says its arguments were left out, since they can hold a secret.

A refusal the agent went on after changes nothing. Grok has no field for a refusal, so poimo-agent knows it by its text:
the list is `grokRefusals`, at the top of `internal/session/grok.go`. A command that did not run with any other text ends
the session, and poimo-agent's log has that text (secrets redacted): when it is a refusal, add it to the list.

### Antigravity sessions

poimo-agent runs Antigravity's CLI, `agy`, for code, research and review work: the agent `agy` in a use's settings,
"Antigravity" in poimo. Offers for any other purpose (the coordinator, loops, ops, qa-browser) are declined with the
reason, and so is a use in `plan` mode, where agy runs no tool, not even poimo's.

**Install and sign in** as the user poimo-agent runs as:

```sh
curl -fsSL https://antigravity.google/cli/install.sh | bash   # installs ~/.local/bin/agy
agy login                # agy login --no-browser over SSH or on a machine without a display
agy login --status       # exit 0: signed in
```

`poimo-agent status` shows agy as ready, not installed or not signed in. agy keeps the login in the system keychain or,
when you signed in over SSH, in a file (`~/.gemini/antigravity-cli/antigravity-oauth-token-unified`), which agy reads only
when it believes it runs over SSH: poimo-agent then starts it with `SSH_CONNECTION` set.

agy keeps its settings, MCP servers, plugins and skills in `~/.gemini` and has no variable to move it, and a repo can
bring MCP servers, plugins and hooks in `.agents/` (or `.agent/`, `_agents/`, `_agent/`), which agy loads with no trust
prompt. A session on poimo's work gets none of them. On every start and every resume:

- it runs with a `HOME` of its own in the session's directory (`<profile dir>/sessions/<id>/agy`), removed with it. It
  links every entry of your home but `.gemini` and the `.agents` folders, so git, gh and your tools find their
  configuration, and has a `.gemini` of its own with a copy of your agy login and an `mcp_config.json` that holds only
  `poimo_agent`;
- agy expands no variable in an MCP server's headers, so that `mcp_config.json` holds the session token itself: written
  (0600, in the session's 0700 directory) right before agy starts and removed when it ends;
- it runs with `--no-server`, so no shared agy server outlives it, and a stop ends its whole process tree;
- **a repo that carries agy configuration of its own is refused**: a `mcp_config.json`, `hooks.json` or `plugins/` in
  one of those folders, at any depth and in any letter case (`.Agents` is `.agents` on macOS), ends the session as failed with that reason before any process has the token.
  Skills, rules and workflows there are the repo's instructions, as its `AGENTS.md` and `GEMINI.md` are, and agy reads
  them by itself;
- once agy ended, the MCP servers it loaded are checked (`.gemini/antigravity-cli/mcp/` in its home): any but
  `poimo_agent` fails the session and the machine declines agy work with the reason, which `poimo-agent status` shows,
  until agy is updated, an hour passes or poimo-agent restarts.

**What a session can reach:** what you can from a shell, through agy's built-in tools: shell commands, files, the web,
the browser, subagents. As with the other agents, a command it runs can read your files and the session's environment,
token included. **What it cannot reach through agy:** your own MCP servers, plugins, skills and hooks, and the repo's.

Permission modes:

| Mode | An agy session |
|---|---|
| `auto` | agy's own `--mode auto`, which runs shell commands in its sandbox, plus a `--settings` allow list with only poimo's tools, reading their descriptions in the session's `HOME`, reading the worktree's `.git` file and, in a review, writing the review file; whatever else agy's auto mode would ask about is refused, another server's tools included (see **After a refused command**). On Linux it needs unprivileged user namespaces: where they are restricted (Ubuntu's AppArmor default, `kernel.apparmor_restrict_unprivileged_userns=1`) an `auto` use is declined with that reason. On macOS the sandbox cannot read your home folder (git's and gh's configuration), so committing with your identity, pushing and `gh` may fail: set `full` there in `config.json` (see [Permission modes](#permission-modes)) for work that opens pull requests or posts reviews. |
| `full` | `--dangerously-skip-permissions`: nothing is refused, and agy is not confined. |
| `plan` | Declined. |

agy exits 0 with a successful result even when it refused a tool it needed or never reached poimo, so a run counts as
finished only with a final `result` event that succeeded, did not stop at a refused tool, and at least one call to
poimo's MCP server that worked. A result error that reads as a quota (`RESOURCE_EXHAUSTED`, `429`, "exhausted your capacity"…) is reported
as agy's usage limit, with no reset time. Its live transcript is streamed from `agent.log` (see **Transcripts**); no
token usage is sent for agy. agy runs on its default model.

**Code reviews** start at the pull request's head or not at all, as Grok's, and the verdict is checked against the whole
review shape before it goes to collie. agy reads `AGENTS.md`, `AGENT.md` and `GEMINI.md` (and the `.agents` folders)
by itself, so before agy starts, and again on a resume, every one of them in the worktree, at any depth and in any letter
case, is replaced with the default branch's, whatever the pull request changed: a link is removed without being
followed, a link in the default branch is not written back (its target may be the pull request's), one the pull request
deleted comes back (as an untracked file), and the tracked ones are marked skip-worktree, so git shows no change. agy is
told the pull request's versions are in its diff. A review is not started without the default branch's commit, or when
the pull request puts a link or a file where one of those paths needs a folder: nothing is written outside the
worktree. A run whose MCP server check fails sends no verdict, is not suspended and fails.

### Agent usage limits

An agent that hits its plan's usage limit stops mid-work and can do nothing until the limit resets, so poimo-agent
tells collie instead of reporting what it left (an empty review used to be logged as "the review the agent wrote is not
valid"):

- **codex** (0.172): its rollout ends in a `task_complete` event whose error has `codex_error_info`
  `usage_limit_exceeded`, and it exits 1. The reset time is the latest `resets_at` of the windows at 100% in the last
  `token_count` whose `rate_limits.limit_id` is `codex` (both windows must clear). A session started with the limit
  already hit has no such `token_count`: the reset time is then read from the message's "try again at 7:54 PM" (the
  machine's local time, the next such time) or "try again at Dec 10th, 2026 9:43 AM". Without a rollout, its `--json`
  error "You've hit your usage limit…" tells the limit.
- **Claude Code**: its transcript's API error entry with `error: "rate_limit"` whose text says a limit was hit ("usage
  limit", "hit your limit", "limit reached"). A plain rate limit Claude Code retries is not one. The reset time is read
  only where the text states it in a form Claude Code is known to write (`…|<unix seconds>`, or
  `resets 3pm (America/Buenos_Aires)`); this text is not a stable format across Claude Code versions, so otherwise the
  reset time is unknown. Claude Code's headless `rate_limit_event` (with `resetsAt`) is not available to the
  interactive sessions poimo-agent runs. An interactive session does not exit on a limit: it waits for the reset (or
  shows a dialog), its turn stops (its `StopFailure` hook touches the idle file) and poimo-agent ends it at once
  rather than let it hold its task, whose lease would lapse meanwhile. collie gives the task to another runner;
  pushed commits and the handoff survive, uncommitted work in the worktree does not.

The session's `finished` event then carries `failure: {kind: "usage_limit", agent, message, resets_at}` (`resets_at` in
ISO 8601 UTC, left out when unknown) and the `reason` "codex usage limit reached, resets at 19:54 -03" (or "reset time
unknown"), which the log also says; review.json is not read. Every heartbeat until the reset carries that agent in
`agent_limits`, and collie sends that machine none of that agent's work until then. A limit with no reset time is
reported for 1 hour.

### Agent usage and billing

Before an agent stops on its limit, poimo-agent tells collie where it stands, per agent on this machine, so collie
can move work to the next agent of a purpose: `plan` (inside the plan), `near_limit` (a usage window at 90% or more) or
`on_credit` (past the plan and still running, paid: Claude's extra usage, Codex credits). Every heartbeat carries it
in `agent_usage`, with the billing a session would get now, the plan's windows, `until` (when a near_limit or on_credit
state is expected to lift: the window's reset, or 1 hour later when unknown; it is dropped then, until something tells
again), where it was seen (`session` or `probe`) and when. The last state of each agent is kept in
`agent-usage.json` in the profile dir.

- **Claude Code**: a headless session (coordinator, loop) prints a `rate_limit_event` right after its init event: on
  credit when `isUsingOverage`, near its limit when a window's `utilization` is 0.9 or more. Interactive sessions (the
  other purposes) show none, so poimo-agent runs a cheap probe in the background:
  `claude -p ok --model haiku --tools "" --strict-mcp-config --no-session-persistence --output-format stream-json --verbose`
  in a scratch dir (about $0.0007). It runs from the heartbeat loop when Claude is installed, a binding may run it and
  the last state is older than 30 minutes (so every 30 minutes, also while on credit, to see it lift), at most once in
  that time. It never delays a dispatch: an offer is accepted with the last known state.
- **codex**: the rollout's `token_count` events (`rate_limits.limit_id` `codex`): near its limit when a window's
  `used_percent` is 90 or more, on credit when a window is at 100 and the account has credits (`credits.has_credits`
  or `unlimited`). A `rate_limit_reached_type` ending in `credits_depleted` is a hard limit, reported in
  `agent_limits`. The on-credit shape was inferred: no rollout was sampled while on credit.

A session's `finished` event carries `usage.billing`: `api` when the agent ran on an API key (Claude's
`apiKeySource` or the transcript's `api-request-route` credential is not a login; codex's `$CODEX_HOME/auth.json`
`auth_mode` is `apikey`) or on credit at any point of the session, which bills the whole session as api on purpose;
`subscription` otherwise. An interactive Claude session, whose own output shows no state, is api when the last known
state was on credit at its start or its end. Its `usage` is its transcript's totals (each message once), the same
cumulative totals it reports itself, so collie charges nothing twice.

### Machines on the same account

Usage limits and credit belong to the agent's account, not to the machine, so poimo-agent tells collie which account
each agent is signed in to, as an opaque key. collie then applies a limit or credit state one machine reports to every
machine of the same owner signed in to the same account.

- **What is read**, again on every heartbeat (a person can switch accounts):
  - **Claude Code**: `oauthAccount` from `.claude.json` (in `$CLAUDE_CONFIG_DIR` when set, otherwise in the home
    directory): `accountUuid`, `organizationUuid`, `hasExtraUsageEnabled` and `billingType`. That file holds no tokens.
  - **codex**: only `auth_mode` and `tokens.account_id` from `$CODEX_HOME/auth.json` (default `~/.codex`). That file
    holds credentials: poimo-agent decodes those two fields only and never the tokens.
  - An API-key login (codex `auth_mode` `apikey`, Claude with no `oauthAccount`), no login, or a missing or unreadable
    file (codex with keyring storage) gives that agent no key, and collie keeps its state per machine.
- **The key**: collie's heartbeat answer carries `account_key_salt`, the same for every machine of one owner.
  poimo-agent keeps it in memory and sends `agent_accounts` with each agent's `account_key`: the first 32 hex
  characters of `hex(HMAC-SHA256(salt, input))`, the salt string as sent being the HMAC key, with input
  `claude:<accountUuid>:<organizationUuid>` or `codex:<account_id>`. The email, the raw ids and the tokens never
  leave the machine and are never logged. Until collie sends a salt (an older collie), no key is sent.
- **One probe per account**: when another machine on the same account reported a newer usage state, collie returns it
  in the answer's `account_usage`. poimo-agent takes it as that agent's state, seen by `peer`, when it is newer than
  its own, so the background Claude probe is skipped while it is fresh (30 minutes). The probe is decided after each
  heartbeat's answer, not before; right after a new salt it waits for the next answer, the first one for the keys
  (sent at once). When a heartbeat fails, the cached state alone decides.
- **Switching accounts**: every cached usage state is kept with the account it was seen on (a local fingerprint in
  `agent-usage.json`, a sha256 of the identity that is never sent). Each heartbeat resolves the accounts before it
  reports: a state seen on another account than the agent's current one (or on none) is dropped, also after a
  restart, and so is a usage limit when the agent's account changed. A state cached by an older poimo-agent, which
  tracked no account, is taken as the current account's.

### QA browser and test account

A machine can verify a change in the running app: poimo offers it `verify` tasks (purpose `qa-browser`), and the session
opens the app in a browser, signs in with a test account and sends back its steps and screenshots. It needs the browser
and, for an app with a sign-in, the account:

```sh
poimo-agent browser install
poimo-agent qa set --project shop
```

**The browser** is not your Chrome, unless you [turn that on](#your-own-chrome): `browser install` downloads a pinned Playwright MCP server (`@playwright/mcp`
0.0.88, checked against the hashes in poimo-agent) and only its Chromium headless shell, about 300 MB, into
`<profile dir>/browser`. It needs Node.js 20 or newer with npm. Nothing is downloaded unless you run it, and an install
that fails leaves the browser that was there. After an update of poimo-agent that changes the pinned version, the
browser is `not_installed` until you run it again. To remove it, delete that folder.

poimo-agent starts that browser, opens a page and takes a screenshot (20-second limit): at start, when a QA use appears,
after each QA session, every 30 minutes while it works and every 3 minutes while it does not, apart from the heartbeat.
It also opens it before it accepts each check (10-second limit): if that fails, it declines the offer with the reason and
reports the browser failed at once. With nothing installed
it starts nothing. A last good check older than 45 minutes counts as `checking`. It looks for node every time, in its
`PATH` and then where nvm, fnm, Volta, mise, asdf and Homebrew keep it, so a removed nvm version does not break it.
`status` shows the running agent's last check; `browser check` makes one from your terminal. When it fails, the reason is:

| Reason | What it is |
| --- | --- |
| `not_installed` | Run `poimo-agent browser install`. |
| `node_missing`, `node_too_old` | Install Node.js 20 or newer. |
| `system_libraries_missing` | Linux lacks libraries the browser needs. `browser check` prints Playwright's command that installs them (with sudo). |
| `sandbox_blocked` | The system keeps the browser from making its sandbox, as Ubuntu 23.10 and later do for programs without an AppArmor profile. poimo-agent never turns the sandbox off; see below. |
| `launch_failed`, `timeout` | The browser does not start, or did not open a page in time. |
| `chrome_unavailable` | Only with [your own Chrome](#your-own-chrome): it cannot be used now. |

For `sandbox_blocked`, `browser apparmor` prints a profile like the one Ubuntu ships for Chrome, which lets only this
browser make its sandbox:

```sh
poimo-agent browser apparmor | sudo tee /etc/apparmor.d/poimo-agent-browser >/dev/null
sudo apparmor_parser -r /etc/apparmor.d/poimo-agent-browser
```

**The test account** is one per project, or per codebase with `--codebase`, which wins over the project's. Use an account
made only for tests: its user can show in screenshots. `qa set` asks for the app's address, the user and the password,
which it does not show; from a script, pass the first two as flags and the password on stdin, never as an argument:

```sh
printf %s "$PASSWORD" | poimo-agent qa set --project shop --codebase web --url https://staging.example.com --user qa@example.com
```

`--project` takes the project's slug, the one in its address (`poimo.ai/p/<slug>`), and matches nothing else: an account
stored under the project's display name is never used. After saving, `qa set` compares the project and the codebase with the QA
uses this machine last got from poimo. When none matches, it warns and names the slugs of those uses, and when it knows
no use yet, it says it could not compare. The account is saved either way, so you can store it before you add the use.

It is stored in `<profile dir>/qa.json` (0600), apart from `config.json`. poimo-agent sends none of it to the server as
configuration or state, and neither `status` nor the log shows it; `qa list` shows the address and the user, not the
password. A QA session's prompt has the address, so it shows in its transcript.

A task in poimo can name test accounts of its project. A session whose task names some signs in with those, as poimo's
rules for the task say, and not with the account stored here; it needs none stored here either. It
[makes their passwords itself](#passwords-of-named-accounts) when this machine has none. Every other check uses
the account of this machine. In [your own Chrome](#your-own-chrome) such a task is handed on.

**The use** is a binding with the purpose `qa-browser`, for one codebase or the whole project. It has no folder and needs
no root folders; a `folder` or a permission mode set for it, in poimo or in a pin, is ignored. It takes only checks, and
no other binding takes them. Checks count against `max_concurrency`, the machine's and the binding's. A pin for a
whole-project use must name its `runner_id`.

**The session** runs only with Claude Code (one that has the `dontAsk` permission mode); an offer for another agent is
declined. It is headless, starts in an empty folder (`<profile dir>/sessions/<id>/work`), with no checkout, and is cut
off from your own Claude Code setup like a coordinator. It has:

- poimo's MCP server; poimo decides which of its tools a check may use;
- the QA browser, with nothing kept from one session to the next, and never your Chrome (`--no-chrome`) unless you
  [turned it on](#your-own-chrome);
- `upload_screenshot`, which sends an image from the session's folder to an upload address of the poimo server this
  machine is paired with, and nothing else to nowhere else;
- `Read`, only for its own folder and for the tool results Claude Code saved for it.

It has no shell and cannot write files, but for its screenshots. `poimo-agent qa-mcp`, which the session starts and is
not for you to run, stands between it and the browser: no scripts in pages (`browser_evaluate`,
`browser_run_code_unsafe`, `javascript:` and `data:` addresses), no `file:` addresses, no files named by the agent.

**The password** never reaches the model. The session types the words `QA_USERNAME` and `QA_PASSWORD`, and
`poimo-agent qa-mcp` puts the values in the field itself. They are in no argument, environment variable or file of the
session. `QA_*` variables of poimo-agent's own environment are not passed on.

It gets each value from the running poimo-agent, over a socket in a folder only your user can open. poimo-agent answers
only its own program, run by your user under the process of that session, while the session runs; the same command
started from anywhere else gets nothing. Before each value it hands out, it asks poimo which test accounts the session
holds: when poimo does not answer, or says that the session no longer holds its task, nothing is typed. The socket also
says which Node.js, Playwright and browser to run.

It takes both values out of all the browser answers and out of the text files the session gets (page snapshots, console
logs, text downloads), as they are and as JSON, JavaScript, HTML, addresses or base64 write them; poimo-agent does the
same in the transcript, the log and the reason a session ends with. The browser writes to a private folder that goes away
with the session; a download that is not text is not handed over. A screenshot is refused while the page has the password
in readable text, also out of view. A session with an account cannot copy, cut, paste or drag.

##### What this does not protect from

- The app you test receives the password, and can show it in a form nobody recognises (spelled backwards, a picture of
  it) or for an instant between the two looks at the page around a screenshot. Test your own apps, with accounts made for
  it.
- It protects from a session that misuses poimo-agent, not from a hostile program that runs as your user. Such a program
  can read `qa.json`. On Linux it can also read the passwords of named accounts, in the file or in an unlocked keyring.
  On macOS the keychain refuses it, but it could replace Playwright or Node.js on disk.
- Sites are told apart with a list of hosting services that is as old as this poimo-agent. On a service added later, the
  sites of two customers look like one.
- It relies on private behaviour of the pinned Playwright version. Its browser tests run in CI and must pass before that
  version changes.
- Each machine has its own passwords. When one resets the password of an account, the others find out when theirs no
  longer works, and reset it by email in their turn.
- KWallet has not been tried as the Secret Service.

#### Where the account is typed

An account is typed only on the site of its address, and its password only in a visible password field. A site is the
domain a person registers, with all its subdomains: an account of `https://staging.example.com` is typed on
`login.example.com` too. On shared hosting each name is a site of its own (`shop.vercel.app` is not `other.vercel.app`),
as the [public suffix list](https://publicsuffix.org) says. `localhost` and IP addresses are a site for each host and
port. Pages must be `https`, except on this machine.

An app that signs in on another domain needs that one allowed, once:

```sh
poimo-agent qa allow-site --project shop --site example-login.com
```

Until then the session types nothing there, and hands the check on with the site and this command in its note. `--site`
takes a domain or an address of it; `--remove` takes it back; `qa list` shows the sites and `qa remove` forgets them with
the account. A running session sees the change at once. They are kept in `<profile dir>/qa-sites.json` (0600), apart from
`qa.json`, so that an older poimo-agent does not lose them. Allow only a site you trust with the password: on a sign-in
service that gives its customers subdomains of a domain that is not in the list (`auth0.com`), allowing it allows all of
them.

#### Passwords of named accounts

A project's test accounts have a name in poimo (`owner`). A check whose task names some signs in with them, and this
machine keeps a password for each one. **You do not have to save any**: when there is none for the app, the session signs
up, or resets the password by email, with one that poimo-agent makes and the session never sees.

1. The session opens the app's form and calls `create_password` with the account, the password field and the app's rules,
   such as 16 letters and digits with exactly one slash. poimo-agent draws the password, saves it here, for the site of
   the page that field is in, and answers only the name to type, `OWNER_PASSWORD`. It refuses rules that would let the
   session guess it (fewer than 2^40 passwords, counted exactly) and rules too complex to count.
2. The session types that name, and poimo-agent types the password in its place.
3. Once it signed in, or the app said that the password is wrong, it says so with `password_result`. One that works is kept as the
   account's password there, and the ones before it are dropped. Until then all are kept, since the app may have taken any
   that was typed: a later session tries those, the last first, and then the one that worked before.

A password is never typed on another [site](#where-the-account-is-typed) than the one it was saved for: there, the
session is told that this machine has none. On one site, the password that worked on that exact host goes first. When the
passwords cannot be read, the session makes no new one and hands the check on, with the reason in its note.

You can also save the password of an account that already exists in the app:

```sh
poimo-agent qa set --project shop --account owner --url https://staging.example.com --user owner@example.com
```

It asks for the password, or reads it from stdin. The email must be the account's address in poimo: a password saved with
another one is not typed. The account of the machine, above, stays in `qa.json` as it is.

A password is for the [site](#where-the-account-is-typed) of the address. Two addresses of one site, such as staging and
production, have a password each; setting it again for an address replaces its own. `qa list` shows them, with the user and
whether each can be read, and `qa remove` forgets one: with `--url` when the account has several. With `--url` it forgets only that address's.

They are in this machine's own secret store, chosen the first time and never changed by itself:

| System | Where |
| --- | --- |
| macOS | The login keychain. Only poimo-agent reads them there without asking: a signed release reads what the one before it saved. A build of your own does not read what another build saved. |
| Linux with a Secret Service (tried with gnome-keyring) | The default keyring. The value travels encrypted on the bus. |
| Linux without one | A private file, `<profile dir>/secrets.json` (0600). `qa set` says so. |

`qa store` shows which one it is, and `qa store file` or `qa store keychain` changes it, once no password is left in the old
one. Saved passkeys move with it. `<profile dir>/secret-store.json` (0600) has the choice and the list of accounts, with no password.

poimo-agent never opens a dialog, since nobody may be there to answer. When the store cannot be read it stops, changes
nothing and says why. None of these counts as "no password":

| It says | What to do |
| --- | --- |
| The keychain (or keyring) is locked | Unlock it and try again. On Linux it can stay locked after a login with no password, as over ssh. |
| Locked or not set up, so nothing was chosen | Unlock it, or run `poimo-agent qa store file`. |
| The Secret Service is not running, or there is no login keychain | Start it again. The passwords are still there. |
| This build cannot read passwords saved by another build | Install the signed release, or forget the password with `qa remove` and save it again. |

**On Linux any program that runs as your user can read them**, in the file and in a keyring while it is unlocked. On macOS
another program is refused.

When poimo-agent stops or restarts, a running check ends with that reason and is not resumed: poimo offers it again.

#### Passkeys of named accounts

A session can also sign up and sign in with passkeys, in the separate browser only. It calls `use_passkey` and then presses
the app's own button; poimo-agent answers the prompt in place of the device. The session never sees a key.

| Action | What the next passkey request of that tab gets |
| --- | --- |
| `sign_in` | One saved passkey of the account. |
| `create` | A new one, which is saved as soon as the browser reports it. |
| `cancel` | The error of a person who closes the prompt (`NotAllowedError`). |
| `worked`, `refused` | Nothing: they say what the app did with the last one used. |

- Without a call, a page that asks for a passkey gets none, also when it asks by itself. A call is for one request: it ends
  at the first use, after about 2 minutes, at the next call or when the tab closes. The key is then taken out of the
  browser, and if the browser does not confirm it, poimo-agent closes it.
- A passkey is saved with the exact address (scheme, host and port) of the page, or the frame, that made it. When a page
  has apps of several addresses and the browser does not tell which one it was, it is saved with none. Two apps on
  `localhost:3000` and `localhost:4000` can use each other's, so one made at the page's own address goes first, the newest
  first, and then the others the browser would allow there.
- `refused` leaves that one out on that page for the rest of the session, and the next `sign_in` takes the next one. It
  stays saved. `worked` drops the older ones of the account made at the same address, and none when that is not known.
  Each of the two is about one sign-in, and also ends a request no page used.
- Like passwords, they are only for the accounts the session's task names, and poimo is asked at each call. Unless it
  confirms that the session holds its task, no passkey is made, given or saved. A session that
  names no account can make one for itself, which is never written to disk.
- The keys are in the same store as the passwords, and what is not secret is in `<profile dir>/passkeys.json` (0600).
  `qa list` shows them with their address. `qa remove --project shop --account owner --passkeys` forgets the ones of an
  account, or with `--url` the ones made at that address; without `--passkeys` it forgets the password, as always.

Its limits: a page must be https, or http at `localhost` (not `127.0.0.1`). A new domain needs a new passkey. The app has
to be reloaded after the call if it hides its passkey button or uses autofill, and a pop-up that asks as it opens may not
work. Security keys, and apps that take only some makers' devices (attestation), are not covered.

#### Your own Chrome

Some apps only let you in with a login a test account cannot have. You can let this machine's QA sessions use your own
Chrome instead of the browser above:

```sh
poimo-agent browser chrome on       # shows the warning below and asks you to type yes
poimo-agent browser chrome off
poimo-agent browser chrome status
```

Before you turn it on:

- **Sessions act with your real accounts.** Whatever that Chrome is signed in to, a session can open and use. It is told
  to open only the app it tests, in tabs of its own; that is an instruction, not a barrier.
- A window may appear or take the focus while you work.
- The content of the pages they open passes through Anthropic's bridge, which connects Claude Code to Chrome.
- Chrome must be open, with the Claude extension signed in to the same claude.ai account as Claude Code.
- A session closes its tabs when it ends. One that is stopped midway (a task cancelled, poimo-agent restarted) can leave
  them open: close them yourself.

It is off until you turn it on, and only you can, at a terminal of this machine: it is `confirmed_at` in this profile's
`qa-chrome.json`, a file nothing else writes, and nothing poimo sends (a binding, a dispatch, a heartbeat's answer) is
ever read for it. With that missing, or a file that cannot be read, every QA session starts with `--no-chrome`. A change
needs no restart and applies to the checks poimo-agent takes after it. One it was just taking when you turned it on stays
in the separate browser; one that was about to start in your Chrome when you turned it off ends without starting.

With it on, a QA session has the same limits (no shell, no writing of files) and these differences:

- it starts with `--chrome` and no Playwright. Of Chrome's tools it does not get `javascript_tool`, `select_browser`,
  `switch_browser`, `file_upload`, `upload_image` nor `gif_creator`;
- it gets the app's address but not the test account: it uses the logins that Chrome has, and hands the task on when the
  app asks to sign in;
- it hands on, with that reason, a task that names test accounts of its project: signing in with them would change the
  sign-ins of your Chrome;
- one runs at a time on the machine, for all your profiles; other offers are declined meanwhile;
- `upload_screenshot` also takes the images Chrome saves one folder down (`claude-chrome-screenshots-*/`).

The check of the browser asks Claude Code which browsers it is connected to (`claude --claude-in-chrome-mcp`), with no
model and without opening a tab, on the same schedule and before each offer. It works only when there is exactly one and
it is on this machine: the bridge can also offer your Chrome on another computer. Anything else (Chrome closed, the
extension signed out, two browsers, no answer in time, a Claude Code without that option) is `chrome_unavailable`. It
shows the connection, not that a page can be drawn: a session whose browser does not respond hands the task on.

## Stream a session without pairing: `ship`

A webhook agent (a gateway such as openclaw) that runs Claude Code or Codex for a poimo task can show that session
live on the task, like a poimo-agent session, with no paired machine and no `run`. poimo gives the dispatch a
transcript URL (the `{{transcript_url}}` placeholder of the agent's envelope); `poimo-agent ship` follows the agent's
transcript file and posts it there.

- **Claude Code**: export the URL as `POIMO_TRANSCRIPT_URL` when you launch `claude`, and install the hook once.
  `poimo-agent ship --print-hook` prints the settings:

  ```json
  {"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"poimo-agent ship --hook"}]}]}}
  ```

  Merge it into `~/.claude/settings.json`, or pass it with `claude --settings`. On every SessionStart the hook does
  nothing when `POIMO_TRANSCRIPT_URL` is unset or empty. Otherwise it walks up its process ancestry (it runs under a
  shell) to the `claude` process, starts `poimo-agent ship --file <transcript_path> --pid <claude's pid>` detached,
  and returns at once. It never prints anything, so nothing reaches the agent's context.
- **Codex**, or anything else: start it yourself, e.g.
  `POIMO_TRANSCRIPT_URL=<url> poimo-agent ship --agent codex --file <rollout.jsonl> --pid <codex's pid> &`.

Flags: `--url` (default `$POIMO_TRANSCRIPT_URL`), `--file`, `--agent claude|codex` (default claude), `--pid` (stop
when that process exits), `--idle` (stop after that long with no growth in the file, default 30m), `--from-end` (ship
only what is added from now on; the hook passes it for a resumed Claude session).

- **The URL is the credential.** It is never put on a command line by the hook, never logged and never written to
  disk, and it is redacted from the transcript (with any `cmt_` token). Posts carry no Authorization header.
- **No pairing.** `ship` reads no credentials, settings or profile lock, and works on a machine poimo-agent never
  paired.
- **One shipper per URL.** Its outbox is `<config dir>/poimo-agent/ship/<first 16 hex of sha256(url)>` (the config dir
  as in [profiles](#a-second-instance-profiles)), locked while a ship runs. A second `ship` of the same URL exits 0 at
  once: Claude fires SessionStart again on resume, clear and compact, and poimo renders the same URL every time it
  retries a dispatch to the same agent. On `clear` (a new transcript file) the second run hands the new path to the
  running one, which moves to it.
- **Stopping**: when `--pid` exits, after `--idle`, on SIGTERM or SIGINT, or when poimo refuses the URL (410 once the
  transcript window closed, 404, 401 or 403), it sends a `finished` lifecycle event and what is left within 10s. Batches
  it could not send stay in the outbox; a later `ship` with the same URL sends them.

## Protocol

poimo-agent talks to collie over HTTPS:

- `POST /oauth/device_authorization` with `client_id=poimo-agent`, `name`, `os`, `hostname`, then
  `POST /oauth/token` with `grant_type=urn:ietf:params:oauth:grant-type:device_code` until collie answers
  `{machine_id, machine_token}`. It waits `interval` seconds between polls and 5 more after every `slow_down`.
- `POST /machine/v1/heartbeat` with `Authorization: Bearer <machine_token>` and
  `{version, os, max_concurrency, agents, supported_agents, agent_purposes, running, busy_sessions, agent_auth, agent_limits, roots_count, self_update: {supported, reason}, capabilities: {dispatch_agent, qa_browser, managed_clones}, allowed_agents, permission_modes, agent_usage, agent_accounts, managed_clones, repo_access, clones, browser}` every 30 seconds (backing off up to 5 minutes on
  errors). `supported_agents` (always sent, `["claude","codex","grok","agy"]`) lists the agents this version can run: one in it
  and not in `agents` is not installed here. `agent_purposes` (always sent, `{"agy": ["code", "research", "reviewer"], "grok": ["code", "research", "reviewer"]}`)
  lists the purposes of each agent this version does not run for all of them, by the same rule that declines an offer. `busy_sessions` (`[{session_id, since}]`, always sent, `[]` for none) lists the running sessions whose agent
  stopped its turn while a background command it started still runs (Claude Code's own git helper is not one), since when poimo-agent first saw it; a session
  leaves it when the command ends, when it reaches the 2-hour busy cap or when it ends. `agent_auth`
  (`[{agent, status: "ok"|"failed", message, at}]`, left out until an agent's login is known) is each agent CLI's
  login as poimo-agent last saw it (see **Agent logins**); `at` is when, for failed the latest sign of the failure.
  `agent_limits` (`[{agent, resets_at, message, at}]`, always sent, `[]` for none) lists the agents whose usage limit is
  in force on this machine, with when it resets (ISO 8601 UTC, null when unknown) and when it was seen; an entry drops
  out once `resets_at` passes (see **Agent usage limits**).
  `capabilities` (always sent) says what this poimo-agent supports: `dispatch_agent: true` means it runs the agent a
  dispatch names, so collie may pick any agent of a binding's list; without it collie offers only the primary agent. `managed_clones: true` means it can clone the repositories of the uses that leave it the folder; whether it may is in the field `managed_clones`.
  `allowed_agents` (`[{runner_id, purpose, agents}]`, always sent, `[]` for none) lists each binding × purpose whose
  local `agents` pin leaves out an agent collie configured for it, with the agents this machine will run there; on a
  code binding, research and loops that run on the code agent follow the code pin. collie then names only those.
  `permission_modes` (`[{runner_id, mode: "auto"|"full"|"plan", from: "collie"|"machine"|"pin"}]`, always sent, `[]` for
  none) is the mode a new session of each binding this machine serves runs in, after its local config, and where it comes
  from; `full` never comes from `collie`. Refused, coordinator, loop and QA bindings are left out. A change is sent right after it is applied.
  `agent_usage` (`[{agent, state: "plan"|"near_limit"|"on_credit", billing: "subscription"|"api", windows: [{name,
  used_percent, resets_at}], until, source: "session"|"probe"|"peer", at}]`, always sent, `[]` when nothing is known)
  is each agent's usage state (see **Agent usage and billing**).
  `browser` (`{status: "ok"|"failed"|"checking", reason, engine: "playwright"|"chrome", checked_at}`, always sent) is the QA
  browser as last checked (see **QA browser and test account**): `reason` is null unless it failed, `checked_at`
  (ISO 8601 UTC) null before the first check. It carries no free text, path, app address or account.
  `agent_accounts` (`[{agent, account_key, extra_usage_enabled, billing_type}]`, the last two left out when unknown) is
  the account key of each agent signed in to an account (see **Machines on the same account**). It is sent once
  collie gave an `account_key_salt`, `[]` when no agent has a key; it is left out before that.
  `managed_clones` (`{enabled}`, always sent) is whether `clone_repos` is on, for every owner or for some.
  `repo_access` (`[{codebase_id, repo_full_name, read, push, reason, checked_at}]`) is what this machine can do in the
  repository of each shared codebase, the full list every time (see **Repository access and clones**). `read` and `push` are `yes`, `no`
  or `unknown`; `reason` is empty when both are `yes`, otherwise `off`, `owner_not_allowed`, `no_gh`, `no_gh_login`,
  `no_access`, `read_only`, `archived`, `sso_required`, `network`, `timeout` or `other`. It is left out until poimo-agent has
  the list of codebases, and a repository is missing from it until its first check ends.
  `clones` (`[{codebase_id, repo_full_name, attempt, state: "cloning"|"ready"|"failed", reason, at}]`) is poimo-agent's own
  clone for each codebase with a managed use, the full list every time (see **Repository access and clones**). `attempt` is
  the binding's `clone_attempt`. `ready` is sent only once the clone is finished and served; `failed` is final for its
  attempt, and while poimo-agent tries again by itself it is `cloning` with the reason of the last try. `reason` is one of
  the above, `no_disk` or `interrupted`. A clone the owner's setting does not allow is left out. It never says where the clone
  is, and the field is left out until poimo-agent has looked at its clones after a start.
  `roots_count` is the number of root folders configured, always sent (0 when there are none), so collie can
  tell a machine with no roots from one whose roots hold no matching repo. A 401 means the machine was revoked or its
  token is invalid. collie answers `{bindings_version, codebases_version, update, done_session_ids, stop_sessions, account_key_salt,
  account_usage}`,
  where `update` is `{id, version}` while its owner's update request is in progress (null otherwise),
  `done_session_ids` lists the machine's open sessions collie marked as having nothing left to do (end once idle), and
  `stop_sessions` (`[{session_id, task_id, reason}]`) the open sessions whose task collie cancelled (stop now); collie
  lists each until the session's `finished` event arrives. Either may be missing from an older collie.
  `account_key_salt` (64 hex characters) is what account keys are hashed with, and `account_usage`
  (`[{agent, account_key, state, billing, windows, until, at}]`) the newer usage states other machines reported for
  this machine's account keys; both are missing from an older collie.
- `POST /machine/v1/updates/:id {status, error, from_version, to_version}`: the steps of a self-update (409 means it is
  no longer the machine's current update).
- `GET /machine/v1/codebases` (each with its `repo_full_name` and, after a rename on GitHub, `former_repo_full_names`),
  `PUT /machine/v1/inventory {repos: [{codebase_id, path, source, remote, alternatives: [{path, source, remote}]}]}`
  (`source` is `root`, `claude`, `codex` or `scan`; the keys after `path` are optional for collie),
  `GET /machine/v1/bindings?managed_clones=1` (a managed use has `folder_source: "managed"`, an empty `folder` and
  `clone_attempt`, which goes up when a person asks to try the clone again; each binding's `agents` is purpose → its primary agent, and `agent_order`, when collie
  sends it, purpose → every listed agent in order).
- `wss://<server>/cable` (bearer token, `Origin: <server>`, `MachineChannel`: `dispatch`,
  `{type: "codebases_changed", codebases_version}`, `{type: "update_requested", update_id, version}` and
  `{type: "session_done", session_id}` and `{type: "session_stop", session_id, task_id, reason}` messages; others are
  ignored), with `GET /machine/v1/dispatches?wait=25`
  as the fallback, and `POST /machine/v1/dispatches/:id/ack {accepted, reason, agent}` (`agent`, the agent the session
  starts, only when accepting). A dispatch may carry `agent`, the agent collie chose (see **Which agent a session
  runs**). A coordinate dispatch also carries
  `goal_id` and, optionally, `resume_agent_session` (see **Coordinator**). An ops binding and an ops dispatch carry
  `environment` (left out when blank, and by an older collie; see **Ops**).
- `POST /machine/v1/sessions/:id/token` (renew; 409 means the session is gone),
  `POST /machine/v1/sessions/:id/token/reissue` (a new token for a session resumed after a restart; 409 when collie no
  longer holds it) and `POST /machine/v1/sessions/:id/events` (`started` with the session URL and, for a Claude
  coordinator session, `agent_session_id`, `resumed` and `resume_error`; `finished` with the exit
  code, the `agent` the session ran, its `usage` with `billing` (see **Agent usage and billing**) and, when poimo-agent knows why the session failed, a `reason` and a `failure: {kind: "auth", agent, message}`
  when its agent could not log in or `{kind: "usage_limit", agent, message, resets_at}` when it hit its usage limit, `suspended`, `resumed` with the session URL, `resume_failed` with the reason).
- `GET /machine/v1/sessions/:id/test_accounts`: the test accounts the task of a QA session names, `{accounts: [{id, name,
  address}]}`, only while the session holds it; asked before each password is made, typed or confirmed. A 404 without one
  of collie's error codes is a collie that has no named accounts,
- `POST /machine/v1/sessions/:id/transcript {seq, events}`: a batch of a session's transcript (see **Transcripts**).
  collie answers `{acked_seq}`; a `seq` it already holds is not stored again; 409 `{acked_seq}` means a batch is
  missing (resend from `acked_seq + 1`); 410 means the session takes no more transcript; 404 is another machine's
  session; 413 and 422 refuse the batch (events are bounded and batches cut under the limits, so a refused batch is
  dropped and the next ones are renumbered).

The full contract is in collie's docs.

## License

MIT
