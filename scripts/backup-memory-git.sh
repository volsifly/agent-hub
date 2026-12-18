#!/usr/bin/env bash
# 小满记忆与知识库自动 Git 备份脚本（推送到 192.168.27.2 Forgejo）
set -euo pipefail

DATA_DIR="/home/volsifly/AI-WORK-SPACE/agent-hub/data"
REPO_DIR="/home/volsifly/AI-WORK-SPACE/agent-hub/data/.memory-git-repo"
ENV_FILE="$DATA_DIR/.memory-git-env"
if [ -f "$ENV_FILE" ]; then
  # shellcheck disable=SC1090
  source "$ENV_FILE"
fi
REMOTE_URL="${XIAOMAN_MEMORY_GIT_REMOTE:-}"
# 清理代理变量，避免推送内网 192.168.27.2 超时
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY all_proxy ALL_PROXY

mkdir -p "$REPO_DIR"
cd "$REPO_DIR"

if [ ! -d ".git" ]; then
  git init -b main
  git config user.name "Xiaoman Bot"
  git config user.email "xiaoman@local"
fi

if [ -n "$REMOTE_URL" ]; then
  if git remote get-url origin >/dev/null 2>&1; then
    git remote set-url origin "$REMOTE_URL"
  else
    git remote add origin "$REMOTE_URL"
  fi
fi

# 同步核心记忆文件（不包含 sqlite 大文件、临时缓存和敏感凭证）
rsync -a --delete \
  --exclude='.git' \
  --exclude='.memory-git-repo' \
  --exclude='.memory-git-env' \
  --exclude='*.sqlite*' \
  --exclude='*.db' \
  --exclude='mail*.json' \
  --exclude='settings.json' \
  --exclude='dingtalk_bindings.json' \
  --exclude='backup*' \
  --exclude='notebook-backup*' \
  --exclude='notebook.bak*' \
  --exclude='notebook_bak*' \
  --exclude='notebook_backup*' \
  --exclude='media' \
  --exclude='uploads' \
  --exclude='wechat' \
  --exclude='task_runs' \
  --exclude='logs' \
  --exclude='local' \
  --exclude='reports' \
  --exclude='server.log' \
  --exclude='server.pid' \
  --exclude='tmp-*' \
  "$DATA_DIR/" "$REPO_DIR/"

git add -A
if git diff --cached --quiet; then
  echo "记忆无变更，跳过提交"
  exit 0
fi

MSG="${1:-chore(memory): 自动备份小满记忆 $(date '+%Y-%m-%d %H:%M:%S')}"
git commit -m "$MSG"

if git remote get-url origin >/dev/null 2>&1; then
  git push -u origin main
  echo "已提交并推送到远端 Git 仓库"
else
  echo "已在本地提交（未配置远端 origin）"
fi
