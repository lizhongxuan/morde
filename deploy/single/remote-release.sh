#!/usr/bin/env bash
# Run the single-host release workflow from a developer workstation.
set -euo pipefail

HOST="${MORDE_DEPLOY_HOST:-root@120.25.178.93}"
BRANCH="${MORDE_DEPLOY_BRANCH:-release}"
SRC_DIR="${MORDE_DEPLOY_SOURCE_DIR:-/opt/morde-src}"
SSH_PORT="${MORDE_SSH_PORT:-22}"
SSH_KEY="${MORDE_SSH_KEY:-}"
BUILD_JOBS="${MORDE_BUILD_JOBS:-2}"
ACTION="${1:-}"

usage() {
  cat <<'USAGE'
Usage:
  remote-release.sh connect [options]
  remote-release.sh status  [options]
  remote-release.sh pull    [options]
  remote-release.sh build   [--no-fetch] [options]
  remote-release.sh deploy --backup BUNDLE_DIR [--no-fetch] [options]
  remote-release.sh logs [--lines N] [options]

Options:
  --host USER@HOST       SSH target (default: root@120.25.178.93)
  --branch NAME          Git branch (default: release)
  --source-dir PATH      Remote checkout (default: /opt/morde-src)
  --port NUMBER          SSH port (default: 22)
  --identity PATH        SSH private key (default: MORDE_SSH_KEY or ssh-agent)
  --backup PATH          Verified offline backup bundle required by deploy
  --no-fetch             Use the last fetched origin/branch commit; no GitHub request
  --jobs NUMBER          Parallel Go jobs (default: 2)
  --lines NUMBER         Lines for logs (default: 100)

SSH uses a key, ssh-agent, or an interactive terminal password prompt.
Passwords and API keys are never stored here.
USAGE
}

die() {
  echo "remote-release: $*" >&2
  exit 2
}

[[ -n "$ACTION" ]] || { usage >&2; exit 2; }
shift
if [[ "$ACTION" == "-h" || "$ACTION" == "--help" ]]; then
  usage
  exit 0
fi

