#!/bin/sh
set -eu
umask 077

config_dir="${HARNESS_CONFIG_DIR:-/workspace/config}"
export HARNESS_WORKSPACE_RAM_BASE="${HARNESS_WORKSPACE_RAM_BASE:-${config_dir}}"
export HARNESS_WORKSPACE_DISK_BASE="${HARNESS_WORKSPACE_DISK_BASE:-${config_dir}}"
if [ "${HOME:-}" = "" ]; then
    export HOME="${config_dir}/home"
fi
if ! mkdir -p "${HOME}"; then
    echo "warning: home directory ${HOME} could not be created; persisted CLI auth settings may fail to save." >&2
fi

# Login and task execution must resolve the same persistent credential store.
export CODEX_HOME="${CODEX_HOME:-${HOME}/.codex}"
if ! mkdir -p "${CODEX_HOME}" || [ ! -w "${CODEX_HOME}" ]; then
    echo "error: persistent Codex home is not writable; fix the configuration volume before starting tasks." >&2
    exit 1
fi

if [ ! -w "${config_dir}" ]; then
    echo "warning: config directory ${config_dir} is not writable by uid=$(id -u) gid=$(id -g); persisted onboarding/auth settings may fail to save." >&2
fi

seed_railsmith_codex_skill() {
    if [ "${HOME:-}" = "" ] || ! command -v npm >/dev/null 2>&1; then
        return 0
    fi

    npm_root="$(npm root -g 2>/dev/null || true)"
    if [ "${npm_root}" = "" ]; then
        return 0
    fi

    guide_path="${npm_root}/@moltenbot/railsmith/AGENT_GUIDE.md"
    if [ ! -f "${guide_path}" ]; then
        return 0
    fi

    skill_dir="${CODEX_HOME}/skills/railsmith"
    skill_path="${skill_dir}/SKILL.md"
    if [ -f "${skill_path}" ]; then
        return 0
    fi

    if ! mkdir -p "${skill_dir}"; then
        echo "warning: railsmith Codex skill directory ${skill_dir} could not be created; continuing" >&2
        return 0
    fi

    {
        printf '%s\n' '---'
        printf '%s\n' 'name: railsmith'
        printf '%s\n' 'description: Use Railsmith to create, maintain, validate, or improve AGENTS.md repository instructions and design-pattern guidance.'
        printf '%s\n' '---'
        printf '\n'
        cat "${guide_path}"
    } >"${skill_path}" || {
        echo "warning: railsmith Codex skill ${skill_path} could not be written; continuing" >&2
        return 0
    }
}

seed_railsmith_codex_skill

detect_init_path_from_args() {
    prev=""
    for arg in "$@"; do
        if [ "${prev}" = "--init" ]; then
            printf '%s' "${arg}"
            return
        fi
        case "${arg}" in
            --init=*)
                printf '%s' "${arg#--init=}"
                return
                ;;
        esac
        prev="${arg}"
    done
}

detect_config_path_from_args() {
    prev=""
    for arg in "$@"; do
        if [ "${prev}" = "--config" ]; then
            printf '%s' "${arg}"
            return
        fi
        case "${arg}" in
            --config=*)
                printf '%s' "${arg#--config=}"
                return
                ;;
        esac
        prev="${arg}"
    done
}

read_json_key() {
    json_path="$1"
    keys_csv="$2"
    if [ "${json_path}" = "" ] || [ ! -f "${json_path}" ]; then
        return 0
    fi

    node -e '
const fs = require("node:fs");
const [, jsonPath, keysCSV] = process.argv;
function stripLineComments(data) {
  let out = "";
  let inString = false;
  let escaped = false;
  for (let i = 0; i < data.length; i++) {
    const ch = data[i];
    if (inString) {
      out += ch;
      if (escaped) {
        escaped = false;
        continue;
      }
      if (ch === "\\") {
        escaped = true;
        continue;
      }
      if (ch === "\"") {
        inString = false;
      }
      continue;
    }
    if (ch === "\"") {
      inString = true;
      out += ch;
      continue;
    }
    if (ch === "/" && i + 1 < data.length && data[i + 1] === "/") {
      while (i < data.length && data[i] !== "\n") {
        i++;
      }
      if (i < data.length && data[i] === "\n") {
        out += "\n";
      }
      continue;
    }
    out += ch;
  }
  return out;
}
try {
  const raw = fs.readFileSync(jsonPath, "utf8");
  const cfg = JSON.parse(stripLineComments(raw));
  const keys = String(keysCSV || "")
    .split(",")
    .map((k) => k.trim())
    .filter(Boolean);
  for (const key of keys) {
    const value = cfg[key];
    if (typeof value === "string" && value.trim() !== "") {
      process.stdout.write(value.trim());
      process.exit(0);
    }
  }
} catch (_) {
}
' "${json_path}" "${keys_csv}"
}

