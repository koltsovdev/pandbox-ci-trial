# Pandbox

[![Release](https://img.shields.io/github/v/release/koltsovdev/pandbox)](https://github.com/koltsovdev/pandbox/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue)](LICENSE)
[![Go 1.26.12+](https://img.shields.io/badge/Go-1.26.12%2B-00ADD8)](go.mod)
[![Docker Compose v2](https://img.shields.io/badge/Docker_Compose-v2-2496ED)](deploy/README.md#install-a-public-release)

**Run Codex and Claude Code on your own server. Check in from your phone, or
come back to the same running terminal in your browser.**

Pandbox is an open-source, self-hosted backend for AI coding agents on Linux
and Docker. Start a sandbox with the tools, services, repository and agent you
choose. Work with the agents from the browser, Telegram, Mattermost or your own
code through the REST API.

[Releases](https://github.com/koltsovdev/pandbox/releases) ·
[Install guide](deploy/README.md#install-a-public-release) ·
[OpenAPI](api/openapi.yaml) · [Security](SECURITY.md)

![A task sent from the browser with a CSV attachment and two delivery ticks, followed by Claude Code’s reply and a file attached to the next draft](docs/images/chat.png)

*Pandbox UI with demo data.*

## Why Pandbox

### True remote

Agents run on a server you keep online, not on a laptop that has to stay
awake. Reach your agents from wherever you are:

| 🌐 Browser | ✈️ Telegram | 💬 Mattermost | 🔌 REST API |
| :-- | :-- | :-- | :-- |
| Send tasks, follow conversations and reopen live terminals | Message your agents from your phone | Talk to agents in Mattermost channels | Create sandboxes and send tasks from your own code |

Close your browser while a terminal agent works and reconnect to the same
live terminal later. You can also write to agents in the browser, including
in conversations started in Telegram or Mattermost. Messages appear as
soon as you send them. One tick means Pandbox accepted the message. Two
mean the agent received it. Attach files with the paperclip, paste them
into the composer or drop them into the conversation.

Pandbox stores its workspace files, saved credentials and session history
on your host. Your agents still talk to the model providers you connect.

### Isolated sandboxes in one click

Describe an environment once as a profile: CLI tools and versions from the mise
registry, plus MongoDB, PostgreSQL, Redis or Playwright Chromium. Pandbox
installs and verifies tool versions in shared volumes and mounts them read-only
in each sandbox. It downloads service images in the background. If a service
cannot start, the workspace still opens and shows the reason. You can retry the
service in the same sandbox.

<table><tr>
<td><img src="docs/images/profile-editor.png" alt="Editing a profile with Codex, Claude Code, Go, Node.js, PostgreSQL and Redis, Pandbox UI with demo data"></td>
<td><img src="docs/images/profiles.png" alt="Profiles with their tool versions and a second profile waiting in the build queue, Pandbox UI with demo data"></td>
</tr></table>

Pick a profile, a GitHub or GitLab repository and an agent, click
**Create sandbox**, and a fresh workspace opens with the profile's tools and
your code checked out.

![The New sandbox dialog with a repository, a profile with Codex, Claude Code, Go, Node.js, PostgreSQL and Redis, and Full access selected, Pandbox UI with demo data](docs/images/new-sandbox.png)

Each workspace runs in its own Docker container with a read-only root
filesystem, restricted capabilities and explicit mounts. You can set CPU and
memory limits. With Full access, the agent can run commands and edit files in
that workspace without the CLI's approval prompts. Keep up to 32 sandboxes,
subject to host resources.

### An agent backend for your own tools

When the browser and chat are not enough, use the REST API. Create a sandbox
from your own client, start Codex or Claude Code, send it a task and stream its
progress. Run commands and read their results with scoped service tokens from
a script, a dashboard or an internal service. An agent is only as good as its
environment: create sandboxes from the same ready profiles you use in the web
UI. See the
[OpenAPI specification](api/openapi.yaml) and the
[conversation guide](docs/conversation-contract.md).

## Quick start

Use native Linux AMD64 or ARM64 with rootful Docker Engine 28+, cgroup v2,
Docker Compose v2 and Buildx. Check the
[host prerequisites](deploy/README.md#install-a-public-release), then replace
`vX.Y.Z` with a published tag.

```sh
bash -c 'v=$1; shift; f=$(mktemp --tmpdir=/tmp) || exit
  cleanup() { rm -f -- "$f"; }; trap cleanup EXIT
  curl -q -fsSL --proto "=https" --proto-redir "=https" -o "$f" \
    "https://github.com/koltsovdev/pandbox/releases/download/$v/install.py" &&
  sudo --preserve-env=DOCKER_CONTEXT python3 -I "$f" --version "$v" "$@"
' -- vX.Y.Z --owner alice --port 8080
```

Open the URL that the installer prints. Sign in with the temporary password
printed by the installer, then set a permanent password. Connect Codex or
Claude in **Integrations**, then use **New sandbox** to pick a profile and
start an agent or a terminal.

## What's inside

- **Codex and Claude Code side by side.** Open each agent and an ordinary
  shell in its own browser tab. All tabs work on the same sandbox files.

  ![A browser terminal showing Go test output next to Codex and Claude Code tabs of the same sandbox, Pandbox UI with demo data](docs/images/workspace.png)

- **Voice input.** Dictate in the conversation composer or an agent terminal
  with your own OpenAI API key. In the composer, **Transcribe** adds the text
  to the draft. **Transcribe & Send** sends the transcript with the draft and
  attachments if the draft is unchanged. If you edit the draft while
  transcribing, the transcript is added for you to review. In Telegram, a
  voice message to the bot is transcribed with the same key: the bot replies
  with the **Transcript** and sends it to the agent as your text message.

- **Telegram and Mattermost bots.** Link your own bot, choose a profile and a
  repository, and talk to an agent from chat. Choose **Pair** when starting a
  session in chat to add an advising peer that reviews the primary agent's
  work.
  In **Settings → Integrations**, each Telegram or Mattermost integration has
  its own **Messages in chats** filters: **Peer**, **Tool calls**,
  **Messages between agents**, and **System notices**.
- **Call HTTP APIs without putting tokens in the sandbox.** Save a token in
  Pandbox and assign the connection to an environment profile. The agent calls
  the API through a local socket, and Pandbox substitutes the token in the
  outgoing request headers.
- **Your own accounts.** Pandbox runs the official Codex and Claude Code CLIs
  under your own accounts. Codex can sign in with your ChatGPT account,
  including an eligible subscription.

## Updates and backups

The first install trusts the bootstrap from the official GitHub release. Its
pinned keys verify the signed manifest, archive and image references. To
update, close active conversations and terminals and finish any running or
queued commands. Then run the saved installer with the version you choose.
It stops the services and copies the installation state (database, encryption
key, settings and the previous release) before it applies the update.
Workspace files, sandbox home directories and service volumes are not in that
copy, so save important work separately. The
[maintenance guide](deploy/README.md#maintain-a-public-installation) covers
rollback and restore.

Pandbox listens on `127.0.0.1` by default. For remote access, choose
`--public-url` (the browser's HTTPS origin) and `--bind-address` when you
install; the installation keeps them. Put your own HTTPS reverse proxy in front
that forwards the original `Host` header and preserves WebSockets and streamed
responses, as in the [nginx and Caddy examples](deploy/ingress/). See the
[public install options](deploy/README.md#install-a-public-release) and
[Security](SECURITY.md).

## Stack

Go services, a React and TypeScript web UI with xterm.js, a Node.js runtime
agent inside each sandbox, MongoDB, and Docker Compose with Buildx.

## Development

Install Go 1.26.12 or newer, Node.js 22.12 or newer, npm, and GNU patch for the
bundled xterm.js changes. Run these commands from the repository root:

```sh
make test
make vet
make api-lint
make build
```

Run the runtime-agent suite with `make agent-test`. See
[Contributing](.github/CONTRIBUTING.md).

## License

Pandbox is released under the [MIT License](LICENSE). The patches include
code from xterm.js under its
[upstream license](runtime-agent/patches/xterm-6.0.0.LICENSE).
