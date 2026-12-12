# codeflower-gardener

Coding agents that tend a GitHub repository from GitHub Actions, in the
[code flower](https://docs.codeflower.app) sandbox:

- **Scheduled tasks**: a schedule and a Markdown prompt in your repository, for example a
  weekly dependency upgrade or a monthly security review. The result is a pull request, or an
  issue with the report.
- **Issues**: label an issue `gardener` (or mention `@codeflower-gardener` on it) and the agent
  fixes the bug or builds the feature, then opens a pull request that closes the issue. When
  something is unclear, it asks on the issue instead.
- **Follow-ups**: mention `@codeflower-gardener` on its pull request, or request changes, and it
  works on the same branch until you merge or close it.

The agent is Claude Code, Codex or DeepSeek's dsh, with your own credential. Everything runs in
your repository's Actions; nothing is hosted elsewhere.

## Set up

You need the [GitHub CLI](https://cli.github.com) (`gh`), signed in as an admin of the repository,
and a credential for the agent:

| agent | repository secret | where it comes from |
| --- | --- | --- |
| `claude` | `ANTHROPIC_API_KEY` | [console.anthropic.com](https://console.anthropic.com) |
| `claude` | `CLAUDE_CODE_OAUTH_TOKEN` | `claude setup-token`, for a Claude subscription |
| `codex` | `OPENAI_API_KEY` | [platform.openai.com](https://platform.openai.com) |
| `dsh` | `DEEPSEEK_API_KEY` | [platform.deepseek.com](https://platform.deepseek.com) |

Download `codeflower-gardener` from the [releases](https://github.com/lutrarutra/codeflower-gardener/releases)
and run it in your repository's checkout:

```sh
codeflower-gardener init
```

It does the following:

1. It creates the gardener's GitHub App: the browser opens on GitHub's "new App" page, filled in,
   and you confirm. The App can write contents, pull requests and issues, and nothing else. In
   particular it cannot change workflows. Then you install the App on the repository. One App can
   serve all your repositories: `init` in the next one offers to reuse it.
2. It asks which agent to use and for its credential, and checks the credential with the provider.
3. It saves `GARDENER_CLIENT_ID` (a variable), `GARDENER_APP_KEY` and the credential as the
   repository's Actions secrets.
4. It opens a pull request that adds `.github/codeflower-gardener.yml` and
   `.github/workflows/gardener.yml`.

Merge the pull request, then check the setup: **Actions → gardener → Run workflow**, task `doctor`.

<details>
<summary>Setting it up by hand</summary>

1. Create a GitHub App (Settings → Developer settings → GitHub Apps) with the repository
   permissions Contents, Issues and Pull requests set to read and write, and no webhook. Generate
   a private key, and install the App on the repository.
2. In the repository's Settings → Secrets and variables → Actions, add the variable
   `GARDENER_CLIENT_ID` (the App's client ID), the secret `GARDENER_APP_KEY` (the private key
   file's contents), and the agent's credential from the table above.
3. Run `codeflower-gardener init --files-only` and commit the two files to the default branch.

</details>

## Configure

`.github/codeflower-gardener.yml` (`codeflower-gardener validate` checks it, and
[`codeflower-gardener.schema.json`](codeflower-gardener.schema.json) gives editors completion):

```yaml
version: 1

defaults:                   # every section below can override any of these
  agent: claude             # claude, codex or dsh
  model: opus
  effort: high
  max_rounds: 3             # how often the agent is sent back to unfinished work
  timeout: 60m
  setup: npm ci             # a hint; the agent installs the toolchain itself
  network: [registry.example.org]   # hosts beyond the default package sources, or [open]

access:                     # who may start issue runs and follow-ups
  permission: write         # triage, write, maintain or admin
  users: [alice, bob]       # optional: only these people

limits:
  runs_per_day: 20
  runs_per_thread: 10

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
  effort: medium            # agent and model always come from the pull request
  max_rounds: 2
```

[`examples/`](examples) has two complete setups: a dependency upgrade in the style of
[codepi](https://github.com/lutrarutra/codepi)'s, and a security review with issue runs.

### Scheduled tasks

The workflow runs every hour. A task runs in the hour its schedule names. `daily`, `weekly` and
`monthly` each get a fixed slot of their own, so that not every repository runs at once; `validate
--repo OWNER/NAME` and the `doctor` task show it. Run a task now with **Run workflow** and its name.

A task may have a `check`: a command that runs in the repository before the agent, without any
secrets. If it prints nothing, the run is skipped and costs no tokens. Otherwise its last line is the
run's target, `{{target}}` in the prompt and the title. When a pull request already proposes that
target, or people closed one for it without merging, the run is skipped. Without a check, a task
waits while its pull request is open: merge it, close it, or comment on it.

Label a task's pull request `gardener:needs-decision` to keep scheduled runs from replacing it.

### Issues and follow-ups

Only people the `access` rules allow can start runs; what counts is the person who adds the label or
writes the mention, not the issue's author. Collaborators without the required role are told why
nothing happens. Bots and people without access are ignored. On a public repository anyone can open
an issue, so the label or mention is the approval.

The gardener reacts with 👀, answers "Working on it" with a link to the run, and edits that comment
to the result when it is done. Nothing is remembered between runs. Instead, each run gets the
issue, the discussion (including the gardener's earlier summaries), the original task and the
branch's commits, as files the agent reads.

A follow-up uses the agent and model that opened the pull request. If someone pushes to the branch
while the agent works, the gardener does not push over them; mention it again.

## How it works

`.github/workflows/gardener.yml` in your repository calls this repository's
[reusable workflow](.github/workflows/gardener.yml). It runs three jobs:

1. **plan** (no AI): reads the event and the config from the default branch, checks who asked, the
   limits and the agent's credential, and writes a folder per run.
2. **agent** (per run): checks out the code, runs the task's check, and runs the agent with
   `codeflower task` in the code flower sandbox. The job has a read-only token and gives no GitHub
   token to the sandbox. The sandbox's network is limited to the agent's provider and package
   sources: conda-forge, PyPI, npm, GitHub, Go, crates.io, Maven and RubyGems, plus your
   `network` hosts. The agent installs the toolchain the repository asks for (from `.tool-versions`,
   `go.mod`, `package.json`, `rust-toolchain.toml`, CI workflows) and runs the tests.
3. **publish** (no AI, no code from your repository): applies the agent's changes and pushes them
   with the App's token, so your CI runs on them. It refuses changes to `.github/workflows/`, then
   writes the pull request, issue or answer.

The workflow, the config and the prompts always come from the default branch, never from a pull
request. People review and merge: the gardener never merges.

## Develop

```sh
make test       # go vet and the tests
make examples   # the example configs stay valid
make build      # build/codeflower-gardener
```

Release with `make release VERSION=vX.Y.Z`, then push `main` and the tag. The release workflow
builds the binaries and moves the major version tag (`v0`) that repositories call.
