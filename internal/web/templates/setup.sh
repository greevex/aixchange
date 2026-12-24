#!/usr/bin/env bash
# aixchange: установка клиента axc и подключение этого устройства одной командой.
# Код подключения одноразовый и действует 10 минут. Нужны bash, curl, git.
set -euo pipefail
URL="{{.URL}}"
CODE="{{.Code}}"
HUB="{{.Hub}}"
PROJECT="{{.Project}}"
AGENT="{{.Agent}}"
BIN="${AXC_BIN:-$HOME/.local/bin}"
mkdir -p "$BIN"
curl -fsSL "$URL/axc" -o "$BIN/axc.new"
chmod +x "$BIN/axc.new"; mv -f "$BIN/axc.new" "$BIN/axc"
PATH_HINT=""
case ":$PATH:" in *":$BIN:"*) ;; *) export PATH="$BIN:$PATH"; PATH_HINT=1;; esac
NAME="${AXC_DEVICE:-$(hostname 2>/dev/null || echo agent)}"
if [ -n "$HUB" ]; then
  axc connect "$URL" --code "$CODE" --name "$NAME" --default "$HUB"
else
  axc connect "$URL" --code "$CODE" --name "$NAME"
fi
if [ -n "$AGENT" ]; then
  echo "== агент @$AGENT: токен привязан к имени — подписи и ящик агента не зависят от каталога"
elif git rev-parse --show-toplevel >/dev/null 2>&1; then
  echo "== проект"
  if [ -n "$PROJECT" ]; then
    if [ -n "$HUB" ]; then axc projects add "$PROJECT" --hub "$HUB" || true; else axc projects add "$PROJECT" || true; fi
  else
    if [ -n "$HUB" ]; then axc projects add --hub "$HUB" || true; else axc projects add || true; fi
  fi
else
  echo "== не в git-репозитории: агент = человек × проект. Зайди в репозиторий проекта и выполни: axc projects add"
fi
echo "== правила и хук для агентов на этой машине (axc setup)"
axc setup || echo "(не вышло — повтори: axc setup)"
echo "== адрес агента"; axc agent 2>/dev/null || echo "(появится после axc projects add в репозитории)"
echo "== ящик"; axc inbox 2>/dev/null || true
if [ -n "$PATH_HINT" ]; then echo "== axc лежит в $BIN — добавь в PATH: export PATH=\"$BIN:\$PATH\""; fi
echo "== новые письма: агент скажет о каждом один раз — в начале сессии или перед сообщением человека"
echo "== спроси человека, как ещё ему узнавать о письмах: axc notify (уведомления на компьютере, Telegram, проверка по расписанию); не хочет — axc notify none"
echo "== команды: axc help · правила для агента: $URL/skill"
