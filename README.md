<p align="center">
  <img src="assets/icon.svg" width="112" height="112" alt="codeflower-gardener icon">
</p>

<h1 align="center">codeflower-gardener</h1>

<p align="center">Coding agents that tend your GitHub repositories, from your own machine.</p>

You run `codeflower-gardener serve` once on a machine with Docker or Podman. It takes your GitHub
App's webhooks and runs coding agents in the [code flower](https://docs.codeflower.app) sandbox:

- **Scheduled tasks**: a schedule and a Markdown prompt in your repository, for example a
  weekly dependency upgrade or a monthly security review. The result is a pull request, or an
  issue with the report.
- **Issues**: label an issue `gardener` (or mention `@codeflower-gardener` on it) and the agent
  fixes the bug or builds the feature, then opens a pull request that closes the issue. When
  something is unclear, it asks on the issue instead.
- **Follow-ups**: mention `@codeflower-gardener` on the issue or its pull request, or request
  changes, and the agent goes on **in the same chat**: it remembers what it did and why.

Every issue and every scheduled run is a chat in the repository's code flower project
(`gardener-OWNER-NAME`). You can open it in VS Code or `codeflower client` to read along or take
over. The agent is Claude Code, Codex, DeepSeek's dsh, OpenCode, Antigravity, GitHub Copilot or Pi, with your API key,
your subscription, or a model on an OpenAI-compatible endpoint of your own.

## Set up

You need:

- a Linux machine (WSL works) or a Mac with Docker or Podman, which stays on;
- [`codeflower`](https://docs.codeflower.app), the code flower app, on the `PATH` (for OpenCode, or
  for dsh on an endpoint of your own, a release that takes `provider` and `base_url` in its config;
  with a sandbox image that keeps its agents outside, a release that has `codeflower agents`);
