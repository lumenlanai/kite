<p align="center">
  <img src="web/public/favicon.svg" width="72" height="72" alt="Kite logo">
</p>
<h1 align="center">Kite</h1>
<p align="center">
  <a href="LICENSE"><img src=".github/readme/badges/license.svg" alt="Apache-2.0 license"></a>
  <a href="#browser-terminal-and-machine-connectivity"><img src=".github/readme/badges/platforms.svg" alt="Supports Linux, macOS, and Windows"></a>
  <a href="#deployment"><img src=".github/readme/badges/self-hosted.svg" alt="Self-hosted"></a>
  <a href="https://x.com/guanttly"><img src=".github/readme/badges/x.svg" alt="Author on X: @guanttly"></a>
</p>
<p align="center"><a href="README.md">中文</a></p>
<h3 align="center">Browser workspace for long-running local coding agents</h3>
<p align="center">Keep using coding agents like Claude Code and Codex. Each computer connects outbound to your self-hosted server, no public IP needed. Track multi-day work as Actions: one host with several members, easy to resume in a new conversation.</p>
<p align="center">
  <a href="deployments/nginx/README.md"><b>Deploy Kite</b></a> ·
  <a href="#long-running-work-actions"><b>See what it does →</b></a>
</p>
<p align="center">If you'd rather not configure a server, domain, and HTTPS certificate by hand, you can give the <a href="#deployment">deployment guide below</a> to a coding agent you already use (such as Claude Code or Codex), and it will ask for what it needs step by step to get Kite running and connect your computer.</p>
<p align="center">
  <img src=".github/readme/img/overview.en.png" width="100%" alt="The pixel-art office in Kite's Action overview shows a host and five members at their desks, with members working, waiting for a reply, or having submitted their work.">
</p>

If you already use coding agents like Claude Code or Codex, running several sessions across a multi-day task gets messy fast. Context drifts across windows, starting a fresh conversation means explaining the whole backstory again, and checking what actually got done takes manual digging. Kite is a self-hosted tool for managing coding agents across your computers from a browser, built to keep long-running multi-agent work intact, easy to hand off, and verifiable when you wrap up. This repository is the single-user self-hosted edition: one relay, one administrator account, and your own computers.

## Long-running work: Actions

When a job spans multiple sessions or days, you track it as an Action:

<p align="center"><img src=".github/readme/img/hero.en.png" width="100%" alt="A Kite Action conversation on desktop where the host dispatches two members, with a Waiting for you card on mobile in the lower right."></p>
<p align="center"><img src=".github/readme/img/actions.en.png" width="100%" alt="An Action's goal and acceptance criteria opened from the Kite overview, showing progress and notes for each item."></p>
<p align="center"><sub>Open the goal board in the overview to see each acceptance criterion, its progress, and supporting evidence.</sub></p>

- **One host, multiple members**: A host conversation coordinates the Action and dispatches member conversations across your machines to handle pieces in parallel.
- **Append-only dossier**: Goals, specs, task briefs, and member reports live in the Action dossier. Every edit writes a new version while leaving earlier versions untouched. Finalized files require confirmation before being overwritten, and content matching secret patterns is rejected.
- **Acceptance criteria and closure checks**: Define what needs to be true before closing out, complete with progress and evidence links. The host can update status and progress, while adding, editing, or removing criteria goes through a proposal that only takes effect if you approve it. Before ending an Action, Kite checks that every criterion is settled.
- **Running log and review submissions**: Dispatches, reviews, merges, decisions, and member updates append chronologically to an Action log. Members submit deliverables—debug pages, screenshots, designs, PRs, or reports—for review so the host can pass them, send them back for rework, or escalate them to you.
- **Decision cards**: Anything waiting on human judgment (dispatch approvals, criteria changes, review rulings, or direct questions) lands in a single decision queue. If the host changes while a card is still open, your reply is preserved and forwarded to the new host.
- **Resume packs for handoff**: When a host hits context limits, a machine goes offline, or you come back the next day on another machine or with a different agent, the new host starts from an on-demand resume pack. It carries the goal, finalized file index, criteria progress, member roster and deliverables, unmerged PRs, open todos, recent log entries, and the previous host's handoff note.