init_path="${HARNESS_INIT_CONFIG_PATH:-}"
if [ "${init_path}" = "" ]; then
    init_path="$(detect_init_path_from_args "$@")"
fi
if [ "${init_path}" = "" ]; then
    init_path="${config_dir}/init.json"
fi

config_path="${HARNESS_RUNTIME_CONFIG_PATH:-}"
if [ "${config_path}" = "" ]; then
    config_path="$(detect_config_path_from_args "$@")"
fi
if [ "${config_path}" = "" ]; then
    config_path="${config_dir}/config.json"
fi

if [ "${HARNESS_RUNTIME_CONFIG_PATH:-}" = "" ] && [ "${config_path}" != "" ]; then
    export HARNESS_RUNTIME_CONFIG_PATH="${config_path}"
fi

if [ "${GH_TOKEN:-}" = "" ] && [ "${GITHUB_TOKEN:-}" = "" ]; then
    github_token_from_init="$(read_json_key "${init_path}" "github_token")"
    if [ "${github_token_from_init}" != "" ]; then
        export GITHUB_TOKEN="${github_token_from_init}"
    else
        github_token_from_config="$(read_json_key "${config_path}" "github_token")"
        if [ "${github_token_from_config}" != "" ]; then
            export GITHUB_TOKEN="${github_token_from_config}"
        fi
    fi
fi

if [ "${GH_TOKEN:-}" = "" ]; then
    if [ "${GITHUB_TOKEN:-}" != "" ]; then
        export GH_TOKEN="${GITHUB_TOKEN}"
    fi
fi

if [ "${OPENAI_API_KEY:-}" = "" ]; then
    openai_api_key_from_init="$(read_json_key "${init_path}" "openai_api_key,openaiApiKey,OPENAI_API_KEY")"
    if [ "${openai_api_key_from_init}" != "" ]; then
        export OPENAI_API_KEY="${openai_api_key_from_init}"
    else
        openai_api_key_from_config="$(read_json_key "${config_path}" "openai_api_key,openaiApiKey,OPENAI_API_KEY")"
        if [ "${openai_api_key_from_config}" != "" ]; then
            export OPENAI_API_KEY="${openai_api_key_from_config}"
        fi
    fi
fi

git config --global user.name "${GIT_USER_NAME:-agent00-bot}"
git config --global user.email "${GIT_USER_EMAIL:-agent00-bot@users.noreply.github.com}"

if ! git config --global --get-all url."https://github.com/".insteadOf 2>/dev/null | grep -Fxq "git@github.com:"; then
    git config --global --add url."https://github.com/".insteadOf "git@github.com:"
fi
if ! git config --global --get-all url."https://github.com/".insteadOf 2>/dev/null | grep -Fxq "ssh://git@github.com/"; then
    git config --global --add url."https://github.com/".insteadOf "ssh://git@github.com/"
fi

if [ "${GH_TOKEN:-}" = "" ] && [ "${GITHUB_TOKEN:-}" = "" ]; then
    echo "warning: missing GitHub token: set GITHUB_TOKEN/GH_TOKEN or add github_token to ${config_path} or ${init_path}; continuing so the UI can capture configuration" >&2
else
    if ! gh auth status >/dev/null 2>&1; then
        echo "warning: gh auth status failed; continuing so runtime UI can capture updated GitHub token configuration" >&2
    fi
    if ! gh auth setup-git >/dev/null 2>&1; then
        echo "warning: gh auth setup-git failed; continuing with git fallback configuration" >&2
    fi
fi

if [ "${HARNESS_CODEX_AUTH_MODE:-}" != 'api-key' ] && [ "${OPENAI_API_KEY:-}" != "" ] && command -v codex >/dev/null 2>&1; then
    if ! printf '%s' "${OPENAI_API_KEY}" | codex login --with-api-key >/dev/null 2>&1; then
        echo "warning: codex login with OPENAI_API_KEY failed; continuing" >&2
    fi
fi

if [ "$#" -eq 0 ]; then
    set -- /usr/local/bin/harness
fi

case "$1" in
    harness)
        shift
        set -- /usr/local/bin/harness "$@"
        ;;
    with-config)
        shift
        set -- /usr/local/bin/with-config "$@"
        ;;
esac

if [ "${1#*/}" = "$1" ] && ! command -v "$1" >/dev/null 2>&1; then
    echo "entrypoint error: command not found: $1" >&2
    exit 127
fi

exec "$@"