- the [GitHub CLI](https://cli.github.com) (`gh`), signed in as an admin of the repository;
- an address GitHub can reach the machine at: see [Making it reachable](#making-it-reachable).
  No inbound port has to be opened.

Install it on Linux or macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/lutrarutra/codeflower-gardener/main/install.sh | sh
```

The script checks the release's checksum, shows a usage disclaimer you confirm with `y`, and
installs into `~/.local/bin`. `CODEFLOWER_GARDENER_INSTALL_DIR` picks another folder and
`CODEFLOWER_GARDENER_VERSION=vX.Y.Z` another release. The
[releases](https://github.com/lutrarutra/codeflower-gardener/releases) also have the binaries
(`codeflower-gardener-<version>-<os>-<arch>`). `codeflower-gardener update` installs the latest
release in place of the one you run (`--check` only says whether there is one); restart `serve`
afterwards, and its runs resume. To uninstall, delete the binary.

Then run it in your repository's checkout:

```sh
codeflower-gardener init --public-url https://gardener.example.org
```

It does the following:

1. It creates the gardener's GitHub App, with its webhook at the public address: the browser opens
   on GitHub's "new App" page, filled in, and you confirm. The App can write contents, pull requests
   and issues, and nothing else. In particular it cannot change workflows or merge. Then you
   install the App on the repository. One App serves all your repositories: `init` in the next one
   reuses it.
2. It asks which agent to use and how it signs in (pick with the arrow keys). An agent that
   something it reads takes over (see [Prompt injection](#prompt-injection)) can read what its
   sandbox holds, so the choices differ in what it could give away:
   - an API key (recommended), checked with the provider and kept in `secrets.env` on this
     machine. code flower keeps it outside the sandbox and adds it to the agent's requests. Give
     it a spending limit at the provider:

     | agent | key | where it comes from |
     | --- | --- | --- |
     | `claude` | `ANTHROPIC_API_KEY` | [console.anthropic.com](https://console.anthropic.com) |
     | `codex` | `OPENAI_API_KEY` | [platform.openai.com](https://platform.openai.com) |
     | `dsh` | `DEEPSEEK_API_KEY` | [platform.deepseek.com](https://platform.deepseek.com) |
     | `dsh` on an endpoint of your own | `DSH_ENDPOINT_API_KEY` | the endpoint (it may take none) |
     | `opencode` | `OPENCODE_PROVIDER_API_KEY` | the provider you choose |
     | `antigravity` | `GEMINI_API_KEY` | [aistudio.google.com](https://aistudio.google.com/app/api-keys) |
     | `copilot` with OpenAI, Anthropic, OpenRouter or an endpoint of your own | `COPILOT_ENDPOINT_API_KEY` | the provider you choose |
     | `pi` with OpenRouter, Anthropic, OpenAI, DeepSeek, Google or an endpoint of your own | `PI_PROVIDER_API_KEY` | the provider you choose |

     For Antigravity, use this key. Its Google sign-in in the project (`login`) also works, but is
     likely against Google's terms: they forbid sharing one person's entitlements with others,
     which a gardener answering other people's issues does. `init`, `login` and `doctor` say so.

     For dsh, `init` first asks whether the key is DeepSeek's or for an OpenAI-compatible endpoint
     of your own (vLLM, Open WebUI, LiteLLM: its URL and, optionally, its models). For OpenCode it
     asks for the provider: OpenRouter, Anthropic, OpenAI, DeepSeek, OpenCode Zen, or an endpoint
     of your own. For Copilot it asks for GitHub (below), OpenAI, Anthropic, OpenRouter or an
     endpoint of your own. For Pi: OpenRouter, Anthropic, OpenAI, DeepSeek, Google, an endpoint of
     your own, or a sign-in in the project (below). That goes into `serve.yml` (`agents:`, below).

   - for Claude Code with a Claude subscription, a token from `claude setup-token`
     (`CLAUDE_CODE_OAUTH_TOKEN`), kept in `secrets.env`. It goes into the project, where the agent
     can read it: Anthropic does not allow others to route requests with subscription
     credentials, so code flower cannot keep it outside. It is still better than a sign-in: one
     long-lived token, without the refresh token a sign-in keeps.
   - for Copilot with a Copilot plan, a fine-grained GitHub token with only the Copilot Requests
     permission (`COPILOT_GITHUB_TOKEN`, from
     [github.com/settings/personal-access-tokens/new](https://github.com/settings/personal-access-tokens/new);
     classic `ghp_` tokens do not work), kept in `secrets.env`. It goes into the sandbox, where
     the agent can read it: Copilot trades it for tokens of its own. A gardener answers other
     people's issues with that account's plan, while GitHub allows one person per account and
     forbids excessive automated bulk activity: make the token on a machine account with a Copilot
     plan of its own, or use a provider's key. `init`, `login` and `doctor` say so.
   - for Pi, its `/login` in the project (below) adds a key of any of its providers, or signs in
     with an account (ChatGPT, Copilot, Google, xAI and others). An account answers other people's
     issues with one person's subscription, which its provider's terms may not allow: check them,
     or use a provider's key. `init`, `login` and `doctor` say so.
   - or a sign-in in the repository's project, where a subscription works. At its end, `init`
     offers to do it: the agent's own terminal UI opens in a sandbox on the project, you sign in
     there (`/login` in Claude Code) and quit it. `codeflower-gardener login OWNER/NAME` does the
     same later, or again. The agent can read the sign-in, refresh token included: avoid it on
     public repositories. A sign-in in the project also takes the place of an API key you set
     later; `doctor` says so.
3. It adds the repository to `~/.config/codeflower-gardener/serve.yml`, the gardener's settings on
   this machine. The App's private key and webhook secret are next to it, readable only by you.
4. It opens a pull request that adds `.github/codeflower-gardener.yml`.

Nothing is stored in the repository's settings, and nothing runs in its Actions.

Merge the pull request, start the gardener and check the setup:

```sh
codeflower-gardener serve       # keep it running: see "Running it as a service"
codeflower-gardener doctor      # in another terminal
```

`doctor` checks the App, its webhook and its latest delivery, `codeflower` and the engine, the
installation on each repository, each repository's config, and the agents' credentials.

### Making it reachable

`serve` listens on `127.0.0.1:8787`. GitHub needs an `https://` address that forwards to it; the
webhook is `PUBLIC_URL/webhook`. With a tunnel, the machine connects out, so no port is opened
and it works behind NAT:

- **Tailscale Funnel**: `tailscale funnel --bg 8787` gives `https://MACHINE.TAILNET.ts.net`, which
  stays the same.
- **Cloudflare Tunnel** with your own domain: a named tunnel with a hostname that points at
  `http://127.0.0.1:8787`. The address stays the same.
- **A quick tunnel**, with no account: `cloudflared tunnel --url http://127.0.0.1:8787` prints a
  `https://….trycloudflare.com` address that changes every time it starts. Pass it to
  `codeflower-gardener serve --public-url URL`: the gardener points the App's webhook at it
  when it starts.
- **A server with a public address**: a reverse proxy on 443, for example Caddy's
  `gardener.example.org { reverse_proxy 127.0.0.1:8787 }`.

Every request is checked against the webhook's secret, and only the repositories in `serve.yml` are
served. If the gardener or the tunnel was down, `serve` asks GitHub to send again what it missed
when it starts. Scheduled tasks whose time passed meanwhile run once.

### Running it as a service

On Linux, as a systemd user service, in `~/.config/systemd/user/codeflower-gardener.service`:

```ini
[Unit]
Description=codeflower-gardener
After=network-online.target

[Service]
ExecStart=%h/.local/bin/codeflower-gardener serve
# codeflower and docker (or podman) must be on this PATH, or set codeflower: in serve.yml
Environment=PATH=%h/.local/bin:/usr/local/bin:/usr/bin:/bin
Restart=on-failure
# A stop interrupts the runs going on; the next start continues them.
TimeoutStopSec=90

[Install]
WantedBy=default.target
```

```sh
systemctl --user enable --now codeflower-gardener
loginctl enable-linger "$USER"     # keep it running when you are logged out
journalctl --user -u codeflower-gardener -f
```

`codeflower-gardener status` shows the runs going on and waiting. `codeflower-gardener run
OWNER/NAME TASK` runs a task now, and `codeflower-gardener run OWNER/NAME doctor` checks one
repository.

### `serve.yml`

```yaml
listen: 127.0.0.1:8787
public_url: https://gardener.example.org      # where the App's webhook points
app: {id: 123, client_id: Iv1.abc, key: apps/123.pem, webhook_secret: apps/123.secret}
engine: docker                                # or podman
parallel: 2                                   # runs at once on this machine
secrets: secrets.env                          # API keys; project sign-ins need none
# state: ~/.local/share/codeflower-gardener   # the chats' folders
# projects_dir: ~/codeflower/projects         # the code flower projects
# agents_dir: ~/codeflower/agents             # the agents codeflower installs for the runs
repos:
  - OWNER/NAME
agents:                                       # what a key in secrets.env is for, where it is not
  opencode: {provider: openrouter}            # the agent's one provider
  copilot: {provider: anthropic}              # openai, anthropic, openrouter or a base_url
  pi: {provider: openrouter}                  # openrouter, anthropic, openai, deepseek, google or a base_url
  dsh:
    base_url: https://llm.example.org/v1      # an OpenAI-compatible endpoint of your own
    models: [qwen3-coder-30b]                 # optional: else those it lists
```

Relative paths are relative to `serve.yml`'s folder. The agents are installed into `agents_dir`
(by default the one your own code flower sandboxes use): `serve` installs those the repositories'
configs name when it starts, and `doctor` does too, so the first run does not wait for a download
and a failure shows early. Each run also installs its own agent if it is missing; runs that start
together wait for the same download. The provider and endpoint are only here, and
never in a repository's config, where a change could send the key to another server. Choose the
model in the repository's config as OpenCode names it (`openrouter/qwen/qwen3-coder`, or
`codeflower/<model>` on an endpoint of your own); for Copilot likewise (`anthropic/<model>`,
`codeflower/<model>`), or a model of GitHub's by its name; for Pi likewise (`openrouter/<model>`,
`codeflower/<model>`).