<p align="center"><img src=".github/readme/img/decisions.en.png" width="100%" alt="A card in Kite's Waiting for you queue with proposed changes to acceptance criteria, context, and buttons to approve or decline."></p>
<p align="center"><sub>Agents send context and options to the Waiting for you list; answer everything in one place.</sub></p>

## Shared MCP tools for agents

Kite exposes Action and session operations as MCP tools (`mcptools/`). The local daemon wires them into running agent sessions, and remote MCP credentials use the same tool definitions.

Agents can create drafts, read and write dossier files, append log entries, dispatch members, submit reviews, fetch resume packs, and raise decision cards right from their terminals. Everything they read and write hits the exact same server-side state shown in the web console. Higher-impact operations—such as starting or closing sessions, overwriting finalized files, or handing off the host—return a preview first and only run after a confirmation token or your approval.

## Browser terminal and machine connectivity

- **Native terminal mirroring**: Opening a session in the browser shows the agent's own terminal UI, streaming raw PTY output through xterm so native slash commands and keybindings keep working.
- **Outbound-only daemon**: Each computer runs `kite-daemon` and connects outbound to your relay. Your machines need no public IP address and no inbound ports.
- **Multiple coding agents**: Kite includes built-in support for a growing set of coding agent CLIs—such as Claude Code, Codex, OpenCode, GitHub Copilot CLI, Qoder, Kimi Code, and DeepSeek Harness (see `wire/vendors.go` for the full list)—alongside custom agent entries. For a subset of them, `lib/agents/catalog.json` also provides checksum-verified, version-pinned installation.
- **Claude Code sign-in**. If the daemon environment contains a non-empty `CLAUDE_CODE_OAUTH_TOKEN`, the daemon reports Claude Code as signed in. The Claude process inherits the variable when you open or resume a session. [Claude Code environment variables](https://code.claude.com/docs/en/env-vars)

<p align="center"><img src=".github/readme/img/newwork.en.png" width="100%" alt="Starting new work in Kite: choose which computer to run on and which coding agent to use."></p>
<p align="center"><sub>When starting a new task, pick which computer to run on and which coding agent to use.</sub></p>

<p align="center"><img src=".github/readme/img/devices.en.png" width="100%" alt="Kite's Devices page listing your computers, their online status, and which coding agents are installed on each."></p>
<p align="center"><sub>The Devices page lists your computers, showing whether each is online and which agents are installed.</sub></p>

## Deployment

If you already use a coding agent like Claude Code or Codex, paste this prompt into it:

```text
Read this guide and help me deploy Kite: https://raw.githubusercontent.com/lumenlanai/kite/main/deployments/agent-setup.md
```

The agent will follow the guide, ask step by step for what you need to provide (such as your server and domain), and set up the server and connect your computer. If you prefer to do it yourself, the manual setup guide is still at [deployments/nginx/README.md](deployments/nginx/README.md).

Self-hosting Kite requires a domain with an HTTPS certificate and nginx. Once the site is configured, you start `kite-relay` and install `kite-daemon` on each computer you want to connect. You also need a MySQL database (version pinned in `deployments/mysql-version`, currently `8.0.13`); the relay creates its tables on first start. Without a database the relay is for development only: computers cannot be connected, and all data is lost on restart.

Before the relay's first start you **must** generate and set two encryption keys, `KITE_RELAY_ENCRYPTION_KEY` and `KITE_RELAY_SECRET_HMAC_KEY` (each is 32 random bytes in base64; run `openssl rand -base64 32` once for each to get two different values). Keys entered on the site are stored encrypted only when both are set; if either is missing they are stored in the database unencrypted. Back up both values somewhere safe: **if they are lost or changed, saved keys can no longer be read** and have to be entered again. New self-hosted installations should also set `KITE_RELAY_OP_PASSWORD_REQUIRED=true` so high-risk actions require the operation password; existing installations keep their current setting. See section 3.3 of [deployments/agent-setup.md](deployments/agent-setup.md).

The Plugins page lists what the plugin directory offers: set `KITE_ADDON_INDEX_URL` on the relay; the default address is the line in [`internal/relay/.env.example`](internal/relay/.env.example). The relay reads the directory and its signature over HTTPS at startup, every 6 hours and when you check for updates, and downloads the plugin package the directory points to when you install or update one. No account data or conversations are sent. You can point it at another directory, or leave it empty to turn it off. A site deployed earlier has to add the setting itself and restart the relay.

Connected computers update themselves: set `KITE_RELAY_DAEMON_VERSION` on the relay to the version to use and `KITE_RELAY_DAEMON_AUTOUPDATE=1`. To update later, change the version and restart the relay; each computer updates when it is idle, with no need to connect it again. Programs you build yourself do not update themselves. See section 4 of [deployments/agent-setup.md](deployments/agent-setup.md).

## Build and test

Go binaries and tests (see `go.mod` for the Go version, currently `1.26.11`):

```bash
go build ./cmd/...
go test ./...
```

Database tests require `KITE_TEST_DB_DSN` pointing to the MySQL version specified in `deployments/mysql-version` (`8.0.13`); when `KITE_TEST_DB_DSN` is unset, those tests are skipped automatically.

Web console (from `web/`):

```bash
cd web
pnpm install
pnpm build
pnpm test:unit
```

## Repository layout

| Directory | Description |
| --- | --- |
| `cmd/` | Three entry points: `kite-relay` (server), `kite-daemon` (per-machine daemon), and `kite-launcher` (supervisor that rolls back `kite-daemon` if a self-update fails) |
| `internal/` | Relay and daemon implementations (`internal/relay`, `internal/daemon`) and shared internal packages |
| `relay/` | Relay startup entry point and public packages for extensions: `relay/cache`, `relay/dbpolicy`, `relay/localauth`, `relay/relaytest`, `relay/schedule` |
| `daemon/` | Daemon startup entry point and public packages for extensions: `daemon/daemontest` |
| `wire/` | Message formats shared by relay, daemon, and web; Go types match `web/src/wire/events.ts` field-for-field |
| `ext/` | Relay extension interfaces |
| `mcptools/` | MCP tools exposed to agents |
| `kit/` | Low-dependency general utility packages |
| `lib/` | Core libraries for storage, release verification, the agent catalog, and related primitives |
| `notify/` | In-app notifications |
| `journey/` | Content-free usage events |
| `contracts/` | Machine-readable contracts and core snapshots; see the README inside the directory for how each file is read |
| `web/` | Web console (Vue 3 + Vite); `web/shared/` holds files shared by the web console and Go code |
| `deployments/` | `nginx/` contains site entry deployment instructions and config; `mysql-version` pins the MySQL version used for testing and deployment |
| `scripts/` | Repository checks (regression guards, dead-code checks, etc.); the regression guards are implemented in `check_guards.py` and `guards/` |
| `tools/` | Build-time tools; `tools/dshbundle` builds and verifies the DeepSeek runtime installer and is used by `.github/workflows/agents-runtime-build.yml` |

In the codebase, `solo` is the name for this single-user self-hosted form—you will see it in filenames, `/solo-auth/` routes, and database table names. `edition` is the umbrella term for deployment forms, and this repository contains only `solo`.

## Contributing

Sign off each commit in your open-source contribution. See the [contribution guide](CONTRIBUTING.md).

Maintainers verify the DCO sign-off on every commit before merging, as described in the [contribution guide](CONTRIBUTING.md).

## License

Kite is licensed under the Apache License, Version 2.0 (Apache-2.0). See `LICENSE` for the full text.
