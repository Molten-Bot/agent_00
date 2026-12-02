# Docker Runtime Config Mount

`docker-compose.yml` mounts `${AGENT_00_CONFIG_DIR:-./.agent00}` to `/workspace/config`. The image uses `/workspace/config/home` for persistent Codex and Claude authentication. When upgrading an existing installation, set `AGENT_00_CONFIG_DIR` to its current configuration directory before recreating the container, or stop all harness and agent processes sharing that directory and move the whole directory to `.agent00`. Stop older processes before upgrading: session lock filenames have changed, so mixed versions must not share a Codex login concurrently.

Older images stored ordinary task workspaces under `/workspace/agent_00/tasks`.
New images default to `/workspace/config/agent_00/tasks`. Before replacing the
old container, close retained tasks there so the harness can clean up
their checkouts.

To carry retained tasks through the upgrade, preserve the old tasks directory
before removing the old container. Mount it at `/workspace/agent_00/tasks` and
set `HARNESS_WORKSPACE_RAM_BASE=/workspace` in the new container (under
`services.agent_00.environment` in a Compose override). Keep the saved absolute
paths and directory layout so closing those tasks can clean up their checkouts.
Pause new tasks while draining the old root. Once it is empty, remove the temporary
mount and override to use the configuration mount for both workspace bases.

With no config file, the container starts `harness serve` on port 7777. Complete agent and GitHub authorization in the dashboard, or supply `GITHUB_TOKEN` / `GH_TOKEN` and optional `OPENAI_API_KEY` through the environment.

- A `config.json` containing task fields (`repo`, `repos`, `repoUrl`, `prompt`, or `libraryTaskName`) runs once with `harness run --config`.
- A `config.json` containing local runtime preferences starts `harness serve --config`.
- An `init.json` supplies initial local runtime preferences when `config.json` is absent.

Local preferences include `agent_harness`, `agent_command`, `log_level`, and `scheduler`. Existing `dispatcher` settings remain readable and become `scheduler` when settings are saved. Credentials saved during onboarding persist across restarts. Set `HARNESS_UI_LISTEN` to override the container listen address (default `:7777`).

For a single task, copy `run.example.json` to `config.json` inside your config directory and edit it. `run.example.json` documents every field a run config accepts, including `draft` to open the PR as a draft. For the dashboard, leave that file absent or use local runtime preferences. Outside Docker, local preferences use `.agent00/config.json`. For an existing directory, pass `serve --config /path/to/config.json` or set `HARNESS_RUNTIME_CONFIG_PATH`; old locations are no longer discovered automatically.

To re-run a library task on a recurring interval, enable a scheduled workflow
that uses the library task.

For manual bind mounts, use `--user "$(id -u):$(id -g)"` when your host user is not uid/gid 1000 to avoid write-permission failures.
