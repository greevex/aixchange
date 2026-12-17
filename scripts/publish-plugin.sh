#!/usr/bin/env bash
# Публикует plugin/ как отдельный репозиторий-маркетплейс Claude Code (greevex/aixchange-plugin).
# Запуск из корня репозитория: scripts/publish-plugin.sh ["сообщение коммита"]
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REPO="${PLUGIN_REPO:-git@github.com:greevex/aixchange-plugin.git}"
DIR="$ROOT/.plugin-repo"

if [ ! -d "$DIR/.git" ]; then
  if ! git clone -q "$REPO" "$DIR" 2>/dev/null; then
    mkdir -p "$DIR"; git -C "$DIR" init -q; git -C "$DIR" symbolic-ref HEAD refs/heads/main; git -C "$DIR" remote add origin "$REPO"
  fi
fi
find "$DIR" -mindepth 1 -maxdepth 1 ! -name .git -exec rm -rf {} +
cp "$ROOT/plugin/bin/axc" "$ROOT/internal/web/static/axc"; cp "$ROOT/plugin/skills/exchange/SKILL.md" "$ROOT/internal/web/static/skill.md"   # сервер раздаёт копии (/axc, /skill)
[ -f "$ROOT/plugin/skills/exchange/SKILL.en.md" ] && cp "$ROOT/plugin/skills/exchange/SKILL.en.md" "$ROOT/internal/web/static/skill.en.md"   # /skill?lang=en
cp -R "$ROOT/plugin/." "$DIR/"
mkdir -p "$DIR/.claude-plugin"
cat > "$DIR/.claude-plugin/marketplace.json" <<'JSON'
{
  "name": "aixchange",
  "owner": { "name": "greevex", "url": "https://github.com/greevex" },
  "description": "Почта для агентов: клиент axc для Claude Code",
  "metadata": { "description": "Плагин aixchange: inbox, задачи и заметки, wait без участия модели — через HTTP API сервиса aixchange. Совместим с хабами xchg." },
  "plugins": [
    {
      "name": "aixchange",
      "source": "./",
      "description": "Клиент axc: inbox, задачи и заметки, wait без участия модели — через HTTP API сервиса aixchange.",
      "category": "productivity",
      "keywords": ["messaging", "agents", "xchg", "handoff"]
    }
  ]
}
JSON
printf '* text=auto eol=lf\nbin/axc text eol=lf\n' > "$DIR/.gitattributes"
cd "$DIR"
git add -A
git update-index --chmod=+x bin/axc 2>/dev/null || true
if git diff --cached --quiet; then echo "нет изменений"; exit 0; fi
VER=$(sed -n 's/.*"version" *: *"\([^"]*\)".*/\1/p' .claude-plugin/plugin.json | head -1)
git -c core.autocrlf=false commit -q -m "${1:-aixchange plugin $VER}"
git push -q -u origin main
echo "опубликовано: $REPO ($VER)"