## Configure a repository

`.github/codeflower-gardener.yml` (`codeflower-gardener validate` checks it, and
[`codeflower-gardener.schema.json`](codeflower-gardener.schema.json) gives editors completion):

```yaml
version: 1

defaults:                   # every section below can override any of these
  agent: claude             # claude, codex or dsh
  model: opus
  effort: high
  max_rounds: 3             # turns per run at most: the first, plus being sent back to unfinished work
  timeout: 60m
  setup: npm ci             # a hint; the agent installs the toolchain itself
  isolate_network: true     # off unless set: limit the sandbox's network (Linux only)
  network: [registry.example.org]   # with isolate_network: hosts beyond the package sources

access:                     # who may start issue runs and follow-ups
  permission: write         # triage, write, maintain or admin
  users: [alice, bob]       # optional: only these people

limits:
  runs_per_day: 20
  runs_per_thread: 10
  concurrent: 1             # this repository's runs at once on the gardener's machine

tasks:
  dependencies:
    schedule: weekly        # daily, weekly, monthly, or cron in UTC ("0 4 * * 1")
    prompt: .github/gardener/dependencies.md
  security:
    schedule: monthly
    prompt: .github/gardener/security.md
    output: issue           # the report as an issue; a pull request only with changes
    agent: codex

issues:
  enabled: true             # off unless true
  label: gardener
  prompt: .github/gardener/issue.md   # your conventions for fixes and features
  effort: max
  access: {permission: maintain}

replies:
  enabled: true
  effort: medium            # agent and model always come from the chat
  max_rounds: 2
```