BACKUP=""
NO_FETCH=0
LINES=100
while (($#)); do
  case "$1" in
    --host) (($# >= 2)) || die "--host needs a value"; HOST="$2"; shift 2 ;;
    --branch) (($# >= 2)) || die "--branch needs a value"; BRANCH="$2"; shift 2 ;;
    --source-dir) (($# >= 2)) || die "--source-dir needs a value"; SRC_DIR="$2"; shift 2 ;;
    --port) (($# >= 2)) || die "--port needs a value"; SSH_PORT="$2"; shift 2 ;;
    --identity) (($# >= 2)) || die "--identity needs a value"; SSH_KEY="$2"; shift 2 ;;
    --backup) (($# >= 2)) || die "--backup needs a value"; BACKUP="$2"; shift 2 ;;
    --no-fetch) NO_FETCH=1; shift ;;
    --jobs) (($# >= 2)) || die "--jobs needs a value"; BUILD_JOBS="$2"; shift 2 ;;
    --lines) (($# >= 2)) || die "--lines needs a value"; LINES="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

[[ "$HOST" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*@[A-Za-z0-9][A-Za-z0-9.-]*$ ]] || die "invalid SSH host"
[[ "$BRANCH" =~ ^[A-Za-z0-9][A-Za-z0-9._/-]*$ && "$BRANCH" != *".."* && "$BRANCH" != *//* && "$BRANCH" != */ ]] \
  || die "invalid branch name"
[[ "$SRC_DIR" =~ ^/[A-Za-z0-9._/-]+$ && "$SRC_DIR" != *".."* && "$SRC_DIR" != */ ]] \
  || die "source directory must be an absolute safe path"
[[ "$SSH_PORT" =~ ^[0-9]{1,5}$ ]] && ((SSH_PORT >= 1 && SSH_PORT <= 65535)) \
  || die "port must be between 1 and 65535"
[[ "$BUILD_JOBS" =~ ^[0-9]{1,2}$ ]] && ((BUILD_JOBS >= 1 && BUILD_JOBS <= 32)) \
  || die "jobs must be between 1 and 32"
[[ "$LINES" =~ ^[0-9]{1,4}$ ]] && ((LINES >= 1 && LINES <= 5000)) \
  || die "lines must be between 1 and 5000"
if [[ -n "$BACKUP" ]]; then
  [[ "$BACKUP" =~ ^/[A-Za-z0-9._/-]+$ && "$BACKUP" != *".."* && "$BACKUP" != */ ]] \
    || die "backup must be an absolute safe path"
fi
case "$ACTION" in
  connect|status|pull|build|deploy|logs) ;;
  *) die "unknown action: $ACTION" ;;
esac
if [[ "$ACTION" == "deploy" && -z "$BACKUP" ]]; then
  die "deploy requires --backup pointing to a verified offline backup bundle"
fi
if [[ "$NO_FETCH" == "1" && "$ACTION" != "build" && "$ACTION" != "deploy" ]]; then
  die "--no-fetch is valid only for build or deploy"
fi

command -v ssh >/dev/null 2>&1 || die "ssh is not installed"
SSH_OPTS=(-p "$SSH_PORT" -o ConnectTimeout=10 \
  -o ServerAliveInterval=15 -o ServerAliveCountMax=3)
if [[ -n "$SSH_KEY" ]]; then
  [[ -r "$SSH_KEY" ]] || die "SSH identity is not readable: $SSH_KEY"
  SSH_OPTS+=(-i "$SSH_KEY")
fi
REMOTE_BACKUP="$BACKUP"
if [[ -z "$REMOTE_BACKUP" ]]; then
  REMOTE_BACKUP="-"
fi

if [[ "$ACTION" == "connect" ]]; then
  exec ssh "${SSH_OPTS[@]}" "$HOST"
fi

ssh "${SSH_OPTS[@]}" "$HOST" bash -s \
  "$ACTION" "$BRANCH" "$SRC_DIR" "$REMOTE_BACKUP" "$LINES" "$BUILD_JOBS" "$NO_FETCH" <<'REMOTE'
set -euo pipefail
action="$1"
branch="$2"
src_dir="$3"
backup_arg="$4"
backup=""
if [[ "$backup_arg" != "-" ]]; then
  backup="$backup_arg"
fi
lines="$5"
jobs="$6"
no_fetch="$7"

if [[ -n "$backup" ]]; then
  safe_tmp_dir=""
  for candidate_tmp_dir in "$(dirname -- "$backup")/.tmp" /var/backups/morde/.tmp; do
    if [[ -d "$candidate_tmp_dir" && ! -L "$candidate_tmp_dir" ]] \
      && [[ "$(stat -c '%u:%a' "$candidate_tmp_dir" 2>/dev/null || true)" == "0:700" ]]; then
      safe_tmp_dir="$candidate_tmp_dir"
      break
    fi
  done
  [[ -n "$safe_tmp_dir" ]] || { echo "No root-owned mode-0700 temporary directory is available for backup verification" >&2; exit 6; }
  TMPDIR="$safe_tmp_dir"
  export TMPDIR
fi

assert_clean_source() {
  cd "$src_dir"
  if ! git diff --quiet || ! git diff --cached --quiet; then
    echo "Refusing to pull: tracked source changes exist in $src_dir" >&2
    exit 3
  fi
}

sync_source() {
  assert_clean_source
  local attempt=1 fetched=0
  while ((attempt <= 2)); do
    printf 'Fetching origin/%s (attempt %s/2, up to 85s)...\n' "$branch" "$attempt"
    if GIT_TERMINAL_PROMPT=0 timeout 85s git -c http.version=HTTP/1.1 \
      -c http.connectTimeout=15 -C "$src_dir" fetch --no-tags --prune origin "$branch"; then
      fetched=1
      break
    fi
    if ((attempt < 2)); then
      echo "GitHub fetch failed; retrying once in 3 seconds..." >&2
      sleep 3
    fi
    ((attempt += 1))
  done
  [[ "$fetched" == "1" ]] || { echo "Unable to fetch origin/$branch after 2 attempts" >&2; exit 5; }
  cd "$src_dir"
  git checkout -B "$branch" "origin/$branch"
  printf 'Source now at %s (%s)\n' "$branch" "$(git rev-parse --short HEAD)"
}

case "$action" in
  status)
    cd "$src_dir"
    printf 'Source: %s\nBranch: %s\nCommit: %s\n' \
      "$src_dir" "$(git branch --show-current)" "$(git rev-parse --short HEAD)"
    git status --short
    printf 'Portal service: '
    systemctl is-active morde-portal.service || true
    printf 'Health: '
    curl -fsS --max-time 5 http://127.0.0.1:7080/healthz || echo unavailable
    printf '\nReadiness: '
    curl -fsS --max-time 5 -o /dev/null -w '%{http_code}\n' \
      http://127.0.0.1:7080/readyz || echo unavailable
    ;;
  pull)
    sync_source
    git status --short
    ;;
  build)
    if [[ "$no_fetch" == "0" ]]; then
      sync_source
    else
      assert_clean_source
      printf 'Using last fetched origin/%s; updater will verify the exact commit.\n' "$branch"
    fi
    GIT_TERMINAL_PROMPT=0 GIT_CONFIG_COUNT=2 \
      GIT_CONFIG_KEY_0=http.version GIT_CONFIG_VALUE_0=HTTP/1.1 \
      GIT_CONFIG_KEY_1=http.connectTimeout GIT_CONFIG_VALUE_1=15 \
      GOFLAGS="-p=$jobs" GOMAXPROCS="$jobs" \
      bash "$src_dir/deploy/single/update.sh" --branch "$branch" --no-fetch --dry-run
    ;;
  deploy)
    if [[ "$no_fetch" == "0" ]]; then
      sync_source
    else
      assert_clean_source
      printf 'Using last fetched origin/%s; updater will verify the exact commit.\n' "$branch"
    fi
    [[ -d "$backup" ]] || { echo "Backup bundle not found: $backup" >&2; exit 4; }
    python3 "$src_dir/deploy/single/backup/backup.py" verify --bundle "$backup"
    GIT_TERMINAL_PROMPT=0 GIT_CONFIG_COUNT=2 \
      GIT_CONFIG_KEY_0=http.version GIT_CONFIG_VALUE_0=HTTP/1.1 \
      GIT_CONFIG_KEY_1=http.connectTimeout GIT_CONFIG_VALUE_1=15 \
      GOFLAGS="-p=$jobs" GOMAXPROCS="$jobs" \
      bash "$src_dir/deploy/single/update.sh" --branch "$branch" --no-fetch
    ;;
  logs)
    journalctl -u morde-portal.service -n "$lines" --no-pager
    ;;
esac
REMOTE