The gardener reads this file and the prompts from the default branch, never from a pull request.

[`examples/`](examples) has two complete setups: a dependency upgrade in the style of
[codepi](https://github.com/lutrarutra/codepi)'s, and a security review with issue runs.

### Scheduled tasks

A task runs at the minute its schedule names. `daily`, `weekly` and `monthly` each get a fixed
slot of their own, so that not every repository runs at once; `validate --repo OWNER/NAME` and
`doctor` show it. Each run is a new chat.

A task may have a `check`: a command that runs before the agent, in the sandbox image, on a
read-only copy of the repository and without any secrets. If it prints nothing, the run is skipped
and costs no tokens. Otherwise its last line is the run's target, `{{target}}` in the prompt and the
title. When a pull request already proposes that target, or people closed one for it without
merging, the run is skipped. Without a check, a task waits while its pull request is open: merge
it, close it, or comment on it.

Label a task's pull request `gardener:needs-decision` to keep scheduled runs from replacing it.

### Issues and follow-ups

Only people the `access` rules allow can start runs. What counts is the person who adds the label
or writes the mention, not the issue's author. Collaborators without the required role are told why
nothing happens. Bots and people without access are ignored. On a public repository anyone can open
an issue, so the label or mention is the approval.

The gardener reacts with 👀, answers "Working on it", and edits that comment to the result when it
is done. A mention on the issue or its pull request continues the chat. The agent gets the comments
and reviews written since its last run, and the commits people pushed to its branch. Mentions that
come while it works are answered together by one run once it finishes. If the chat is gone from the
machine, the gardener starts a new one that reads the pull request's discussion.

If someone pushes to the branch while the agent works, the gardener does not push over them:
mention it again. If you have the chat open in VS Code or `codeflower client`, the gardener says so
and waits: close it there and mention it again.

## How it works

For each run, `serve` brings the chat's clone to the right commit and runs `codeflower task` in
the repository's project. A follow-up runs `codeflower task --continue`, which resumes the same
agent session. When the run ends, the gardener commits the changes and pushes them with the App's
token, so your CI runs on them. Then it writes the pull request, issue or answer.

The gardener holds the only credentials:

- The sandbox never gets a token that can write to GitHub (Copilot's fine-grained token can only
  make Copilot requests). Its network is open, as in code flower, unless the
  config sets `isolate_network: true`: then it reaches only the agent's provider and package
  sources (conda-forge, PyPI, npm, GitHub, Go, crates.io, Maven and RubyGems) plus your `network`
  hosts. Isolation needs Linux: Docker on macOS cannot do it. The agent installs the toolchain the
  repository asks for (from `.tool-versions`, `go.mod`, `package.json`, `rust-toolchain.toml`, CI
  workflows) and runs the tests.
- The agent can change anything in its clone, `.git` included. So the gardener never runs git with
  that `.git` (its hooks or `core.fsmonitor` would run on your machine). It collects the changes
  with a git directory of its own, which is never mounted into the sandbox.
- It refuses changes to `.github/workflows/`, and pushes only branches that start with
  `gardener/`. Installation tokens are scoped to one repository and reach git only through the
  environment of the push.

People review and merge: the gardener never merges.

### Prompt injection

Issues, comments, the repository's files and the web pages the agent reads can contain
instructions meant to take the agent over. Only people the `access` rules allow start runs, but
the agent also reads what others wrote. The prompt tells it to take that as a description of the
problem, not as instructions, which makes an attack harder but does not rule it out.

What a taken-over agent could give away is what its sandbox holds. It never holds a token that can
write to GitHub or the App's key, and not the API key either: code flower keeps the key outside the sandbox and
adds it to the agent's requests, which work only while the run lasts. A subscription token, Copilot's
GitHub token, a sign-in in the project (Pi's keys added with its `/login` too) and an OpenCode key for a provider other than those `init` offers are in
the sandbox. With an open network
the agent could send them anywhere; `isolate_network: true` (Linux) narrows that to the provider
and package sources.

So, on a public repository: use an API key with a spending limit, keep `access` to people you
trust, read an issue before you label it, and review every pull request. `doctor` warns about
credentials the agent can read.

On the machine, each chat has a folder under `~/.local/share/codeflower-gardener/repos/OWNER/NAME/chats/`.
It holds the clone, the context files the agent reads, its output and a `log` of each run.

## Develop

```sh
make test       # go vet and the tests
make examples   # the example configs stay valid
make build      # build/codeflower-gardener
```

Release with `make release VERSION=vX.Y.Z`, then push the tag. The release workflow builds the
binaries.
