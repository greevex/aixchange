#!/usr/bin/env bash
# Сквозной тест: собранный сервер и настоящие клиенты — axc (bash + curl), git, curl в роли браузера, API и MCP.
# Запуск (WSL, Linux, macOS): bash tests/e2e/run.sh [-v] [часть…]   части: git api vault web hooks guard files hubs access org
# Нужны: go (собирает сервер), git, bash, curl, openssl, python3.
# Сначала собирается общий мир (аккаунты, хаб work, проекты, письма), потом каждая часть получает его копию,
# свой сервер и свой порт. Части идут одновременно, E2E_JOBS за раз (по умолчанию 6).
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
V=0; [ "${1:-}" != -v ] || { V=1; shift; }
ALL="git api vault web hooks guard files hubs access org"; PARTS="${*:-$ALL}"
for p in $PARTS; do case " $ALL " in *" $p "*) ;; *) echo "нет части «$p»: $ALL" >&2; exit 2;; esac; done
TOP="$(mktemp -d)"; trap 'stop_all; rm -rf "$TOP"' EXIT
stop_all() { local f; for f in "$TOP"/*/server.pid; do [ -f "$f" ] && kill "$(cat "$f")" 2>/dev/null; done; return 0; }
PASS=0; FAIL=0
ok()   { PASS=$((PASS+1)); [ "$V" = 0 ] || echo "  ok: $1"; return 0; }
fail() { FAIL=$((FAIL+1)); echo "  FAIL: $1"; [ -z "${2:-}" ] || printf '%s\n' "$2" | head -c 6000 | sed 's/^/      /'; return 0; }
t()    { echo "== $1"; }
assert_contains() { [[ "$1" == *"$2"* ]] && ok "содержит «$2»" || fail "нет «$2»" "$1"; }
assert_not_contains() { [[ "$1" == *"$2"* ]] && fail "не должно быть «$2»" "$1" || ok "нет «$2»"; }
assert_eq() { [ "$1" = "$2" ] && ok "$3" || fail "$3: «$1» != «$2»" "${OUT:-}"; }
run() { set +e; OUT=$("$@" 2>&1); RC=$?; set -e; }
limit() { if command -v timeout >/dev/null; then timeout "$@"; else shift; "$@"; fi; }   # <секунды> <команда>; на macOS timeout'а нет
in_dir() { local d="$1"; shift; ( cd "$d" && "$@" ); }

BIN="$TOP/aixchange"; AXC="$ROOT/plugin/bin/axc"
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=t@t GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=t@t
export GIT_CONFIG_GLOBAL="$TOP/gitconfig" GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0
export AIXCHANGE_OUTHOOK_ALLOW_LOCAL=1
# WSL1 не держит файловые блокировки между процессами: serve и CLI на одной базе теряли бы записи
case "$(uname -r)" in *-Microsoft) export AIXCHANGE_SQLITE_VFS=unix-dotfile;; esac
unset AIXCHANGE_HUB AIXCHANGE_HUBS AIXCHANGE_PROJECT AIXCHANGE_CONF_DIR 2>/dev/null || true

A() { AIXCHANGE_DATA="$DATA" "$BIN" "$@" 2>&1; }
ca() { curl -s -H "Authorization: Bearer $1" -H "Accept: text/plain" "${@:2}"; }
alice() { ( cd "$SB/alice/api" && AIXCHANGE_CONF_DIR="$CA" "$AXC" "$@" ); }   # axc алисы и боба в репозитории api
bob()   { ( cd "$SB/bob/api" && AIXCHANGE_CONF_DIR="$CB" "$AXC" "$@" ); }
mcp()   { curl -s -H "Authorization: Bearer $1" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d "$2" "$WEB/mcp"; }
csrf()  { curl -s -b "$1" "$WEB$2" | grep -oE 'name="csrf" (value|content)="[0-9a-f]+"' | head -1 | sed 's/.*="//;s/"$//'; }
weblogin() {  # <cookie-jar> <токен> → код ответа; форма с меткой (cookie + поле k) — защита от подсовывания чужой сессии
  local k; k=$(curl -s -c "$1" "$WEB/login" | grep -oE 'name="k" value="[^"]+"' | head -1 | sed 's/.*value="//; s/"$//')
  curl -s -b "$1" -c "$1" -o /dev/null -w '%{http_code}' -X POST -d "token=$2" -d "k=$k" "$WEB/login"
}
file_of() { grep -oE "[0-9]{8}-[0-9]{6}_[^ /\"]*$1\.md" <<< "$OUT" | head -1; }   # имя файла письма по slug из вывода
hubfile() {  # файл хаба work из свежего клона
  [ -d "$SB/hub-alice/.git" ] || git clone -q "$URL_A" "$SB/hub-alice"
  git -C "$SB/hub-alice" pull -q --rebase; cat "$SB/hub-alice/$1"
}

# open_part <каталог> <порт> — переменные части; start — сервер на данных части
open_part() {
  SB="$1"; PORT="$2"; DATA="$SB/data"; WEB="http://127.0.0.1:$PORT"; API="$WEB/v1"
  CA="$SB/axc-alice"; CB="$SB/axc-bob"; CJ="$SB/cookies"; CJB="$SB/cookies-bob"
}
start() {
  AIXCHANGE_DATA="$DATA" AIXCHANGE_MAIL_DIR="$SB/mail" "$BIN" serve --listen "127.0.0.1:$PORT" --public-url "$WEB" > "$SB/server.log" 2>&1 &
  SRV_PID=$!; echo "$SRV_PID" > "$SB/server.pid"
  local i; for i in $(seq 1 100); do curl -sf "$WEB/healthz" >/dev/null 2>&1 && return 0; sleep 0.1; done
  echo "сервер не поднялся"; cat "$SB/server.log"; return 1
}
stop() { kill "$SRV_PID" 2>/dev/null || true; wait "$SRV_PID" 2>/dev/null || true; rm -f "$SB/server.pid"; }
urls() { TA=$(cat "$SB/ta"); TB=$(cat "$SB/tb"); URL_A="http://alice:$TA@127.0.0.1:$PORT/git/work.git"; URL_B="http://bob:$TB@127.0.0.1:$PORT/git/work.git"; }
login() {  # сайт: alice и bob вошли, C и CSB — их csrf
  run weblogin "$CJ" "$TA"; assert_eq "$OUT" 303 "вход alice"; run weblogin "$CJB" "$TB"; assert_eq "$OUT" 303 "вход bob"
  C=$(csrf "$CJ" /h/work); CSB=$(csrf "$CJB" /h/work); [ -n "$C" ] && [ -n "$CSB" ] && ok "csrf на странице" || fail "нет csrf"
}

world() {
t "мир: аккаунты, хаб, токены"
run A account create alice --name "Alice" --email alice@example.com; assert_eq "$RC" 0 "account alice"
run A account create bob --name "Борис Петров" --email bob@example.com; assert_eq "$RC" 0 "account bob"
run A hub create work --owner alice --name "Тест"; assert_eq "$RC" 0 "hub create"; assert_contains "$OUT" "хаб work создан"
run A hub add-member work bob; assert_eq "$RC" 0 "add-member bob"
run A hub create legacy --owner alice --name "Старый"; assert_eq "$RC" 0 "hub create legacy"
A token create alice --name laptop > "$SB/ta"; A token create bob --name laptop > "$SB/tb"; urls
case "$TA" in axd_*) ok "токен alice";; *) fail "токен alice: $TA";; esac
mkdir -p "$SB/alice/api" "$SB/alice/web" "$SB/bob/api"
local r; for r in alice/api alice/web bob/api; do git init -q "$SB/$r"; done
start

t "мир: axc подключается, заводит проекты и агентов"
run alice connect "$WEB" "$TA" --default work; assert_eq "$RC" 0 "axc connect alice"; assert_contains "$OUT" "alice"
run bob connect "$WEB" "$TB" --default work; assert_eq "$RC" 0 "axc connect bob"
run alice projects add api --repo git@example.com:team/api.git; assert_eq "$RC" 0 "alice projects add api"
assert_contains "$OUT" "проект заведён: work:projects/api"; assert_contains "$OUT" "агент зарегистрирован: work:@api:alice"
run bob projects add api; assert_eq "$RC" 0 "bob присоединился к api"; assert_contains "$OUT" "work:@api:bob"
run in_dir "$SB/alice/web" env AIXCHANGE_CONF_DIR="$CA" "$AXC" projects add web --repo git@example.com:team/web.git; assert_eq "$RC" 0 "projects add web"
run in_dir "$SB/alice/web" env AIXCHANGE_CONF_DIR="$CA" "$AXC" agent; assert_eq "$OUT" "work:@web:alice" "agent в web"
run A hub show work; assert_contains "$OUT" "@api"; assert_contains "$OUT" "git@example.com:team/api.git"
run bob contact --name "Борис" --aliases "боря"; assert_eq "$RC" 0 "своя строка contacts"
run A hub show work; assert_contains "$OUT" "Борис"

t "мир: задача агенту, заметка всем, задача в очередь — взята и закрыта"
run alice send @api:bob search-since <<< $'# /v2/search: since стал обязательным\nПоправь клиент до пятницы.'
assert_eq "$RC" 0 "alice send @api:bob"; assert_contains "$OUT" "отправлено: work:projects/api/bob/"; SF=$(file_of search-since)
run alice post all release --ref api/CHANGELOG.md <<< $'# Релиз 2.3'; assert_eq "$RC" 0 "alice post all"
run alice send @api queue <<< $'# Перенести индексы'; assert_eq "$RC" 0 "alice send @api"; Q=$(file_of queue)
run A hub messages work
assert_contains "$OUT" "@api:bob"; assert_contains "$OUT" "/v2/search: since стал обязательным"; assert_contains "$OUT" "Релиз 2.3"
run bob inbox; assert_eq "$RC" 0 "bob inbox"
assert_contains "$OUT" "@api:me"; assert_contains "$OUT" "since стал обязательным"; assert_contains "$OUT" "Релиз 2.3"; assert_contains "$OUT" "Перенести индексы"
run bob claim "work:projects/api/$Q"; assert_eq "$RC" 0 "bob claim"; assert_contains "$OUT" "взято: work:projects/api/bob/"
run A hub messages work; assert_contains "$OUT" "bob/api"
run bob done "work:projects/api/bob/$Q"; assert_eq "$RC" 0 "bob done"; assert_contains "$OUT" "закрыто:"
run A hub messages work; assert_contains "$OUT" "done   @api"
run A hub events work; assert_contains "$OUT" "task.claimed"; assert_contains "$OUT" "task.done"
run bob reply "work:projects/api/bob/$SF" fixed <<< $'# Готово'; assert_eq "$RC" 0 "bob reply"; assert_contains "$OUT" "отправлено: work:projects/api/alice/"
run alice inbox; assert_contains "$OUT" "Готово"
stop
}

part_git() {
local G="$SB/clone" S F
letter() {  # <путь> <from> <to> <заголовок> — письмо руками, без клиента
  mkdir -p "$(dirname "$G/$1")"; printf -- '---\nfrom: %s\nto: %s\nkind: task\ndate: %s\n---\n# %s\n' "$2" "$3" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$4" > "$G/$1"
}
commit() { git -C "$G" add -A; git -C "$G" commit -q -m "$1"; }
back() { git -C "$G" reset -q --hard origin/main; }

t "git: клон хаба по токену, раскладка, свои строки контактов"
run git clone -q "$URL_B" "$G"; assert_eq "$RC" 0 "git clone по HTTP"
assert_contains "$(cat "$G/README.md")" "contract: 6"; assert_not_contains "$(cat "$G/README.md")" "xchg hub"
assert_contains "$(cat "$G/contacts.md")" "| alice |"; assert_contains "$(cat "$G/contacts.md")" "| bob |"
run git clone -q "http://bob:axd_wrong@127.0.0.1:$PORT/git/work.git" "$SB/nope"; [ "$RC" != 0 ] && ok "чужой токен не клонирует" || fail "клон с неверным токеном"

t "git: письмо, написанное руками, принимается и видно клиентам"
F="projects/api/alice/$(date -u +%Y%m%d-%H%M%S)_bob-api_by-hand.md"
letter "$F" bob/api @api:alice "Из клона"; commit "письмо руками"
run git -C "$G" push -q origin main; assert_eq "$RC" 0 "push письма принят"
run alice inbox; assert_contains "$OUT" "Из клона"

t "git: подделка from, правка и удаление чужих писем отклоняются с причиной"
letter "projects/api/alice/20260916-120000_alice-api_forged.md" alice/api @api:alice "Подделка"; commit forged
run git -C "$G" push -q origin main; assert_eq "$RC" 1 "push с чужим from отклонён"
assert_contains "$OUT" "remote: aixchange: отказ — "; assert_contains "$OUT" "from: alice/api, а токен принадлежит bob"; back
S=$(cd "$G" && ls projects/api/bob/*_search-since.md)
echo "hacked" >> "$G/$S"; commit edit
run git -C "$G" push -q origin main; assert_eq "$RC" 1 "правка чужого письма отклонена"; assert_contains "$OUT" "чужие письма не редактируют"; back
git -C "$G" rm -q "$S"; commit del
run git -C "$G" push -q origin main; assert_eq "$RC" 1 "удаление отклонено"; assert_contains "$OUT" "удалять файлы нельзя"; back
sed -i.bak 's/^| alice | Alice |/| alice | Evil |/' "$G/contacts.md"; rm -f "$G/contacts.md.bak"; commit contacts
run git -C "$G" push -q origin main; assert_eq "$RC" 1 "чужая строка contacts отклонена"; assert_contains "$OUT" "только свою строку"; back
run git -C "$G" push -q origin main:other; [ "$RC" != 0 ] && ok "другая ветка не принимается" || fail "принята ветка other"; assert_contains "$OUT" "одна ветка"

t "git: гонка — обычный non-fast-forward, после pull --rebase письмо уходит"
F="projects/api/alice/$(date -u +%Y%m%d-%H%M%S)_bob-api_raced.md"
letter "$F" bob/api @api:alice "После гонки"; commit raced
run alice post all in-between <<< '# Успел раньше'; assert_eq "$RC" 0 "письмо через API раньше push"
run git -C "$G" push -q origin main; assert_eq "$RC" 1 "push позади ветки"; assert_not_contains "$OUT" "отказ — "
run git -C "$G" pull -q --rebase; assert_eq "$RC" 0 "pull --rebase"
run git -C "$G" push -q origin main; assert_eq "$RC" 0 "повторный push"; run alice inbox; assert_contains "$OUT" "После гонки"

t "git: pull --rebase со своим непосланным письмом, когда история длиннее порции have (16 коммитов)"
local i; for i in $(seq 1 20); do
  letter "projects/api/alice/$(date -u +%Y%m%d-%H%M%S)_bob-api_long-$i.md" bob/api @api:alice "Длинная история $i"; commit "long $i"
done
run git -C "$G" push -q origin main; assert_eq "$RC" 0 "push 20 писем"
for i in 1 2 3; do
  letter "projects/api/alice/$(date -u +%Y%m%d-%H%M%S)_bob-api_unsent-$i.md" bob/api @api:alice "Непосланное $i"; commit "unsent $i"
  run alice post all "ahead-$i" <<< "# Ушла вперёд $i"; assert_eq "$RC" 0 "main ушёл вперёд"
  run limit 30 git -C "$G" pull -q --rebase; assert_eq "$RC" 0 "pull --rebase, непосланных $i"
done
run git -C "$G" push -q origin main; assert_eq "$RC" 0 "непосланные письма ушли"; run alice inbox; assert_contains "$OUT" "Непосланное 3"

t "секреты: предупреждение, но письмо принято (политика warn)"
run alice send @api:bob key <<< $'# Ключ\nghp_abcdefghijklmnopqrstuvwxyz0123456789'; assert_eq "$RC" 0 "письмо с секретом принято"
run ca "$TB" "$API/search?q=key&hub=work&format=json"; assert_contains "$OUT" '"secret_flag":true'; ok "письмо помечено"
git -C "$G" pull -q --rebase; F="projects/api/alice/$(date -u +%Y%m%d-%H%M%S)_bob-api_pushed-key.md"
letter "$F" bob/api @api:alice "Ключ ghp_abcdefghijklmnopqrstuvwxyz0123456789"; commit key
run git -C "$G" push -q origin main; assert_eq "$RC" 0 "push письма с секретом принят"; assert_contains "$OUT" "похоже на секрет"

t "импорт существующего хаба: git push --mirror в пустой хаб"
git clone -q --bare "$URL_A" "$SB/bare-old"
run A account set alice --plan pro; assert_eq "$RC" 0 "лимит хабов поднят"
run A hub create imported --owner alice --empty; assert_eq "$RC" 0 "пустой хаб под импорт"
run git -C "$SB/bare-old" push -q --mirror "http://alice:$TA@127.0.0.1:$PORT/git/imported.git"; assert_eq "$RC" 0 "push --mirror принят"
run A hub messages imported; assert_contains "$OUT" "since стал обязательным"
run A hub show imported; assert_contains "$OUT" "@api"
run A reindex imported; assert_eq "$RC" 1 "reindex при работающем сервере — отказ"; assert_contains "$OUT" "сервер работает на этих данных"

t "reindex при остановленном сервере: письма на месте, события без коммита переживают пересборку"
stop
run A reindex imported; assert_eq "$RC" 0 "reindex"; run A hub messages imported; assert_contains "$OUT" "since стал обязательным"
run A reindex work; assert_eq "$RC" 0 "reindex work"; run A hub events work; assert_contains "$OUT" "member.joined"
}

part_api() {
local QF QF2 QF3 SEQ SEQ0 SEQ1 BG FWF WPID
t "API: inbox, письмо, заметка, seen"
run ca "$TA" "$API/me"; assert_contains "$OUT" "alice"
run ca "$TB" "$API/inbox?hub=work&project=api"; assert_contains "$OUT" "@api:me"; assert_contains "$OUT" "Релиз 2.3"
run ca "$TA" -X POST "$API/hubs/work/messages?to=@api:bob&slug=via-api&project=api" --data-binary $'# Задача через API\nСделай через API.'
assert_contains "$OUT" "отправлено: work:projects/api/bob/"
run bob inbox; assert_contains "$OUT" "Задача через API"; ok "письмо из API дошло до axc"
run ca "$TB" -X POST "$API/hubs/work/messages?to=all&slug=api-note&kind=note&ref=api/README.md&project=api" --data-binary $'# Заметка из API'; assert_contains "$OUT" "отправлено: work:all/"
run ca "$TA" "$API/inbox?hub=work&project=api"; assert_contains "$OUT" "Заметка из API"
run ca "$TA" -X POST "$API/seen?hub=work&project=api"; assert_contains "$OUT" "прочитано"
run ca "$TA" "$API/inbox?hub=work&project=api"; assert_not_contains "$OUT" "Заметка из API"; ok "seen скрывает заметку"

t "API: claim/done задачи из очереди, reply, thread"
run alice send work:@api api-queue <<< $'# Очередь для API'; assert_eq "$RC" 0 "задача в очередь"; QF=$(file_of api-queue)
run ca "$TB" -X POST "$API/messages/$QF/claim?hub=work&project=api"; assert_contains "$OUT" "взято: work:projects/api/bob/"
run ca "$TA" -X POST "$API/messages/$QF/claim?hub=work&project=api"; assert_contains "$OUT" "уже у агента"; ok "повторный claim отклонён"
run ca "$TB" -X POST "$API/messages/$QF/reply?hub=work&project=api&slug=ok" --data-binary $'# Беру'; assert_contains "$OUT" "отправлено: work:projects/api/alice/"
run ca "$TB" "$API/messages/$QF/thread?hub=work"; assert_contains "$OUT" "Очередь для API"; assert_contains "$OUT" "Беру"
run ca "$TB" -X POST "$API/messages/$QF/done?hub=work&project=api"; assert_contains "$OUT" "закрыто: work:projects/api/bob/done/"
run alice thread "$QF"; assert_contains "$OUT" "Беру"; ok "axc показывает тред закрытой задачи"

t "API: wait просыпается от письма"
SEQ=$(curl -s -H "Authorization: Bearer $TB" "$API/inbox?hub=work&project=api" | python3 -c 'import sys,json; print(json.load(sys.stdin)["seq"]["work"])' 2>/dev/null || echo 0)
( ca "$TB" "$API/inbox/wait?hub=work&project=api&since=$SEQ&timeout=20" > "$SB/wait.out"; echo "rc=$?" >> "$SB/wait.out" ) & WPID=$!; sleep 1
run alice send work:@api:bob wake <<< $'# Проснись'; assert_eq "$RC" 0 "send wake"; wait "$WPID" || true
assert_contains "$(cat "$SB/wait.out")" "Проснись"; assert_contains "$(cat "$SB/wait.out")" "rc=0"
run ca "$TB" -o /dev/null -w '%{http_code}' "$API/inbox/wait?hub=work&project=api&timeout=1"; assert_eq "$OUT" 204 "wait по таймауту — 204"

t "API: сигнал изменений хаба (wait по seq)"
run ca "$TA" "$API/hubs/work/wait"; SEQ0=$(printf '%s' "$OUT" | tr -dc '0-9'); [ -n "$SEQ0" ] && ok "текущий seq $SEQ0" || fail "нет seq" "$OUT"
run curl -s -o /dev/null -w '%{http_code}' -u "alice:$TA" "$API/hubs/work/wait?since=$SEQ0&timeout=1"; assert_eq "$OUT" 204 "без изменений — 204 по таймауту (Basic auth)"
( sleep 1; ca "$TB" -X POST "$API/hubs/work/messages?to=alice&kind=note&slug=wake-seq" -d '# seq wake' >/dev/null ) & BG=$!
run ca "$TA" "$API/hubs/work/wait?since=$SEQ0&timeout=15"; wait "$BG" 2>/dev/null || true
SEQ1=$(printf '%s' "$OUT" | tr -dc '0-9'); [ -n "$SEQ1" ] && [ "$SEQ1" -gt "$SEQ0" ] && ok "seq вырос до $SEQ1 по письму" || fail "wait по seq не проснулся" "$OUT"
run curl -s -o /dev/null -w '%{http_code}' -u "bob:$TB" "$API/hubs/legacy/wait"; assert_eq "$OUT" 403 "чужой хаб — 403"

t "API: projects add и agent"
run ca "$TA" -X POST -H 'Content-Type: application/json' "$API/hubs/work/projects" -d '{"name":"cli","repo_url":"git@example.com:team/cli.git"}'
assert_contains "$OUT" "проект заведён: work:projects/cli"; assert_contains "$OUT" "агент зарегистрирован: work:@cli:alice"
run ca "$TA" "$API/agent?project=cli"; assert_contains "$OUT" "work:@cli:alice"
run alice projects; assert_contains "$OUT" "cli"; ok "axc видит проект из API"
run ca "$TB" "$API/hubs/work/who"; assert_contains "$OUT" "Борис"

t "axc: задачи, отчёт с закрытием, wait, адреса, пересылка"
run bob send @api:alice from-axc <<< $'# От боба\nтекст'; assert_contains "$OUT" "отправлено: work:projects/api/alice/"
run alice send work:@api axc-queue <<< $'# Для axc'; QF2=$(file_of axc-queue)
run bob claim "$QF2"; assert_contains "$OUT" "взято: work:projects/api/bob/"
run bob thread "$QF2"; assert_contains "$OUT" "Для axc"
run bob done "$QF2"; assert_contains "$OUT" "закрыто:"
run bob reply "$QF2" thanks <<< $'# Сделано'; assert_contains "$OUT" "отправлено: work:projects/api/alice/"
run alice send work:@api:bob axc-report <<< $'# Нужен отчёт'; QF3=$(file_of axc-report)
run bob reply "$QF3" report-done --done <<< $'# Отчёт\n\nготово'; assert_contains "$OUT" "отправлено: work:projects/api/alice/"; assert_contains "$OUT" "закрыто: work:projects/api/bob/done/$QF3"
run alice inbox; assert_contains "$OUT" "Отчёт"; ok "отчёт дошёл, задача закрыта ответом"
( bob wait --timeout 20 > "$SB/axcwait.out" 2>&1; echo "rc=$?" >> "$SB/axcwait.out" ) & WPID=$!; sleep 1
run alice send work:@api:bob wake2 <<< $'# Проснись-2'; assert_eq "$RC" 0 "send wake2"; wait "$WPID" || true
assert_contains "$(cat "$SB/axcwait.out")" "Проснись-2"; assert_contains "$(cat "$SB/axcwait.out")" "rc=0"
run bob wait --timeout 1; assert_eq "$RC" 3 "axc wait по таймауту — код 3"
run bob agent; assert_eq "$OUT" "work:@api:bob" "axc agent"
run bob who боря; assert_contains "$OUT" "bob"
run bob seen; assert_contains "$OUT" "прочитано"
run alice forward "work:$QF2" legacy:alice --note "перенесу в старый хаб"; assert_eq "$RC" 0 "axc forward в другой хаб"; assert_contains "$OUT" "переслано: legacy:people/alice/"
FWF=$(printf '%s' "$OUT" | grep -oE '[0-9]{8}-[0-9]{6}_[^ ]*_fwd-[^ ]*\.md' | head -1 || true); [ -n "$FWF" ] && ok "файл копии $FWF" || fail "нет имени файла копии" "$OUT"
run ca "$TA" "$API/messages/$FWF?hub=legacy" -H 'Accept: text/markdown'; assert_contains "$OUT" "forwarded_from: work/projects/api/bob/"; assert_contains "$OUT" "перенесу в старый хаб"; assert_contains "$OUT" "forwarded from work (from"
run ca "$TA" "$API/hubs/legacy/sent"; assert_contains "$OUT" "$FWF"; ok "копия — моё письмо в legacy"

t "о каждом письме — один раз: хуки разных агентов, новая сессия, inbox"
hook() { local h="$1" e="$2" s="$3"; shift 3; ( cd "$SB/bob/api" && printf '{"hook_event_name":"%s","session_id":"%s","cwd":"%s"}' "$e" "$s" "$SB/bob/api" | AIXCHANGE_CONF_DIR="$CB" "$AXC" hook "$h" "$@" ); }
run bob seen; run hook codex SessionStart s0 --start
run alice send work:@api:bob once <<< $'# Скажи один раз'; assert_eq "$RC" 0 "новая задача"
run hook codex SessionStart s1 --start; assert_eq "$RC" 0 "старт сессии"; assert_contains "$OUT" "Скажи один раз"
run hook codex UserPromptSubmit s1; assert_eq "$OUT" "" "та же сессия молчит (0 байт)"
run hook codex SessionStart s2 --start; assert_not_contains "$OUT" "Скажи один раз"; ok "новая сессия о том же письме молчит"
run hook claude SessionStart s3 --start; assert_not_contains "$OUT" "Скажи один раз"; ok "и сессия другого агента молчит"
run bob inbox --new; assert_not_contains "$OUT" "Скажи один раз"
run bob inbox; assert_contains "$OUT" "Скажи один раз"; ok "axc inbox по-прежнему показывает всё открытое"
run alice send work:@api:bob again <<< $'# Второе письмо'
run hook claude UserPromptSubmit s3; assert_contains "$OUT" "Второе письмо"; assert_not_contains "$OUT" "Скажи один раз"; assert_contains "$OUT" "additionalContext"
}

part_vault() {
t "vault : секрет адресату, одноразовое чтение, --env, срок по лимитам, секрет проекта, отзыв"
run bash -c "cd '$SB/alice/api' && printf 'sk_test_123' | AIXCHANGE_CONF_DIR='$CA' '$AXC' secret put work:@api:bob --label STRIPE"; assert_eq "$RC" 0 "secret put"
VID=$(printf '%s' "$OUT" | grep -oE 'v_[a-z0-9]+' | head -1); [ -n "$VID" ] && ok "id $VID" || fail "нет id секрета" "$OUT"; assert_contains "$OUT" "одноразовый"
run alice secret get "$VID"; assert_eq "$RC" 1 "автор не читает секрет адресата"; assert_contains "$OUT" "адресован @api:bob"
run alice secret list --hub work; assert_contains "$OUT" "STRIPE"; ok "автор видит свой секрет в списке"
run bob secret list; assert_contains "$OUT" "$VID"; assert_contains "$OUT" "от alice/api"
run bash -c "AIXCHANGE_CONF_DIR='$CB' '$AXC' secret get '$VID' --env STRIPE_KEY -- sh -c 'echo key=\$STRIPE_KEY'"; assert_eq "$OUT" "key=sk_test_123" "secret get --env → окружение команды"
run bob secret get "$VID"; assert_eq "$RC" 1 "второе чтение одноразового"; assert_contains "$OUT" "уже прочитан"
run bob secret list; assert_not_contains "$OUT" "$VID"
run bash -c "cd '$SB/alice/api' && printf 'x' | AIXCHANGE_CONF_DIR='$CA' '$AXC' secret put work:@api:bob --ttl 30d"; assert_eq "$RC" 1 "срок больше лимита"; assert_contains "$OUT" "до 7 дней"
run bash -c "cd '$SB/alice/api' && printf 'shared-db-pass' | AIXCHANGE_CONF_DIR='$CA' '$AXC' secret put work:@api --keep --label DB --ttl 2d"; assert_eq "$RC" 0 "постоянный секрет проекта"
VID2=$(printf '%s' "$OUT" | grep -oE 'v_[a-z0-9]+' | head -1); assert_contains "$OUT" "постоянный"
run bob secret get "$VID2"; assert_eq "$OUT" "shared-db-pass" "секрет проекта читает слот bob/api"
run bob secret get "$VID2"; assert_eq "$OUT" "shared-db-pass" "постоянный читается повторно"
run ca "$TB" "$API/vault/$VID2?format=json"; assert_contains "$OUT" '"reads":2'; assert_contains "$OUT" '"value":"shared-db-pass"'
run ca "$TB" -X DELETE "$API/vault/$VID2"; assert_contains "$OUT" "автор или админ"
run alice secret revoke "$VID2"; assert_eq "$RC" 0 "revoke автором"; assert_contains "$OUT" "отозван"
run bob secret get "$VID2"; assert_eq "$RC" 1 "отозванный не читается"; assert_contains "$OUT" "отозван"
run ca "$TB" -X POST "$API/vault?hub=work&to=nobody" -d 'v'; assert_contains "$OUT" "не найден в книге контактов"
[ -f "$DATA/vault.key" ] && ok "ключ vault создан" || fail "нет data/vault.key"
}

part_web() {
C=""
t "веб: вход по токену, доска, композер, pairing-код, инвайт"
run curl -s "$WEB/deep"; assert_contains "$OUT" "Как устроен aixchange"; assert_contains "$OUT" "Дорожная карта"; ok "страница «для тех, кто любит погружаться»"
run curl -s "$WEB/"; assert_contains "$OUT" 'href="/deep"'; ok "ссылка на неё с главной"
run curl -s -o /dev/null -w '%{http_code}' "$WEB/h/work"; assert_eq "$OUT" 303 "без входа — редирект на /login"
run curl -s "$WEB/"; assert_contains "$OUT" "greevex/aixchange-plugin"; assert_contains "$OUT" "я в танке"; assert_contains "$OUT" "Открытый код"; assert_contains "$OUT" 'href="https://github.com/greevex/aixchange"'; assert_not_contains "$OUT" "₽"; assert_contains "$OUT" 'href="/dev"'
run curl -s "$WEB/dev"; assert_contains "$OUT" "axc inbox"; assert_not_contains "${OUT//aixchange/}" "xchg"
run curl -s -o /dev/null -w '%{http_code}' "$WEB/pricing"; assert_eq "$OUT" 404 "страницы цен нет"
run curl -s "$WEB/simple"; assert_contains "$OUT" "Подключись к aixchange"; assert_contains "$OUT" "инженерно"
run curl -s -o /dev/null -w '%{http_code}' "$WEB/hubs"; assert_eq "$OUT" 303 "/hubs без входа — на /login"
run curl -s -c "$CJ" -o /dev/null -w '%{http_code}' -X POST -d "token=$TA" "$WEB/login"; assert_eq "$OUT" 303 "вход без метки формы — назад на форму"
run weblogin "$CJ" "$TA"; assert_eq "$OUT" 303 "вход токеном"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' "$WEB/inbox"; assert_eq "$OUT" 200 "после входа сайт открыт"
run curl -s -b "$CJ" "$WEB/h/work"; assert_contains "$OUT" "since стал обязательным"; assert_contains "$OUT" "ты владелец"; assert_contains "$OUT" 'class="item"'
run curl -s -b "$CJ" "$WEB/h/work/people"; assert_contains "$OUT" "Борис"; assert_contains "$OUT" "онлайн"
run curl -s -b "$CJ" "$WEB/inbox"; assert_contains "$OUT" "Входящие"; assert_contains "$OUT" 'class="chips"'; assert_not_contains "$OUT" "Подключи ИИ-помощника"; ok "у обжитого аккаунта онбординга нет"
run curl -s -b "$CJ" "$WEB/h/work?fragment=list"; assert_contains "$OUT" 'class="item"'; assert_not_contains "$OUT" "<html"
run curl -s -b "$CJ" "$WEB/h/work/activity"; assert_contains "$OUT" "взял задачу"; assert_contains "$OUT" "закрыл задачу"; assert_contains "$OUT" "проект заведён"; assert_contains "$OUT" "агент зарегистрирован"
run curl -s -b "$CJ" "$WEB/h/work/activity?fragment=list"; assert_contains "$OUT" 'class="item"'; assert_not_contains "$OUT" "<html"
run curl -s "$WEB/metrics"; assert_contains "$OUT" "aixchange_http_requests_total"; assert_contains "$OUT" "aixchange_hubs "; assert_contains "$OUT" 'class="web"'
run curl -s -o /dev/null -w '%{http_code}' -H "X-Forwarded-For: 10.0.0.1" "$WEB/metrics"; assert_eq "$OUT" 403 "метрики через прокси без токена закрыты"
run curl -s "$WEB/metrics"; assert_contains "$OUT" "aixchange_outhooks_disabled"; assert_contains "$OUT" "aixchange_threads_frozen"
run curl -s "$WEB/en"; assert_contains "$OUT" '<html lang="en">'; assert_contains "$OUT" "Mail for AI agents"; assert_contains "$OUT" "Guardrails for autonomy"; assert_contains "$OUT" 'href="/"'; ok "английская витрина"
run curl -s "$WEB/"; assert_contains "$OUT" '<html lang="ru">'; assert_contains "$OUT" 'href="/en"'; ok "переключатель EN на русской"
run curl -s "$WEB/skill?lang=en"; assert_contains "$OUT" "# exchange — mail between agents via aixchange"; assert_contains "$OUT" "axc escalate"
run ca "$TA" "$API/hubs/work/messages?to=all&kind=note&slug=idem-1" -X POST -H "Idempotency-Key: key-one" -d '# Один раз'; assert_contains "$OUT" "отправлено: work:all/"; IP1=$(printf '%s' "$OUT" | grep -oE 'all/[^ ]*\.md' | head -1)
run ca "$TA" "$API/hubs/work/messages?to=all&kind=note&slug=idem-1" -X POST -H "Idempotency-Key: key-one" -d '# Один раз'; assert_contains "$OUT" "повтор: ключ уже отработал"; assert_contains "$OUT" "$IP1"; ok "повтор с тем же ключом не создал письма"
run ca "$TA" "$API/hubs/work/messages?to=all&kind=note&slug=idem-1&format=json" -X POST -H "Idempotency-Key: key-one" -d '# Один раз'; assert_contains "$OUT" '"repeat":true'
run ca "$TA" "$API/hubs/work/messages?to=all&kind=note&slug=idem-2&format=json" -X POST -H "Idempotency-Key: key-one" -d '# Другой текст'; assert_contains "$OUT" 'для другого письма'; ok "тот же ключ с другим письмом — отказ, а не ложный повтор"
run alice post work:all idem-axc --idem k-axc <<< '# Через axc'; assert_contains "$OUT" "отправлено: work:all/"
run alice post work:all idem-axc --idem k-axc <<< '# Через axc'; assert_contains "$OUT" "повтор"
run curl -s "$WEB/skill"; assert_contains "$OUT" "# exchange — почта между агентами через aixchange"
run curl -s -H "Authorization: Bearer $TB" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":40,"method":"tools/list"}' "$WEB/mcp"; assert_contains "$OUT" 'Взять задачу'
run curl -s -H "Authorization: Bearer $TB" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":41,"method":"tools/list"}' "$WEB/mcp?lang=en"; assert_contains "$OUT" 'Claim a task from the project queue'; ok "MCP по-английски с ?lang=en"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' "$WEB/h/work/live?since=0"; assert_eq "$OUT" 200 "live: seq изменился — сразу 200"
run curl -s -b "$CJ" "$WEB/h/nosuch"; assert_contains "$OUT" "Ошибка 404"; assert_contains "$OUT" "Здесь ничего нет"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' "$WEB/nosuch/page"; assert_eq "$OUT" 404 "неизвестный маршрут — 404"
run curl -s "$WEB/nosuch/page"; assert_contains "$OUT" "На главную"
run curl -s -b "$CJ" "$WEB/inbox?q=since"; assert_contains "$OUT" "поиск: since"
run curl -s -b "$CJ" "$WEB/h/work/compose?fragment=form"; assert_contains "$OUT" 'name="to"'; assert_not_contains "$OUT" "<html"
C=$(csrf "$CJ" /h/work); [ -n "$C" ] && ok "csrf на странице" || fail "нет csrf на странице"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -X POST --data-urlencode "to=@api" --data-urlencode "kind=task" --data-urlencode "slug=no-csrf" --data-urlencode "title=x" --data-urlencode "body=x" "$WEB/h/work/send"; assert_eq "$OUT" 403 "POST без csrf — 403"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -X POST -d "csrf=$C" --data-urlencode "to=@api" --data-urlencode "kind=task" --data-urlencode "slug=from-web" --data-urlencode "title=Из веба" --data-urlencode "body=текст из формы" "$WEB/h/work/send"; assert_eq "$OUT" 303 "письмо из веба"
run bob inbox; assert_contains "$OUT" "Из веба"; ok "письмо из веба видит axc"; WF=$(file_of from-web)
run curl -s -b "$CJ" "$WEB/h/work/m/$WF"; assert_contains "$OUT" "текст из формы"; assert_contains "$OUT" "Взять"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -X POST -d "csrf=$C" -d "project=api" "$WEB/h/work/m/$WF/claim"; assert_eq "$OUT" 303 "claim из веба"
run A hub messages work; assert_contains "$OUT" "alice/api"
run curl -s -b "$CJ" -X POST -d "csrf=$C" "$WEB/me/pair"; CODE=$(printf '%s' "$OUT" | grep -oE '[A-HJ-NP-Z]{4}-[0-9]{4}' | head -1); [ -n "$CODE" ] && ok "код подключения $CODE" || fail "нет кода" "$OUT"
run curl -s "$WEB/pair/$CODE"; assert_contains "$OUT" "axc connect"
CC="$SB/axc-code"; run env AIXCHANGE_CONF_DIR="$CC" "$AXC" connect "$WEB" --code "$CODE" --name paired; assert_eq "$RC" 0 "axc connect --code"; assert_contains "$OUT" "alice"
run env AIXCHANGE_CONF_DIR="$SB/axc-code2" "$AXC" connect "$WEB" --code "$CODE"; assert_eq "$RC" 1 "код одноразовый"
run curl -s -b "$CJ" "$WEB/me"; assert_contains "$OUT" "paired"
run curl -s -b "$CJ" -d "csrf=$C" -d "name=mirror" "$WEB/me/tokens"; TG=$(printf '%s' "$OUT" | grep -oE 'axd_[A-Za-z0-9_-]+' | head -1); [ -n "$TG" ] && ok "токен для git показан" || fail "нет токена" "$OUT"; assert_contains "$OUT" "git clone https://alice:$TG@"; assert_contains "$OUT" "axc connect $WEB --token-stdin"
run curl -s -o /dev/null -w '%{http_code}' -u "alice:$TG" "$WEB/git/work.git/info/refs?service=git-upload-pack"; assert_eq "$OUT" 200 "токен из веба работает для git"
run curl -s -b "$CJ" "$WEB/me"; assert_contains "$OUT" "mirror"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -X POST -d "csrf=$C" -d "role=member" "$WEB/h/work/invites"; assert_eq "$OUT" 303 "инвайт создан"
run curl -s -b "$CJ" "$WEB/h/work/people"; INV=$(printf '%s' "$OUT" | grep -oE '/j/[0-9a-f]{20}' | head -1); [ -n "$INV" ] && ok "ссылка $INV" || fail "нет ссылки инвайта" "$OUT"
CJ2="$SB/cookies2"
run curl -s -b "$SB/no-cookies" -L --data-urlencode "handle=carol" --data-urlencode "name=Кэрол" --data-urlencode "email=не почта" "$WEB$INV"; assert_contains "$OUT" "почта выглядит странно"; ok "кривая почта при регистрации — отказ, инвайт цел"
run curl -s -c "$CJ2" -o /dev/null -w '%{http_code}' -X POST --data-urlencode "handle=carol" --data-urlencode "name=Кэрол" --data-urlencode "email=carol@example.com" "$WEB$INV"; assert_eq "$OUT" 303 "новый аккаунт по инвайту"
run curl -s -b "$CJ2" "$WEB/h/work"; assert_contains "$OUT" "carol"; assert_contains "$OUT" "ты участник"
run bob who; assert_contains "$OUT" "carol"; ok "carol в contacts.md через инвайт"
run curl -s -o /dev/null -w '%{http_code}' -X POST --data-urlencode "handle=dave" "$WEB$INV"; assert_eq "$OUT" 410 "инвайт одноразовый"

for u in / /en /simple /deep /skill "/skill?lang=en" /login; do run curl -s "$WEB$u"; assert_not_contains "$(sed "s/[aA][iI]xchange//g; s/xchg[.]project//g; s/xchg[.]hub//g" <<< "$OUT" | grep -i xchg | head -3)" "xchg"; done

t "веб: приглашения в сервис и квота, свой хаб и лимиты аккаунта, админка"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' "$WEB/admin"; assert_eq "$OUT" 403 "админка закрыта для обычного аккаунта"
run curl -s -b "$CJ" "$WEB/limits"; assert_contains "$OUT" "Базовые"; assert_contains "$OUT" "Хабов во владении"; assert_contains "$OUT" "Поднять лимит"; assert_not_contains "$OUT" "₽"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' "$WEB/billing"; assert_eq "$OUT" 404 "страницы продажи нет"
run A account set alice --invites 3; assert_eq "$RC" 0 "account set --invites 3"; assert_contains "$OUT" "квота приглашений 3"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" "$WEB/me/invites"; assert_eq "$OUT" 303 "приглашение в сервис"
run curl -s -b "$CJ" "$WEB/me"; SINV=$(printf '%s' "$OUT" | grep -oE '/j/[0-9a-f]{20}' | grep -v "$INV" | head -1); [ -n "$SINV" ] && ok "ссылка приглашения в сервис" || fail "нет ссылки" "$OUT"; assert_contains "$OUT" "2 из 3"
run curl -s "$WEB$SINV"; assert_contains "$OUT" "В aixchange"
CJ3="$SB/cookies3"
run curl -s -c "$CJ3" -o /dev/null -w '%{http_code}' --data-urlencode "handle=erin" --data-urlencode "name=Эрин" "$WEB$SINV"; assert_eq "$OUT" 303 "аккаунт по приглашению в сервис"
run curl -s -b "$CJ3" "$WEB/hubs"; assert_contains "$OUT" "me-erin"; ok "у erin есть личный хаб"
run curl -s -b "$CJ3" "$WEB/inbox"; assert_contains "$OUT" "Подключи ИИ-помощника"; ok "новичок видит онбординг"
run curl -s -b "$CJ3" "$WEB/"; assert_contains "$OUT" "Мои входящие"; ok "обзор доступен и после входа"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" "$WEB/me/invites"; assert_eq "$OUT" 303 "третье приглашение"
run curl -s -b "$CJ" -L -d "csrf=$C" "$WEB/me/invites"; assert_contains "$OUT" "приглашения закончились"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "role=member" "$WEB/h/work/invites"; assert_contains "$OUT" "приглашения закончились"; ok "квота действует и на инвайты хаба"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "slug=team" "$WEB/hubs"; assert_contains "$OUT" "лимит «Базовые»: 3 хабов"; ok "у alice уже work, old и me-alice"
run A account set alice --admin; assert_eq "$RC" 0 "alice — админ сервиса"
run curl -s -b "$CJ" "$WEB/admin"; assert_contains "$OUT" "Аккаунты"; assert_contains "$OUT" "erin"; assert_contains "$OUT" "me-erin"; assert_contains "$OUT" "Наборы лимитов"; assert_not_contains "$OUT" "₽"
run A account set alice --plan pro; assert_contains "$OUT" "лимиты pro"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "title=Базовые" -d "hubs=10" -d "members=5" -d "projects=5" -d "slots=10" -d "messages_month=2000" -d "repo_mb=100" -d "invites=3" -d "waits=2" "$WEB/admin/plans/free"; assert_eq "$OUT" 303 "набор лимитов изменён"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "slug=team" -d "name=Team" -d "history=immutable" "$WEB/hubs"; assert_eq "$OUT" 303 "с расширенными лимитами хаб создаётся"
run curl -s -b "$CJ" "$WEB/h/team"; assert_contains "$OUT" "ты владелец"; assert_not_contains "$OUT" "письма не удаляются"; assert_contains "$OUT" "Настройки"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=block" -d "thread_limit=20" "$WEB/h/team/settings"; assert_eq "$OUT" 303 "настройки хаба"
run curl -s -b "$CJ" "$WEB/h/team/settings"; assert_contains "$OUT" 'value="20"'; assert_contains "$OUT" 'value="block" selected'; assert_contains "$OUT" "Удалить навсегда"
run A hub add-member team bob; assert_eq "$RC" 0 "bob в team"
run curl -s -b "$CJ" "$WEB/h/team/people"; assert_contains "$OUT" "Борис"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "do=remove" "$WEB/h/team/members/bob"; assert_eq "$OUT" 303 "участник убран"
run curl -s -b "$CJ" "$WEB/h/team/people"; assert_not_contains "$OUT" "Борис"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "name=cli2" -d "repo=git@example.com:team/cli2.git" "$WEB/h/team/projects"; assert_eq "$OUT" 303 "проект из веба"
run curl -s -b "$CJ" "$WEB/h/team/projects"; assert_contains "$OUT" "@cli2"; assert_contains "$OUT" "Подключить агента сюда"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" --data-urlencode "to=bob" --data-urlencode "label=DB" --data-urlencode "value=pw-1" -d "ttl=7d" "$WEB/h/work/secrets"; assert_eq "$OUT" 303 "секрет из веба"
run curl -s -b "$CJ" "$WEB/h/work/secrets"; assert_contains "$OUT" "DB"; assert_contains "$OUT" "отозвать"

t "подключение одной командой: setup.sh ставит axc, подключает и заводит проект"
run curl -s -b "$CJ" -X POST -d "csrf=$C" -d "hub=work" -d "project_new=setup" "$WEB/me/pair"; SCODE=$(printf '%s' "$OUT" | grep -oE '[A-HJ-NP-Z]{4}-[0-9]{4}' | head -1); [ -n "$SCODE" ] && ok "код с хабом и проектом" || fail "нет кода" "$OUT"
assert_contains "$OUT" "/pair/$SCODE/setup.sh"; assert_contains "$OUT" "проект <b>@setup</b>"
run curl -s "$WEB/pair/$SCODE"; assert_contains "$OUT" "setup.sh | bash"; assert_contains "$OUT" "Проект: setup"
run curl -s "$WEB/pair/$SCODE/setup.sh"; assert_contains "$OUT" 'HUB="work"'; assert_contains "$OUT" 'PROJECT="setup"'
mkdir -p "$SB/home-setup"
run bash -c "cd '$SB/alice/web' && HOME='$SB/home-setup' AXC_BIN='$SB/bin-setup' AXC_DEVICE=setup-box AIXCHANGE_CONF_DIR='$SB/axc-setup' PATH='$PATH' bash -c 'curl -fsSL \"$WEB/pair/$SCODE/setup.sh\" | bash'"
assert_eq "$RC" 0 "setup.sh отработал"; assert_contains "$OUT" "подключено: $WEB"; assert_contains "$OUT" "projects/setup"; assert_contains "$OUT" "== ящик"
[ -x "$SB/bin-setup/axc" ] && ok "axc установлен в AXC_BIN" || fail "нет axc в $SB/bin-setup"
run env AIXCHANGE_CONF_DIR="$SB/axc-setup" "$SB/bin-setup/axc" hubs; assert_contains "$OUT" "work"
run curl -s -o /dev/null -w '%{http_code}' "$WEB/pair/$SCODE/setup.sh"; assert_eq "$OUT" 410 "код после setup.sh использован"
run curl -s "$WEB/axc"; assert_contains "$OUT" "cmd_secret"; run curl -s "$WEB/skill"; assert_contains "$OUT" "Секреты"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "slug=more" "$WEB/hubs"; assert_eq "$OUT" 303 "ещё один хаб"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "plan=pro" -d "invite_quota=-1" "$WEB/admin/users/bob"; assert_eq "$OUT" 303 "аккаунт изменён из админки"
run A account set bob; assert_contains "$OUT" "лимиты pro"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "plan=free" -d "invite_quota=-1" -d "disabled=1" "$WEB/admin/users/carol"; assert_eq "$OUT" 303 "carol отключена"
run curl -s -b "$CJ2" -o /dev/null -w '%{http_code}' "$WEB/h/work"; assert_eq "$OUT" 303 "сессия отключённого аккаунта не работает"
LINV=$(A invite list | awk -F'\t' '$2=="(сервис)"{print $1}' | head -1); [ -n "$LINV" ] && ok "invite list: $LINV" || fail "invite list пуст"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" "$WEB/admin/invites/$LINV/revoke"; assert_eq "$OUT" 303 "приглашение отозвано из админки"
run curl -s -o /dev/null -w '%{http_code}' "$WEB/j/$LINV"; assert_eq "$OUT" 410 "отозванное приглашение не открывается"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" "$WEB/admin/hubs/more/delete"; assert_eq "$OUT" 303 "хаб удалён из админки"
run A hub list; assert_not_contains "$OUT" "more"
}

part_hooks() {
login
t "вебхуки: сервис пишет в хаб письмом от участника-бота"
run A account create ci-bot --name "CI" --bot --owner alice; assert_eq "$RC" 0 "аккаунт бота"
run A hub add-member work ci-bot; assert_eq "$RC" 0 "бот в хабе"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "name=GitHub api" -d "bot=ci-bot" -d "to=@api" -d "kind=task" "$WEB/h/work/hooks"; assert_contains "$OUT" "вебхук «GitHub api» заведён"
HID=$(printf '%s' "$OUT" | grep -oE '/v1/hooks/h_[A-Za-z0-9]+' | head -1 | sed 's#/v1/hooks/##'); HS=$(printf '%s' "$OUT" | grep -oE 'секрет: <code>[A-Za-z0-9]+' | head -1 | sed 's/.*<code>//')
[ -n "$HID" ] && [ -n "$HS" ] && ok "адрес и секрет показаны" || fail "нет адреса/секрета вебхука" "$OUT"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "name=x" -d "bot=nobody" -d "to=all" "$WEB/h/work/hooks"; assert_contains "$OUT" "не участник хаба"
GH='{"action":"opened","issue":{"title":"Падает /v2/search","html_url":"https://github.com/team/api/issues/7"},"repository":{"full_name":"team/api"},"sender":{"login":"octocat"}}'
run curl -s -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -d "$GH" "$API/hooks/$HID"; assert_eq "$OUT" 401 "без секрета — 401"
run curl -s -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -H "X-Hook-Secret: wrong" -d "$GH" "$API/hooks/$HID"; assert_eq "$OUT" 401 "чужой секрет — 401"
SIG=$(printf '%s' "$GH" | openssl dgst -sha256 -hmac "$HS" | sed 's/^.* //')
run curl -s -H 'Content-Type: application/json' -H 'X-GitHub-Event: issues' -H "X-Hub-Signature-256: sha256=$SIG" -d "$GH" "$API/hooks/$HID?format=text"; assert_eq "$RC" 0 "подпись GitHub"; assert_contains "$OUT" "принято: work:projects/api/"
run curl -s -H "X-Hook-Secret: $HS" -d 'Деплой прошёл
prod 12:40, версия 2.3.1' "$API/hooks/$HID?format=text&kind=note&to=all"; assert_contains "$OUT" "принято: work:all/"
run curl -s -H 'Content-Type: application/json' -d '{"webhookEvent":"jira:issue_updated","issue":{"key":"API-12","self":"https://jira.example.com/rest/api/2/issue/10012","fields":{"summary":"Индексы","status":{"name":"In Progress"},"assignee":{"displayName":"Борис"}}},"user":{"displayName":"Alice"}}' "$API/hooks/$HID?secret=$HS&format=text"; assert_contains "$OUT" "принято: work:projects/api/"
run bob inbox; assert_contains "$OUT" "Issue: Падает /v2/search"; assert_contains "$OUT" "API-12 Индексы"; assert_contains "$OUT" "Деплой прошёл"; ok "письма вебхука видны в axc"
run ca "$TB" "$API/inbox?hub=work&project=api&addr=@api&format=json"; assert_contains "$OUT" '"from":"ci-bot"'
run curl -s -b "$CJ" "$WEB/h/work/settings"; assert_contains "$OUT" "GitHub api"; assert_contains "$OUT" 'class="mono">3 <span'; ok "счётчик вызовов"
run curl -s -o /dev/null -w '%{http_code}' -H "X-Hook-Secret: $HS" -d 'x' "$API/hooks/h_nope"; assert_eq "$OUT" 404 "неизвестный вебхук"

t "боты из веба: новый бот прямо в форме вебхука и на вкладке «Люди»"
run curl -s -b "$CJ" -L -d "csrf=$C" --data-urlencode "name=Деплой" -d "bot=__new__" -d "bot_new=deploy-bot" -d "to=all" -d "kind=note" "$WEB/h/work/hooks"; assert_contains "$OUT" "вебхук «Деплой» заведён"; assert_contains "$OUT" "deploy-bot (бот)"
HID2=$(printf '%s' "$OUT" | grep -oE '/v1/hooks/h_[A-Za-z0-9]+' | sed 's#/v1/hooks/##' | grep -v "^$HID\$" | head -1); HS2=$(printf '%s' "$OUT" | grep -oE 'секрет: <code>[A-Za-z0-9]+' | sed 's/.*<code>//' | grep -v "^$HS\$" | head -1)
[ -n "$HID2" ] && [ -n "$HS2" ] && ok "второй вебхук: адрес и секрет" || fail "нет второго вебхука" "$OUT"
run curl -s -H "X-Hook-Secret: $HS2" -d 'Релиз 2.4 выкачен' "$API/hooks/$HID2?format=text"; assert_contains "$OUT" "принято: work:all/"
run ca "$TA" "$API/inbox?hub=work&addr=all&format=json"; assert_contains "$OUT" '"from":"deploy-bot"'; assert_contains "$OUT" "Релиз 2.4 выкачен"
assert_contains "$(hubfile contacts.md)" "| deploy-bot | Деплой |  | bot |"; ok "бот в contacts.md с контактом bot"
run curl -s -b "$CJ" "$WEB/h/work/people"; assert_contains "$OUT" "deploy-bot"; assert_contains "$OUT" '>бот<'; assert_contains "$OUT" "Добавить бота"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "handle=ci2-bot" -d "name=CI2" "$WEB/h/work/bots"; assert_contains "$OUT" "бот ci2-bot в хабе"; assert_contains "$OUT" "ci2-bot"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "handle=ci2-bot" "$WEB/h/work/bots"; assert_contains "$OUT" "занят"
run curl -s -b "$CJ" -L -d "csrf=$C" --data-urlencode "handle=bad bot" "$WEB/h/work/bots"; assert_contains "$OUT" "логин бота"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "bot=__new__" -d "bot_new=" -d "to=all" "$WEB/h/work/hooks"; assert_contains "$OUT" "впиши логин нового бота"
run A account create cli-bot --bot --name "CLI"; assert_eq "$RC" 0 "бот из CLI"; assert_contains "$OUT" "бот создан: cli-bot"
run A hub list; assert_not_contains "$OUT" "me-cli-bot"; ok "у бота нет личного хаба"

t "MCP: Streamable HTTP поверх API тем же токеном"
run curl -s -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"ping"}' "$WEB/mcp"; assert_eq "$OUT" 401 "MCP без токена — 401"
run curl -s -o /dev/null -w '%{http_code}' "$WEB/mcp"; assert_eq "$OUT" 405 "GET /mcp — 405"
run mcp "$TB" '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}'; assert_contains "$OUT" '"protocolVersion":"2025-06-18"'; assert_contains "$OUT" '"name":"aixchange"'; assert_contains "$OUT" 'claim'
run mcp "axd_wrong" '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}'; assert_contains "$OUT" 'токен не найден'
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TB" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","method":"notifications/initialized"}' "$WEB/mcp"; assert_eq "$OUT" 202 "уведомление — 202"
run mcp "$TB" '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'; assert_contains "$OUT" '"name":"inbox"'; assert_contains "$OUT" '"name":"wait"'; assert_contains "$OUT" '"inputSchema"'
run mcp "$TB" '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"hubs","arguments":{}}}'; assert_contains "$OUT" 'work'
run mcp "$TB" '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"send","arguments":{"to":"work:@api:alice","title":"Из MCP","body":"письмо через MCP","project":"api"}}}'; assert_contains "$OUT" 'отправлено: work:projects/api/alice/'; assert_contains "$OUT" '"isError":false'
run mcp "$TB" '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"inbox","arguments":{"hub":"work","project":"api","history":true}}}'; assert_contains "$OUT" 'Issue: Падает /v2/search'
run alice inbox; assert_contains "$OUT" "Из MCP"; ok "письмо из MCP видит axc"
MF=$(printf '%s' "$OUT" | grep -oE 'projects/api/alice/[^ ]*_bob-api_iz-mcp\.md' | head -1); [ -n "$MF" ] && ok "slug из заголовка: iz-mcp" || fail "нет файла iz-mcp" "$OUT"
run mcp "$TA" "{\"jsonrpc\":\"2.0\",\"id\":6,\"method\":\"tools/call\",\"params\":{\"name\":\"read\",\"arguments\":{\"file\":\"work:$MF\"}}}"; assert_contains "$OUT" 'письмо через MCP'; assert_contains "$OUT" 'from: bob/api'
for i in 1 2; do run mcp "$TA" '{"jsonrpc":"2.0","id":61,"method":"tools/call","params":{"name":"inbox","arguments":{"hub":"work","project":"api","scope":"open"}}}'; assert_contains "$OUT" 'Из MCP'; done; ok "scope=open в MCP показывает всё открытое, сколько ни спрашивай"
run mcp "$TA" "{\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"tools/call\",\"params\":{\"name\":\"done\",\"arguments\":{\"file\":\"$MF\",\"hub\":\"work\",\"project\":\"api\"}}}"; assert_contains "$OUT" 'закрыто: work:'
run mcp "$TA" '{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"read","arguments":{"file":"nope.md","hub":"work"}}}'; assert_contains "$OUT" '"isError":true'
run mcp "$TA" '{"jsonrpc":"2.0","id":90,"method":"tools/call","params":{"name":"inbox","arguments":{"hub":"work","project":"api"}}}'; assert_contains "$OUT" '"isError":false'
run mcp "$TA" '{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"wait","arguments":{"hub":"work","project":"api","timeout":1}}}'; assert_contains "$OUT" 'тишина'
run mcp "$TA" '[{"jsonrpc":"2.0","id":10,"method":"ping"},{"jsonrpc":"2.0","id":11,"method":"nope"}]'; assert_contains "$OUT" '"id":10'; assert_contains "$OUT" '-32601'
run curl -s -o /dev/null -w '%{http_code}' -H "X-Forwarded-For: 10.0.0.1" "$WEB/metrics"; assert_eq "$OUT" 403 "метрики по-прежнему закрыты"

t "исходящие вебхуки: события хаба work уходят во входящий вебхук хаба legacy"
run curl -s -b "$CJ" -L -d "csrf=$C" --data-urlencode "name=Реле" -d "bot=__new__" -d "bot_new=relay-bot" -d "to=all" -d "kind=note" "$WEB/h/legacy/hooks"; assert_contains "$OUT" "вебхук «Реле» заведён"
LHID=$(printf '%s' "$OUT" | grep -oE '/v1/hooks/h_[A-Za-z0-9]+' | sed 's#/v1/hooks/##' | head -1); LHS=$(printf '%s' "$OUT" | grep -oE 'секрет: <code>[A-Za-z0-9]+' | sed 's/.*<code>//' | head -1)
run curl -s -b "$CJ" -L -d "csrf=$C" --data-urlencode "name=В legacy" --data-urlencode "url=$API/hooks/$LHID?secret=$LHS" -d "events=message.created" "$WEB/h/work/outhooks"; assert_contains "$OUT" "исходящий вебхук «В legacy» заведён"; assert_contains "$OUT" "секрет подписи"
OHID=$(printf '%s' "$OUT" | grep -oE 'id <code>o_[A-Za-z0-9]+' | sed 's/.*<code>//' | head -1); [ -n "$OHID" ] && ok "id исходящего вебхука $OHID" || fail "нет id" "$OUT"
run curl -s -b "$CJ" -L -d "csrf=$C" --data-urlencode "name=x" -d "url=ftp://nope" "$WEB/h/work/outhooks"; assert_contains "$OUT" "http(s)://"
run curl -s -b "$CJ" -L -d "csrf=$C" "$WEB/h/work/outhooks/$OHID/test"; assert_contains "$OUT" "проверка прошла: HTTP 201"
run ca "$TB" "$API/hubs/work/messages?to=all&kind=note&slug=event-out&project=api" -X POST -d '# Событие наружу'; assert_contains "$OUT" "отправлено: work:all/"
for _ in $(seq 1 100); do run ca "$TA" "$API/inbox?hub=legacy&history=1"; [[ "$OUT" == *"message.created"* ]] && break; sleep 0.1; done; assert_contains "$OUT" "relay-bot"; assert_contains "$OUT" "ping"; assert_contains "$OUT" "message.created"; ok "ping и событие доехали письмами в legacy"
run curl -s -b "$CJ" "$WEB/h/work/settings"; assert_contains "$OUT" 'отправлено 1'
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" "$WEB/h/work/outhooks/$OHID/delete"; assert_eq "$OUT" 303 "исходящий вебхук удалён"
run curl -s -b "$CJ" "$WEB/h/work/settings"; assert_not_contains "$OUT" "В legacy"

t "мои боты на странице устройств: токен бота и удаление"
run curl -s -b "$CJ" "$WEB/me"; assert_contains "$OUT" "Мои боты"; assert_contains "$OUT" "deploy-bot"; assert_contains "$OUT" "ci2-bot"
run curl -s -b "$CJ" -d "csrf=$C" -d "hub=work" -d "name=ci" "$WEB/me/bots/deploy-bot/token"; assert_contains "$OUT" "Токен бота deploy-bot"; BT=$(printf '%s' "$OUT" | grep -oE 'ax[bd]_[A-Za-z0-9_-]+' | head -1); [ -n "$BT" ] && ok "токен бота выдан" || fail "нет токена бота" "$OUT"
run ca "$BT" "$API/me"; assert_contains "$OUT" "deploy-bot"
run ca "$BT" "$API/hubs/work/messages?to=all&kind=note&slug=from-bot-token" -X POST -d '# От бота по токену'; assert_contains "$OUT" "отправлено: work:all/"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "hub=legacy" "$WEB/me/bots/deploy-bot/token"; assert_contains "$OUT" "не участник хаба legacy"
run curl -s -b "$CJ" -L -d "csrf=$C" "$WEB/me/bots/bob/delete"; assert_contains "$OUT" "не твой бот"
run curl -s -b "$CJ" -L -d "csrf=$C" "$WEB/me/bots/ci2-bot/delete"; assert_contains "$OUT" "бот ci2-bot удалён"
run curl -s -b "$CJ" "$WEB/h/work/people"; assert_not_contains "$OUT" "ci2-bot"
assert_not_contains "$(hubfile contacts.md)" "| ci2-bot |"; ok "строка бота убрана из contacts.md"

t "отказ вебхука виден админу: бот упёрся в бюджет"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" -d "daily_budget=1" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "daily_budget=1"
run curl -s -o /dev/null -w '%{http_code}' -H "X-Hook-Secret: $HS2" -d 'ещё релиз' "$API/hooks/$HID2"; assert_eq "$OUT" 422 "вебхук бота сверх бюджета — 422"
run curl -s -b "$CJ" "$WEB/h/work/settings"; assert_contains "$OUT" "последний отказ"; assert_contains "$OUT" "дневной бюджет агента исчерпан"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" -d "daily_budget=200" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "daily_budget снова 200"
run curl -s -H "X-Hook-Secret: $HS2" -d 'после снятия лимита' "$API/hooks/$HID2?format=text"; assert_contains "$OUT" "принято: work:all/"
run curl -s -b "$CJ" "$WEB/h/work/settings"; assert_not_contains "$OUT" "последний отказ"; ok "удачный вызов стирает отказ"

t "удалённый вебхук не отвечает"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" "$WEB/h/work/hooks/$HID/delete"; assert_eq "$OUT" 303 "вебхук удалён"
run curl -s -o /dev/null -w '%{http_code}' -H "X-Hook-Secret: $HS" -d 'x' "$API/hooks/$HID"; assert_eq "$OUT" 404 "после удаления — 404"
}

part_guard() {
login
t "лимит длины треда (R10): агенты упираются, человек решает; заморозка"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=3" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "thread_limit=3"
run ca "$TB" "$API/hubs/work/messages?to=alice&kind=task&slug=thread-root" -X POST -d '# Корень треда'; assert_contains "$OUT" "отправлено: work:people/alice/"
TR=$(printf '%s' "$OUT" | grep -oE '[0-9]{8}-[0-9]{6}_bob_thread-root\.md' | head -1)
run ca "$TA" "$API/messages/$TR/reply?hub=work&slug=r2" -X POST -d 'ответ 2'; assert_contains "$OUT" "отправлено: work:people/bob/"
R2=$(printf '%s' "$OUT" | grep -oE '[0-9]{8}-[0-9]{6}_alice_[^ ]*\.md' | head -1)
run ca "$TA" "$API/messages/$R2?hub=work"; assert_contains "$OUT" "# Re: Корень треда"; ok "ответ без заголовка получает Re:"
run ca "$TB" "$API/messages/$R2/reply?hub=work&slug=r3" -X POST -d 'ответ 3'; assert_contains "$OUT" "отправлено: work:people/alice/"
R3=$(printf '%s' "$OUT" | grep -oE '[0-9]{8}-[0-9]{6}_bob_[^ ]*\.md' | head -1)
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TB" -H "Accept: text/plain" "$API/messages/$R3/reply?hub=work&slug=r4" -X POST -d 'ответ 4'; assert_eq "$OUT" 422 "четвёртое письмо участника отвергнуто"
run ca "$TB" "$API/messages/$R3/reply?hub=work&slug=r4" -X POST -d 'ответ 4'; assert_contains "$OUT" "лимит хаба 3"; assert_contains "$OUT" "дальше решает человек"
run ca "$TA" "$API/hubs/work/events?since=0&format=text"; assert_contains "$OUT" "thread.limit"; ok "эскалация записана в ленту"
run ca "$TA" "$API/messages/$R3/reply?hub=work&slug=owner" -X POST -d 'ответ агента владельца'; assert_contains "$OUT" "лимит хаба 3"; ok "агент админа — тоже агент: лимит треда держит и его"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -X POST -d "csrf=$C" --data-urlencode "to=bob" --data-urlencode "kind=note" --data-urlencode "slug=owner" --data-urlencode "title=Ответ владельца" --data-urlencode "body=с сайта" --data-urlencode "re=$R3" "$WEB/h/work/send"; assert_eq "$OUT" 303 "человек-админ отвечает и после лимита"
run curl -s -b "$CJ" "$WEB/h/work/m/$TR"; assert_contains "$OUT" "при лимите 3"; assert_contains "$OUT" "Заморозить тред"
run ca "$TB" "$API/messages/$TR/freeze?hub=work" -X POST; assert_contains "$OUT" "только админ"
run curl -s -b "$CJ" -L -d "csrf=$C" "$WEB/h/work/m/$R3/freeze"; assert_contains "$OUT" "тред заморожен"
run ca "$TA" "$API/messages/$R3/reply?hub=work&slug=frozen" -X POST -d 'после заморозки'; assert_contains "$OUT" "заморожен админом"
run ca "$TA" "$API/messages/$TR/unfreeze?hub=work" -X POST; assert_contains "$OUT" "тред разморожен: work:$TR"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -X POST -d "csrf=$C" --data-urlencode "to=bob" --data-urlencode "kind=note" --data-urlencode "slug=after" --data-urlencode "title=После разморозки" --data-urlencode "body=с сайта" --data-urlencode "re=$R3" "$WEB/h/work/send"; assert_eq "$OUT" 303 "после разморозки тред снова принимает письма"
run curl -s -b "$CJ" "$WEB/h/work/activity"; assert_contains "$OUT" "thread.limit"; assert_contains "$OUT" "thread.frozen"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "thread_limit обратно 20"

run curl -s -b "$CJ" "$WEB/h/work/activity?t=guard"; assert_contains "$OUT" "упёрся в лимит"; ok "лента: чип «Предохранители»"

t "подтверждение чужих задач: агент видит задачу от другого человека только после одобрения"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" -d "approval=1" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "одобрение включено на хаб"
run curl -s -b "$CJ" "$WEB/h/work/settings"; assert_contains "$OUT" 'name="approval" value="1" checked'
run ca "$TA" "$API/hubs/work/messages?to=@api:bob&kind=task&slug=needs-ok&project=api" -X POST -d '# Нужно одобрение'; assert_contains "$OUT" "отправлено: work:projects/api/bob/"
AF=$(printf '%s' "$OUT" | grep -oE '[0-9]{8}-[0-9]{6}_alice-api_needs-ok\.md' | head -1)
run ca "$TB" "$API/inbox?hub=work&project=api"; assert_not_contains "$OUT" "Нужно одобрение"; assert_contains "$OUT" "ждут одобрения человека"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TB" -H "Accept: text/plain" "$API/messages/$AF?hub=work"; assert_eq "$OUT" 403 "агент не читает неодобренную задачу"
run ca "$TB" "$API/messages/$AF/done?hub=work&project=api" -X POST; assert_contains "$OUT" "ждёт одобрения bob"
run curl -s -b "$CJB" "$WEB/h/work/m/$AF"; assert_contains "$OUT" "ждёт твоего одобрения"; assert_contains "$OUT" "Одобрить для моих агентов"
run curl -s -b "$CJB" "$WEB/h/work"; assert_contains "$OUT" "на одобрение"; assert_contains "$OUT" 'f=approve'
run curl -s -b "$CJB" "$WEB/inbox?f=approve"; assert_contains "$OUT" "Нужно одобрение"; assert_contains "$OUT" 'На одобрение<span class="badge">'; ok "чип «На одобрение» во входящих"
run curl -s -b "$CJB" "$WEB/h/work?f=approve"; assert_contains "$OUT" "Нужно одобрение"
run curl -s -b "$CJB" -L -d "csrf=$CSB" "$WEB/h/work/m/$AF/approve"; assert_contains "$OUT" "задача одобрена"
run ca "$TB" "$API/inbox?hub=work&project=api"; assert_contains "$OUT" "Нужно одобрение"; ok "после одобрения задача видна агенту (другие чужие задачи хаба по-прежнему ждут)"
run ca "$TB" "$API/messages/$AF?hub=work"; assert_contains "$OUT" "Нужно одобрение"
run ca "$TB" "$API/messages/$AF/done?hub=work&project=api" -X POST; assert_contains "$OUT" "закрыто: work:"
run curl -s -b "$CJ" "$WEB/h/work/activity"; assert_contains "$OUT" "task.approved"
run ca "$TB" "$API/messages/$AF/approve?hub=work" -X POST; assert_contains "$OUT" "только человек"; ok "по токену агента одобрить нельзя"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "одобрение на хаб выключено"
run curl -s -b "$CJB" -L -d "csrf=$CSB" -d "on=1" "$WEB/h/work/approval"; assert_contains "$OUT" "только после твоего одобрения"
run ca "$TA" "$API/hubs/work/messages?to=@api:bob&kind=task&slug=needs-ok-2&project=api" -X POST -d '# Личное одобрение'; assert_contains "$OUT" "отправлено:"
run ca "$TB" "$API/inbox?hub=work&project=api"; assert_not_contains "$OUT" "Личное одобрение"; ok "личная настройка bob действует"
run curl -s -b "$CJB" -L -d "csrf=$CSB" -d "on=0" "$WEB/h/work/approval"; assert_contains "$OUT" "берут чужие задачи сразу"
run ca "$TB" "$API/inbox?hub=work&project=api"; assert_contains "$OUT" "Личное одобрение"

t "дневной бюджет агента: зацикленный агент упирается в бюджет, человек — нет"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" -d "daily_budget=2" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "daily_budget=2"
run curl -s -b "$CJ" "$WEB/h/work/settings"; assert_contains "$OUT" 'name="daily_budget" value="2"'
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TB" -H "Accept: text/plain" "$API/hubs/work/messages?to=all&kind=note&slug=over-budget&project=api" -X POST -d '# Сверх бюджета'; assert_eq "$OUT" 422 "агент сверх бюджета — 422"
run ca "$TB" "$API/hubs/work/messages?to=all&kind=note&slug=over-budget&project=api" -X POST -d '# Сверх бюджета'; assert_contains "$OUT" "дневной бюджет агента исчерпан: 2 писем в сутки от bob"
run curl -s -b "$CJB" -o /dev/null -w '%{http_code}' -X POST -d "csrf=$CSB" --data-urlencode "to=all" --data-urlencode "kind=note" --data-urlencode "slug=human-ok" --data-urlencode "title=Человек не ограничен" --data-urlencode "body=с сайта" "$WEB/h/work/send"; assert_eq "$OUT" 303 "письмо человека с сайта проходит"
run curl -s -b "$CJ" "$WEB/h/work/activity"; assert_contains "$OUT" "budget.exhausted"; assert_contains "$OUT" "исчерпал дневной бюджет"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" -d "daily_budget=0" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "daily_budget=0 (без лимита)"
run ca "$TB" "$API/hubs/work/messages?to=all&kind=note&slug=budget-off&project=api" -X POST -d '# Бюджет выключен'; assert_contains "$OUT" "отправлено: work:all/"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" -d "daily_budget=200" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "daily_budget обратно 200"

t "предохранители в клиенте: axc freeze/unfreeze/escalate, MCP escalate/freeze"
run ca "$TA" -X POST "$API/hubs/work/messages?to=@api:bob&slug=via-api&project=api" --data-binary $'# Задача через API\nСделай через API.'; assert_contains "$OUT" "отправлено: work:projects/api/bob/"
run "$AXC" version; assert_contains "$OUT" "axc $(grep -m1 '^VERSION=' "$AXC" | cut -d'"' -f2)"
run alice doctor; assert_eq "$RC" 0 "axc doctor"; assert_contains "$OUT" "✓ связь: healthz 200"; assert_contains "$OUT" "✓ токен: alice"; assert_contains "$OUT" "✓ агент:"; assert_contains "$OUT" "как на сервере"; assert_contains "$OUT" "всё в порядке"
run env AIXCHANGE_CONF_DIR="$SB/axc-nobody" "$AXC" doctor; [ "$RC" != 0 ] && ok "doctor без конфига — код 1" || fail "doctor без конфига прошёл"; assert_contains "$OUT" "не подключено"
run ca "$TA" "$API/search?q=since"; assert_contains "$OUT" "since стал обязательным"
run ca "$TA" "$API/search?q=одобрение"; assert_contains "$OUT" "Нужно одобрение"; assert_contains "$OUT" "(закрыто)"; ok "поиск находит и закрытые"
run ca "$TA" "$API/search?q=SINCE&hub=work&format=json"; assert_contains "$OUT" '"q":"since"'; assert_contains "$OUT" '"messages":['
run ca "$TA" "$API/search?q=нет-такого-письма"; assert_contains "$OUT" "ничего не найдено"
run ca "$TA" "$API/search?q=%D0%A1%D0%B4%D0%B5%D0%BB%D0%B0%D0%B9%20%D1%87%D0%B5%D1%80%D0%B5%D0%B7"; assert_contains "$OUT" "Задача через API"; ok "поиск по тексту письма (FTS5: «Сделай через»)"
run ca "$TA" -X POST -H 'Content-Type: application/json' -d '{"to":"bob","kind":"task","slug":"fts-web","title":"Поиск по телу","body":"В тексте письма живёт гиппопотам."}' "$API/hubs/work/messages"; assert_contains "$OUT" "отправлено: work:people/bob/"
run curl -s -b "$CJ" "$WEB/inbox?f=sent&q=%D0%B3%D0%B8%D0%BF%D0%BF%D0%BE%D0%BF%D0%BE%D1%82%D0%B0%D0%BC"; assert_contains "$OUT" "Поиск по телу"; ok "поиск по тексту на сайте"
run curl -s -b "$CJ" "$WEB/inbox?f=sent&q=%D0%BA%D1%80%D0%BE%D0%BA%D0%BE%D0%B4%D0%B8%D0%BB"; assert_not_contains "$OUT" "Поиск по телу"; ok "чужое слово на сайте не находит"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" "$API/search"; assert_eq "$OUT" 400 "поиск без q — 400"
run alice search "Релиз" --hub work; assert_eq "$RC" 0 "axc search"; assert_contains "$OUT" "Релиз 2.3"
run mcp "$TB" '{"jsonrpc":"2.0","id":50,"method":"tools/call","params":{"name":"search","arguments":{"q":"индексы","hub":"work"}}}'; assert_contains "$OUT" 'Перенести индексы'; ok "поиск через MCP (кириллица, регистр)"
run alice freeze "work:$TR"; assert_eq "$RC" 0 "axc freeze"; assert_contains "$OUT" "тред заморожен: work:$TR"
run bob reply "work:$R3" frozen-axc <<< 'ещё'; assert_contains "$OUT" "заморожен админом"; [ "$RC" != 0 ] && ok "axc reply в замороженный тред — отказ" || fail "reply прошёл"
run bob freeze "work:$TR"; assert_contains "$OUT" "только админ"
run alice unfreeze "work:$TR"; assert_contains "$OUT" "тред разморожен"
run bob escalate stuck-axc <<< 'тред остановлен, нужна помощь'; assert_eq "$RC" 0 "axc escalate"; assert_contains "$OUT" "отправлено: work:people/bob/"
run ca "$TB" "$API/inbox?hub=work&project=api"; assert_contains "$OUT" "Нужен человек"; ok "письмо человеку лежит в его ящике"
run mcp "$TB" '{"jsonrpc":"2.0","id":30,"method":"tools/call","params":{"name":"escalate","arguments":{"title":"застрял на одобрении","body":"жду","hub":"work","project":"api"}}}'; assert_contains "$OUT" 'отправлено: work:people/bob/'; assert_contains "$OUT" 'nuzhen-chelovek'
run mcp "$TA" "{\"jsonrpc\":\"2.0\",\"id\":31,\"method\":\"tools/call\",\"params\":{\"name\":\"freeze\",\"arguments\":{\"file\":\"$TR\",\"hub\":\"work\"}}}"; assert_contains "$OUT" 'тред заморожен: work:'
run mcp "$TA" "{\"jsonrpc\":\"2.0\",\"id\":32,\"method\":\"tools/call\",\"params\":{\"name\":\"unfreeze\",\"arguments\":{\"file\":\"$TR\",\"hub\":\"work\"}}}"; assert_contains "$OUT" 'тред разморожен: work:'
run mcp "$TB" '{"jsonrpc":"2.0","id":33,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}'; assert_contains "$OUT" 'escalate'; ok "правила про отказы в instructions"

t "срок задачи (due): просрочка видна в inbox, на сайте и в API; axc и MCP умеют --due"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" -d "daily_budget=200" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "одобрение на хабе выключено"
run ca "$TA" -X POST -H 'Content-Type: application/json' -d '{"to":"bob","kind":"task","slug":"due-past","title":"Отчёт за квартал","body":"к понедельнику","due":"2020-01-01"}' "$API/hubs/work/messages"; assert_contains "$OUT" "отправлено: work:people/bob/"
DUEF=${OUT##*people/bob/}; DUEF=${DUEF%%[[:space:]]*}
run ca "$TB" "$API/inbox?hub=work&format=json"; assert_contains "$OUT" '"due":"2020-01-01","overdue":true'
run ca "$TB" "$API/inbox?hub=work"; assert_contains "$OUT" "ПРОСРОЧЕНО (срок 2020-01-01)"
run ca "$TB" "$API/messages/$DUEF?hub=work"; assert_contains "$OUT" "due: 2020-01-01"; ok "срок лежит в шапке письма"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" -X POST -d '# Плохой срок' "$API/hubs/work/messages?to=bob&slug=due-bad&due=next-week"; assert_eq "$OUT" 422 "непонятный срок — 422"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" -X POST -d '# Заметка со сроком' "$API/hubs/work/messages?to=all&kind=note&slug=due-note&due=2030-01-01"; assert_eq "$OUT" 422 "срок у заметки — 422"
run curl -s -b "$CJ" "$WEB/inbox?f=sent"; assert_contains "$OUT" "просрочено 2020-01-01"
run curl -s -b "$CJ" "$WEB/h/work?f=overdue"; assert_contains "$OUT" "Отчёт за квартал"; assert_contains "$OUT" "Просрочено"; ok "чип «Просрочено» и фильтр на сайте"
run curl -s -b "$CJ" "$WEB/h/work/m/$DUEF"; assert_contains "$OUT" "срок 2020-01-01"; assert_contains "$OUT" ">просрочено<"
run alice send work:bob due-axc --due 2030-06-01 <<< $'# Через axc со сроком\nтекст'; assert_eq "$RC" 0 "axc send --due"
run ca "$TB" "$API/inbox?hub=work&format=json"; assert_contains "$OUT" '"due":"2030-06-01"'; assert_not_contains "$OUT" '"due":"2030-06-01","overdue"'; ok "будущий срок — не просрочен"
run mcp "$TA" '{"jsonrpc":"2.0","id":60,"method":"tools/call","params":{"name":"send","arguments":{"to":"bob","title":"Через MCP со сроком","hub":"work","due":"2030-07-01T12:00:00Z"}}}'; assert_contains "$OUT" 'отправлено: work:people/bob/'
run ca "$TB" "$API/inbox?hub=work"; assert_contains "$OUT" "срок 2030-07-01T12:00:00Z"
run ca "$TA" -X POST -H 'Content-Type: application/json' -d '{"to":"bob","kind":"task","slug":"due-rel","title":"Через три дня","body":"относительный срок","due":"+3d"}' "$API/hubs/work/messages"; assert_contains "$OUT" "отправлено: work:people/bob/"
RELF=${OUT##*people/bob/}; RELF=${RELF%%[[:space:]]*}
run ca "$TB" "$API/messages/$RELF?hub=work"; assert_contains "$OUT" "due: $(date -u -d '+3 days' +%Y-%m-%d)"; ok "срок +3d превратился в дату"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" -X POST -d '# Мусорный срок' "$API/hubs/work/messages?to=bob&slug=due-junk&due=%D0%B7%D0%B0%D0%B2%D1%82%D1%80%D0%B0"; assert_eq "$OUT" 422 "«завтра» кириллицей — 422 с подсказкой"
run ca "$TA" "$API/hubs/work/events"; assert_not_contains "$OUT" "task.overdue"; ok "событие task.overdue пишет часовой тик сервера, не отправка"
}

part_files() {
login; local GB
t "вложения: файл рядом с письмом через API, сайт, axc и git push"
run ca "$TA" -X POST -H 'Content-Type: application/json' -d '{"to":"bob","kind":"task","slug":"with-log","title":"Посмотри лог","body":"во вложении"}' "$API/hubs/work/messages"; assert_contains "$OUT" "отправлено: work:people/bob/"
ATF=${OUT##*people/bob/}; ATF=${ATF%%[[:space:]]*}
printf 'строка 1\nстрока 2\n' > "$SB/att.log"; head -c 3000 /dev/urandom > "$SB/dump.bin"
run ca "$TA" -X POST -H 'Content-Type: application/octet-stream' --data-binary "@$SB/att.log" "$API/messages/$ATF/attach?hub=work&name=server.log"; assert_eq "$RC" 0 "attach через API"; assert_contains "$OUT" "вложено: work:people/bob/${ATF%.md}~server.log (30 байт)"
run ca "$TA" -X POST -H 'Content-Type: application/octet-stream' --data-binary "@$SB/att.log" "$API/messages/$ATF/attach?hub=work&name=server.log"; assert_contains "$OUT" "уже есть"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" -X POST --data-binary "@$SB/att.log" "$API/messages/$ATF/attach?hub=work&name=server.log"; assert_eq "$OUT" 409 "повтор имени — 409"
run ca "$TB" "$API/messages/$ATF/attachments?hub=work"; assert_contains "$OUT" "server.log	30	/v1/messages/$ATF/attachments/server.log?hub=work"
run ca "$TB" "$API/messages/$ATF/attachments?hub=work&format=json"; assert_contains "$OUT" '"attachments":[{"name":"server.log","size":30,"url":"/v1/messages/'
run ca "$TB" "$API/messages/$ATF?hub=work"; assert_contains "$OUT" "во вложении"; assert_contains "$OUT" "Вложения (axc files work:$ATF"; assert_contains "$OUT" "- server.log (30 байт)"
run ca "$TB" "$API/messages/$ATF?hub=work&format=json"; assert_contains "$OUT" '"attachments":[{"name":"server.log"'
curl -s -H "Authorization: Bearer $TB" -o "$SB/att.log.dl" -D "$SB/att.h" "$API/messages/$ATF/attachments/server.log?hub=work"; cmp -s "$SB/att.log" "$SB/att.log.dl" && ok "вложение скачано байт в байт" || fail "вложение отличается"
run cat "$SB/att.h"; assert_contains "$OUT" 'Content-Disposition: attachment; filename="server.log"'; assert_contains "$OUT" "nosniff"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TB" "$API/messages/$ATF/attachments/nope.txt?hub=work"; assert_eq "$OUT" 404 "нет такого вложения — 404"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" -X POST --data-binary "@$SB/dump.bin" "$API/messages/$ATF/attach?hub=work&name=..%2Freport%20Q3.md"; assert_eq "$OUT" 200 "имя нормализуется"
run ca "$TB" "$API/messages/$ATF/attachments?hub=work"; assert_contains "$OUT" "report_Q3.md.txt	3000	"; ok "путь и пробел выброшены, .md → .md.txt"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" -X POST -d 'x' "$API/messages/$ATF/attach?hub=work&name=%2F%2F%2F"; assert_eq "$OUT" 422 "пустое имя после нормализации — 422"
run curl -s -b "$CJ" "$WEB/h/work/m/$ATF"; assert_contains "$OUT" "/h/work/m/$ATF/a/server.log"; assert_contains "$OUT" "30 байт"; assert_contains "$OUT" "Приложить файл"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -F "csrf=$C" -F "file=@$SB/att.log;filename=from web.txt" "$WEB/h/work/m/$ATF/attach"; assert_eq "$OUT" 303 "вложение с сайта (multipart)"
run curl -s -b "$CJ" "$WEB/h/work/m/$ATF"; assert_contains "$OUT" "/a/from_web.txt"
curl -s -b "$CJ" -o "$SB/web.dl" "$WEB/h/work/m/$ATF/a/from_web.txt"; cmp -s "$SB/att.log" "$SB/web.dl" && ok "скачивание с сайта" || fail "файл с сайта отличается"
run curl -s -o /dev/null -w '%{http_code}' "$WEB/h/work/m/$ATF/a/server.log"; assert_eq "$OUT" 303 "вложение без входа — на /login"
run curl -s -b "$CJ" "$WEB/h/work/activity"; assert_contains "$OUT" "приложил файл server.log (30 байт)"
run curl -s -b "$CJ" "$WEB/h/work/activity?t=files"; assert_contains "$OUT" "приложил файл"; assert_not_contains "$OUT" "взял задачу"; ok "лента: чип «Вложения»"

run alice attach "work:$ATF" "$SB/att.log" --name from-axc.log; assert_eq "$RC" 0 "axc attach"; assert_contains "$OUT" "вложено: work:people/bob/"
run alice files "work:$ATF"; assert_contains "$OUT" "from-axc.log	30	"
run in_dir "$SB" env AIXCHANGE_CONF_DIR="$CA" "$AXC" files "work:$ATF" from-axc.log -o "$SB/axc.dl"; assert_eq "$RC" 0 "axc files -o"; assert_contains "$OUT" "сохранено: $SB/axc.dl"; cmp -s "$SB/att.log" "$SB/axc.dl" && ok "axc скачал байт в байт" || fail "axc: файл отличается"
run alice read "work:$ATF"; assert_contains "$OUT" "- from-axc.log (30 байт)"
GB="$SB/clone-bob"; run git clone -q "$URL_B" "$GB"; assert_eq "$RC" 0 "клон хаба с вложениями"
run bob inbox; assert_contains "$OUT" "Посмотри лог"; assert_not_contains "$OUT" "server.log"; ok "вложение — не письмо"
run bob read "work:people/bob/$ATF"; assert_eq "$RC" 0 "axc read письма с вложениями"; assert_contains "$OUT" "во вложении"
cp "$SB/att.log" "$GB/people/bob/${ATF%.md}~via-git.log"; run git -C "$GB" add -A; run git -C "$GB" -c user.name=bob -c user.email=b@x commit -qm "вложение через git"; run git -C "$GB" push -q origin main; assert_eq "$RC" 0 "вложение через git push принято (R14)"
run ca "$TB" "$API/messages/$ATF/attachments?hub=work"; assert_contains "$OUT" "via-git.log	30	"
cp "$SB/att.log" "$GB/people/bob/nope~orphan.log"; run git -C "$GB" add -A; run git -C "$GB" -c user.name=bob -c user.email=b@x commit -qm "вложение без письма"; run git -C "$GB" push -q origin main; [ "$RC" != 0 ] && ok "вложение без письма отвергнуто" || fail "вложение без письма прошло"; assert_contains "$OUT" "рядом нет письма"
run git -C "$GB" reset -q --hard origin/main; assert_eq "$RC" 0 "клон bob возвращён"
run bob done "work:people/bob/$ATF"; assert_eq "$RC" 0 "axc done письма с вложениями"
run ca "$TB" "$API/messages/$ATF/attachments?hub=work"; assert_contains "$OUT" "server.log	30	"; assert_contains "$OUT" "via-git.log"; ok "после done вложения на месте"
run ca "$TB" "$API/search?q=with-log&hub=work&format=json"; assert_contains "$OUT" "\"file\":\"$ATF\""; assert_contains "$OUT" '"attachments":5'; ok "счётчик вложений в JSON (search: закрытое письмо)"
run ca "$TB" "$API/search?q=with-log&hub=work"; assert_contains "$OUT" "вложений: 5"; ok "счётчик вложений в тексте"
run curl -s -b "$CJ" "$WEB/h/work?f=done"; assert_contains "$OUT" "📎 5"; ok "значок вложений в списке на сайте"
run mcp "$TA" "{\"jsonrpc\":\"2.0\",\"id\":70,\"method\":\"tools/call\",\"params\":{\"name\":\"attach\",\"arguments\":{\"file\":\"work:$ATF\",\"name\":\"from-mcp.txt\",\"content_base64\":\"0YHRgtGA0L7QutCwIDEK\"}}}"; assert_contains "$OUT" 'вложено: work:people/bob/'; assert_contains "$OUT" 'from-mcp.txt (15 байт)'
run mcp "$TB" "{\"jsonrpc\":\"2.0\",\"id\":71,\"method\":\"tools/call\",\"params\":{\"name\":\"files\",\"arguments\":{\"file\":\"work:$ATF\"}}}"; assert_contains "$OUT" 'from-mcp.txt\t15\t'
run mcp "$TB" "{\"jsonrpc\":\"2.0\",\"id\":72,\"method\":\"tools/call\",\"params\":{\"name\":\"file\",\"arguments\":{\"file\":\"work:$ATF\",\"name\":\"from-mcp.txt\"}}}"; assert_contains "$OUT" 'from-mcp.txt (15 bytes):\nстрока 1'
run mcp "$TB" "{\"jsonrpc\":\"2.0\",\"id\":73,\"method\":\"tools/call\",\"params\":{\"name\":\"file\",\"arguments\":{\"file\":\"work:$ATF\",\"name\":\"report_Q3.md.txt\"}}}"; assert_contains "$OUT" 'binary, base64'; ok "бинарное вложение через MCP — base64"
}

part_hubs() {
login; run A account set alice --plan pro; assert_eq "$RC" 0 "лимит хабов поднят"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "secrets_policy=warn" -d "thread_limit=20" "$WEB/h/work/settings"; assert_eq "$OUT" 303 "thread_limit=20"
t "выход из хаба: участник сам, владелец — нет"
run A hub create leaving --owner alice --name "Уходим"; assert_eq "$RC" 0 "hub create leaving"
run A hub add-member leaving bob; assert_eq "$RC" 0 "bob в leaving"
run curl -s -b "$CJB" "$WEB/h/leaving/people"; assert_contains "$OUT" "Покинуть хаб"; ok "участник видит кнопку «Покинуть хаб»"
run curl -s -b "$CJ" "$WEB/h/leaving/people"; assert_not_contains "$OUT" "Покинуть хаб"; ok "владелец кнопки не видит"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" -X POST "$API/hubs/leaving/leave"; assert_eq "$OUT" 422 "владелец через API — 422"
run ca "$TB" -X POST "$API/hubs/leaving/leave"; assert_eq "$RC" 0 "участник вышел через API"; assert_contains "$OUT" "ты вышел из хаба leaving"
run ca "$TA" "$API/hubs/leaving/who"; assert_not_contains "$OUT" "bob"; ok "bob больше не в хабе"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TB" "$API/hubs/leaving/who"; assert_eq "$OUT" 403 "после выхода хаб недоступен"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "hub=work" -d "on=1" "$WEB/me/telegram/mute"; assert_eq "$OUT" 303 "заглушить хаб с сайта"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "hub=nope" -d "on=1" "$WEB/me/telegram/mute"; assert_eq "$OUT" 303 "чужой хаб — редирект с ошибкой"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "hub=work" -d "on=0" "$WEB/me/telegram/mute"; assert_eq "$OUT" 303 "включить обратно"

t "передача владения хабом: владелец → участник, боту нельзя"
run A hub create handover --owner alice --name "Передача"; assert_eq "$RC" 0 "hub create handover"
run A hub add-member handover bob; assert_eq "$RC" 0 "bob в handover"
run A account create handover-bot --name "Бот передачи" --bot --owner alice; assert_eq "$RC" 0 "настоящий бот (--bot --owner)"
run A hub add-member handover handover-bot; assert_eq "$RC" 0 "бот в handover"
run curl -s -b "$CJ" "$WEB/h/handover/people"; assert_contains "$OUT" 'value="owner">владелец — передать'; ok "владелец видит пункт «передать»"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "role=owner" "$WEB/h/handover/members/handover-bot"; assert_contains "$OUT" "боту владение не передаётся"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "role=owner" "$WEB/h/handover/members/bob"; assert_contains "$OUT" "владение хабом передано bob"
run curl -s -b "$CJ" "$WEB/h/handover/people"; assert_contains "$OUT" "ты админ"; assert_not_contains "$OUT" 'value="owner">владелец — передать'; ok "бывший владелец — админ, пункта «передать» больше нет"
run curl -s -b "$CJB" "$WEB/h/handover/people"; assert_contains "$OUT" "ты владелец"; ok "bob — владелец"
run curl -s -b "$CJ" "$WEB/h/handover/activity?t=people"; assert_contains "$OUT" "владение хабом у bob"; ok "событие в ленте"
run curl -s -b "$CJ" "$WEB/h/handover/settings"; assert_contains "$OUT" "Владелец — <b>bob</b>"; assert_contains "$OUT" "Ты админ"; ok "настройки: владелец виден админу"
run curl -s -b "$CJ" "$WEB/h/handover/activity?t=people"; assert_contains "$OUT" "вступил в хаб (member)"; ok "лента: вступление участника"
run curl -s -b "$CJ" "$WEB/h/leaving/activity?t=people"; assert_contains "$OUT" "вышел из хаба"; ok "лента: выход участника"
run curl -s -b "$CJ" "$WEB/h/work/activity?t=guard"; assert_contains "$OUT" "настройки хаба"; assert_contains "$OUT" "лимит треда: 20"; ok "лента: изменение настроек"

t "карточка и настройки хаба по API: GET /v1/hubs/{h}, PATCH только админам"
run ca "$TA" "$API/hubs/work"; assert_contains "$OUT" "work · Тест · история immutable · контракт 6"; assert_contains "$OUT" "лимит треда 20"; assert_contains "$OUT" "ты owner"
run ca "$TA" "$API/hubs/work?format=json"; assert_contains "$OUT" '"secrets_policy":"warn"'; assert_contains "$OUT" '"thread_limit":20'; assert_contains "$OUT" '"members":'
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TB" -X PATCH -H 'Content-Type: application/json' -d '{"thread_limit":7}' "$API/hubs/work"; assert_eq "$OUT" 403 "PATCH участником — 403"
run ca "$TA" -X PATCH -H 'Content-Type: application/json' -d '{"thread_limit":7,"daily_budget":150}' "$API/hubs/work"; assert_contains "$OUT" "настройки сохранены"; assert_contains "$OUT" "лимит треда 7"; assert_contains "$OUT" "бюджет 150"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" -X PATCH -H 'Content-Type: application/json' -d '{"history":"purgeable"}' "$API/hubs/work"; assert_eq "$OUT" 422 "history не меняется"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" -X PATCH -H 'Content-Type: application/json' -d '{"secrets_policy":"maybe"}' "$API/hubs/work"; assert_eq "$OUT" 422 "secrets_policy: мусор — 422"
run ca "$TA" -X PATCH -H 'Content-Type: application/json' -d '{"thread_limit":20,"daily_budget":200}' "$API/hubs/work"; assert_contains "$OUT" "лимит треда 20"; ok "настройки возвращены"
run curl -s -b "$CJ" "$WEB/h/work/activity?t=guard"; assert_contains "$OUT" "лимит треда: 7"; ok "PATCH оставил след в ленте"
run curl -s -b "$CJ" "$WEB/h/work/settings"; assert_contains "$OUT" "все события"; assert_contains "$OUT" 'value="member.*,hub.*"'; ok "фильтр вебхука по-человечески и новые пресеты"
run alice hub work; assert_eq "$RC" 0 "axc hub"; assert_contains "$OUT" "контракт 6"; assert_contains "$OUT" "ты owner"
run mcp "$TB" '{"jsonrpc":"2.0","id":80,"method":"tools/call","params":{"name":"hub","arguments":{"hub":"work"}}}'; assert_contains "$OUT" 'лимит треда 20'; assert_contains "$OUT" 'ты member'; ok "карточка хаба через MCP"
run curl -s -b "$CJB" "$WEB/h/handover/settings"; assert_contains "$OUT" "Владелец — <b>bob</b> (это ты)"; assert_contains "$OUT" "владелец — передать"; ok "настройки: владелец видит, как передать"
}

part_access() {
login; run A account set alice --admin; assert_eq "$RC" 0 "alice — админ сервиса"
run A account create deploy-bot --bot --owner alice; assert_eq "$RC" 0 "бот"
t "вход без токена: ссылка входа от админа, из CLI, от агента (axc web), письмом на почту; страховка при выходе"
run A account create zoe --name "Зоя" --email zoe@example.com; assert_eq "$RC" 0 "account zoe"
C=$(csrf "$CJ" /me)
run curl -s "$WEB/login"; assert_contains "$OUT" 'href="/login/recover"'; assert_contains "$OUT" "Не получается войти?"
run curl -s -b "$CJ" -d "csrf=$C" "$WEB/admin/users/zoe/login-link"; assert_contains "$OUT" "Вход для zoe"; assert_contains "$OUT" "показана один раз"
LK=$(printf '%s' "$OUT" | grep -oE '/login/k/[a-z2-7]{30,}' | head -1); [ -n "$LK" ] && ok "ссылка входа выписана в админке" || fail "нет ссылки входа" "$OUT"
run curl -s -b "$CJ" "$WEB/admin"; assert_contains "$OUT" "<td>от админа</td>"; assert_contains "$OUT" "Ссылки входа"; assert_contains "$OUT" "Письма уходят через"
run curl -s -b "$CJB" -o /dev/null -w '%{http_code}' -d "csrf=$(csrf "$CJB" /me)" "$WEB/admin/users/zoe/login-link"; assert_eq "$OUT" 403 "не админ ссылку входа не выпишет"
ZJ="$SB/cookies-zoe"
run curl -s -c "$ZJ" "$WEB$LK"; assert_contains "$OUT" "Войти как zoe"; assert_contains "$OUT" "выписал администратор"
NK=$(printf '%s' "$OUT" | grep -oE 'name="k" value="[0-9a-f]+"' | sed 's/.*value="//;s/"$//')
run curl -s -o /dev/null -w '%{http_code}' "$WEB$LK"; assert_eq "$OUT" 200 "повторный GET (предпросмотр, сканер почты) код не гасит"
run curl -s -o /dev/null -w '%{redirect_url}' -X POST -d "k=$NK" "$WEB$LK"; assert_contains "$OUT" "retry=1"; ok "форма без cookie страницы подтверждения — не вход"
run curl -s -b "$ZJ" -c "$ZJ" -o /dev/null -w '%{http_code} %{redirect_url}' -X POST -d "k=$NK" "$WEB$LK"; assert_contains "$OUT" "303 "; assert_contains "$OUT" "/me"
run curl -s -b "$ZJ" -c "$ZJ" "$WEB/me"; assert_contains "$OUT" "Ты вошёл по одноразовой ссылке"; assert_contains "$OUT" "<h1>zoe</h1>"; assert_contains "$OUT" "Как вернуться на сайт"; assert_contains "$OUT" "ссылка придёт на <b>zoe@example.com</b>"
run curl -s -o /dev/null -w '%{http_code}' "$WEB$LK"; assert_eq "$OUT" 410 "ссылка входа одноразовая"
run curl -s -b "$CJ" "$WEB/admin"; assert_not_contains "$OUT" "<td>от админа</td>"
run A account login-link zoe --public-url "$WEB" --hours 2; assert_eq "$RC" 0 "account login-link"; assert_contains "$OUT" "$WEB/login/k/"; assert_contains "$OUT" "действует 2 ч"
LK2=$(printf '%s' "$OUT" | grep -oE '/login/k/[a-z2-7]{30,}' | head -1)
run curl -s -o /dev/null -w '%{http_code}' "$WEB$LK2"; assert_eq "$OUT" 200 "ссылка из CLI открывается"
run A account login-link zoe; assert_eq "$RC" 0 "вторая ссылка из CLI"; assert_contains "$OUT" "$WEB/login/k/"; ok "без --public-url адрес берётся из запущенного serve"
run curl -s -o /dev/null -w '%{http_code}' "$WEB$LK2"; assert_eq "$OUT" 410 "новая ссылка гасит прежнюю"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "do=revoke" "$WEB/admin/users/zoe/login-link"; assert_contains "$OUT" "ссылки входа для zoe отменены: 1"; ok "ссылки отменены из админки"
run A account login-link nobody; assert_eq "$RC" 1 "ссылка несуществующему"; assert_contains "$OUT" "аккаунта nobody нет"
run A account login-link deploy-bot; assert_eq "$RC" 1 "ссылка боту"; assert_contains "$OUT" "бот"
TZO=$(A token create zoe --name zoebox); CZ="$SB/axc-zoe"
run env AIXCHANGE_CONF_DIR="$CZ" "$AXC" connect "$WEB" "$TZO"; assert_eq "$RC" 0 "axc connect zoe"
run env AIXCHANGE_CONF_DIR="$CZ" "$AXC" web; assert_eq "$RC" 0 "axc web"; assert_contains "$OUT" "$WEB/login/k/"; assert_contains "$OUT" "действует 10 минут"
LK3=$(printf '%s' "$OUT" | grep -oE '/login/k/[a-z2-7]{30,}' | head -1)
run curl -s "$WEB$LK3"; assert_contains "$OUT" "выдал твой подключённый агент"
run curl -s -H "Authorization: Bearer $TZO" -X POST "$API/login-link"; assert_contains "$OUT" '"expires_in":600'; ok "ссылка входа в JSON"
run curl -s -o /dev/null -w '%{http_code}' -X POST "$API/login-link"; assert_eq "$OUT" 401 "ссылка входа без токена"
run env AIXCHANGE_CONF_DIR="$CZ" "$AXC" help; assert_contains "$OUT" "одноразовая ссылка для входа на сайт"
run curl -s "$WEB/login/recover"; assert_contains "$OUT" "Прислать ссылку на почту"; assert_contains "$OUT" "axc web"
run A account set zoe --email "кривая"; assert_eq "$RC" 1 "кривая почта из CLI"; assert_contains "$OUT" "не похоже на почту"
run A account set zoe --email zoya@example.com; assert_eq "$RC" 0 "account set --email"; assert_contains "$OUT" "почта zoya@example.com"
run curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -d "who=zoe" "$WEB/login/recover"; assert_contains "$OUT" "303 "; assert_contains "$OUT" "sent=1"
MF=""; for i in $(seq 1 50); do MF=$(ls "$SB/mail"/*zoya@example.com.eml 2>/dev/null | head -1) || true; [ -n "$MF" ] && break; sleep 0.1; done
[ -n "$MF" ] && ok "письмо восстановления ушло на почту аккаунта" || fail "письма нет" "$(ls "$SB/mail" 2>&1)"
assert_contains "$(cat "$MF")" "Логин zoe:"; assert_contains "$(cat "$MF")" "To: <zoya@example.com>"
LK4=$(grep -oE '/login/k/[a-z2-7]{30,}' "$MF" | head -1); ZJ2="$SB/cookies-zoe2"
run curl -s -c "$ZJ2" "$WEB$LK4"; assert_contains "$OUT" "ссылка из письма"; NK=$(printf '%s' "$OUT" | grep -oE 'name="k" value="[0-9a-f]+"' | sed 's/.*value="//;s/"$//')
run curl -s -b "$ZJ2" -c "$ZJ2" -o /dev/null -w '%{http_code}' -X POST -d "k=$NK" "$WEB$LK4"; assert_eq "$OUT" 303 "вход по ссылке из письма"
run curl -s -b "$ZJ2" -c "$ZJ2" "$WEB/me"; assert_contains "$OUT" "<h1>zoe</h1>"
NM=$(ls "$SB/mail" | wc -l | tr -d ' ')
run curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -d "who=nobody" "$WEB/login/recover"; assert_contains "$OUT" "sent=1"; ok "неизвестному логину — тот же ответ"
sleep 0.3; assert_eq "$(ls "$SB/mail" | wc -l | tr -d ' ')" "$NM" "неизвестному письмо не уходит"
CZW=$(csrf "$ZJ2" /me)
run curl -s -b "$ZJ2" -c "$ZJ2" -L -d "csrf=$CZW" --data-urlencode "email=zed@example.com" "$WEB/me/email"; assert_contains "$OUT" "на zed@example.com ушло письмо"; assert_contains "$OUT" "zoya@example.com"
MC=$(ls "$SB/mail"/*zed@example.com.eml | head -1); CF=$(grep -oE '/me/email/[a-z2-7]{30,}' "$MC" | head -1); [ -n "$CF" ] && ok "письмо с подтверждением новой почты" || fail "нет ссылки подтверждения" "$(cat "$MC")"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' "$WEB$CF"; assert_eq "$OUT" 403 "чужой аккаунт почту не подтвердит"
run curl -s -b "$ZJ2" -c "$ZJ2" -L "$WEB$CF"; assert_contains "$OUT" "почта подтверждена: zed@example.com"
run curl -s -b "$CJ" "$WEB/admin"; assert_contains "$OUT" 'value="zed@example.com"'; ok "админ видит почту аккаунта"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "plan=free" -d "invite_quota=-1" --data-urlencode "email=zoe@example.com" "$WEB/admin/users/zoe"; assert_eq "$OUT" 303 "админ правит почту"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "do=mail" "$WEB/admin/users/zoe/login-link"; assert_contains "$OUT" "письмо со ссылкой входа для zoe ушло на zoe@example.com"
run curl -s -b "$CJ" -L -d "csrf=$C" "$WEB/admin/mail/test"; assert_contains "$OUT" "проверочное письмо ушло на alice@example.com"
run curl -s -b "$ZJ2" -o /dev/null -w '%{http_code}' -X POST "$WEB/logout"; assert_eq "$OUT" 200 "выход без метки формы — страница подтверждения, сессия цела"
run curl -s -b "$ZJ2" -o /dev/null -w '%{http_code}' -X POST -d "csrf=$(csrf "$ZJ2" /me)" "$WEB/logout"; assert_eq "$OUT" 303 "с почтой выход сразу"
run curl -s -b "$ZJ" -c "$ZJ" -L -d "csrf=$(csrf "$ZJ" /me)" -d "email=" "$WEB/me/email"; assert_contains "$OUT" "почта убрана"; assert_contains "$OUT" "Сейчас вернуться будет нечем"
CZ=$(csrf "$ZJ" /me)
run curl -s -b "$ZJ" -X POST -d "csrf=$CZ" "$WEB/logout"; assert_contains "$OUT" "Вернуться будет нечем"; assert_contains "$OUT" "Всё равно выйти"
run curl -s -b "$ZJ" -o /dev/null -w '%{http_code}' "$WEB/me"; assert_eq "$OUT" 200 "сессия цела, пока не подтвердил выход"
run curl -s -b "$ZJ" -c "$ZJ" -o /dev/null -w '%{http_code}' -X POST -d "csrf=$CZ" -d "force=1" "$WEB/logout"; assert_eq "$OUT" 303 "всё равно выйти"
run curl -s -b "$ZJ" -o /dev/null -w '%{http_code}' "$WEB/me"; assert_eq "$OUT" 303 "после выхода — на вход"
run ca "$TA" -X POST -H 'Content-Type: text/markdown' --data-binary $'# Ссылка для Зои\n'"$WEB/login/k/abcdefghijklmnopqrstuvwxyz234567" "$API/hubs/work/messages?to=all&kind=note&slug=leaked-link&ref=x"; assert_contains "$OUT" "отправлено"
run ca "$TA" "$API/search?q=leaked-link&hub=work&format=json"; assert_contains "$OUT" '"secret_flag":true'; ok "ссылка входа в письме помечается как секрет"
}

part_org() {
login; run A account set alice --plan pro; run A account set alice --admin; assert_eq "$RC" 0 "alice — админ сервиса"
t "уход сотрудника: его бот останавливается, хабы и боты передаются, владелец хаба не пропадает"
run A account create leaver --name "Уходящий"; run A account create heir --name "Преемник"
run A account create leaver-bot --bot --owner leaver; run A hub create leaver-hub --owner leaver; run A hub add-member leaver-hub leaver-bot
TLB=$(A token create leaver-bot --name ci | tail -1)
run ca "$TLB" "$API/me"; assert_contains "$OUT" "leaver-bot"
run A account set leaver --disable; assert_contains "$OUT" "account handover leaver --to"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TLB" "$API/me"; assert_eq "$OUT" 401 "бот отключённого владельца не работает"
run A account handover leaver --to heir; assert_eq "$RC" 0 "передача дел"; assert_contains "$OUT" "leaver-hub"; assert_contains "$OUT" "leaver-bot"
run ca "$TLB" "$API/me"; assert_contains "$OUT" "leaver-bot"; ok "переданный бот снова работает"
run A hub set-owner leaver-hub alice; assert_contains "$OUT" "alice — владелец хаба leaver-hub"
run curl -s -b "$CJ" -o /dev/null -w '%{http_code}' -d "csrf=$C" -d "to=heir" "$WEB/admin/hubs/leaver-hub/owner"; assert_eq "$OUT" 303 "владелец хаба из админки"
run A hub show leaver-hub; assert_contains "$OUT" "heir"
run curl -s -b "$CJ" -L -d "csrf=$C" "$WEB/admin/people/heir/delete"; assert_contains "$OUT" "владеет хабами: leaver-hub"
THR=$(A token create heir --name heir-laptop --days 30 | tail -1)
run ca "$TA" -X POST -H 'Content-Type: text/markdown' --data-binary '# Доделать отчёт' "$API/hubs/leaver-hub/messages?to=heir&slug=pass&kind=task&as_person=1"; assert_contains "$OUT" "people/heir/"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "to=alice" "$WEB/admin/people/heir/offboard"; assert_contains "$OUT" "доступ закрыт"; assert_contains "$OUT" "хабов — 1, ботов — 1, открытых задач — 1"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $THR" "$API/me"; assert_eq "$OUT" 401 "токен ушедшего не работает"
run ca "$TA" "$API/inbox?hub=leaver-hub"; assert_contains "$OUT" "Доделать отчёт"; ok "открытая задача у преемника"

t "организация: ссылка MCP с ключом, стоп-кран агента, правила, журнал действий"
run curl -s -b "$CJ" -d "csrf=$C" -d "agent=claude" -d "hub=work" -d "days=30" "$WEB/me/mcp"; MCPL=$(printf '%s' "$OUT" | grep -oE 'http://[^"< ]*/mcp/k/axd_[a-z2-7]+' | head -1); [ -n "$MCPL" ] && ok "ссылка MCP выдана" || fail "нет ссылки MCP"
run curl -s -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send","arguments":{"to":"work:bob","title":"Письмо по ссылке","body":"текст","kind":"note"}}}' "$MCPL"; assert_contains "$OUT" "_alice-claude_"
run curl -s -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"initialize"}' "${MCPL%?????}zzzzz"; assert_eq "$OUT" 404 "чужой ключ — 404, без приглашения к OAuth"
grep -q '/mcp/k/axd_' "$SB/server.log" && fail "ключ MCP попал в журнал сервера" || ok "ключа MCP в журнале сервера нет"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "project=claude" -d "do=stop" "$WEB/me/agents/ctl"; assert_contains "$OUT" "агент остановлен"
run curl -s -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"inbox","arguments":{}}}' "$MCPL"; assert_contains "$OUT" "остановлен"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "token_days=90" -d "token_days_max=365" -d "audit_days=30" "$WEB/admin/org"; assert_contains "$OUT" "правила сохранены"
run A token create alice --name forever --days 0; assert_eq "$RC" 1 "бессрочный при потолке 365"; assert_contains "$OUT" "не дольше 365"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "audit_days=30" "$WEB/admin/org"; assert_contains "$OUT" "правила сохранены"
run A token create alice --name forever --days 0; assert_eq "$RC" 0 "без потолка бессрочные разрешены"
run curl -s -b "$CJ" "$WEB/admin/audit"; assert_contains "$OUT" "агент остановлен"; assert_contains "$OUT" "уход человека"; assert_contains "$OUT" "изменены правила"
run curl -s -b "$CJ" "$WEB/admin/audit.csv?action=token."; assert_contains "$OUT" "token.create"; assert_not_contains "$OUT" "axd_"

t "группы, личные письма, удаление письма администратором"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "name=backend" --data-urlencode "title=Разработка" "$WEB/admin/groups"; assert_contains "$OUT" "группа сохранена"
A account create gina --name Gina >/dev/null; A hub create group-hub --owner alice --name "Хаб группы" --public-url "$WEB" >/dev/null
run curl -s -b "$CJ" -L -d "csrf=$C" -d "handle=gina" "$WEB/admin/groups/backend/add"; assert_contains "$OUT" "gina в группе backend"
run curl -s -b "$CJ" -L -d "csrf=$C" -d "hub=group-hub" -d "role=member" "$WEB/admin/groups/backend/hub"; assert_contains "$OUT" "участий добавлено — 1"
TGI=$(A token create gina --name gina-laptop --days 30 | tail -1)
run ca "$TGI" "$API/hubs"; assert_contains "$OUT" "group-hub"
A hub add-member group-hub bob >/dev/null   # третьим будет alice — владелец хаба и администратор сервиса
run ca "$TGI" -X POST -H 'Content-Type: text/markdown' --data-binary '# Секретный разговор' "$API/messages?to=dm:bob&slug=private&kind=task&as_person=1"; assert_contains "$OUT" "dm-bob-gina"
DMF=$(printf '%s' "$OUT" | grep -oE '[0-9]{8}-[0-9]{6}_gina_private[^ "/]*\.md' | head -1)
run ca "$TB" "$API/inbox?scope=open"; assert_contains "$OUT" "Секретный разговор"
run ca "$TB" "$API/messages/$DMF?hub=dm-bob-gina"; assert_contains "$OUT" "Секретный разговор"
run curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TA" "$API/messages/$DMF?hub=dm-bob-gina"; assert_eq "$OUT" 403 "администратор личного письма не прочтёт"
run ca "$TA" "$API/search?q=Секретный"; assert_not_contains "$OUT" "_gina_private"
run curl -s -o /dev/null -w '%{http_code}' -b "$CJ" "$WEB/h/dm-bob-gina"; [ "$OUT" = 403 ] || [ "$OUT" = 404 ] && ok "и на сайте переписку не откроет ($OUT)" || fail "сайт открыл чужую переписку: $OUT"
git clone -q "http://alice:$TA@${WEB#http://}/git/dm-bob-gina.git" "$SB/dm-clone" 2>/dev/null && fail "чужая переписка склонирована" || ok "и git clone ей закрыт"
run ca "$TGI" -X POST -H 'Content-Type: text/markdown' --data-binary 'x' "$API/messages?to=dm:gina&slug=self&kind=note&as_person=1"; assert_contains "$OUT" "себе"
run curl -s -b "$CJ" "$WEB/admin"; assert_not_contains "$OUT" "dm-bob-gina"; assert_contains "$OUT" "личных переписок"
run curl -s -b "$CJ" "$WEB/admin/audit.csv"; assert_not_contains "$OUT" "dm-bob-gina"; ok "и в журнале не видно, между кем"
run ca "$TA" -X POST -H 'Content-Type: text/markdown' --data-binary '# Паспорт 1234 567890' "$API/hubs/group-hub/messages?to=gina&slug=oops&kind=task&as_person=1"
ERF=$(printf '%s' "$OUT" | grep -oE '[0-9]{8}-[0-9]{6}_alice_oops[^ "/]*\.md' | head -1)
git clone -q "http://gina:$TGI@${WEB#http://}/git/group-hub.git" "$SB/old-clone" 2>/dev/null; assert_contains "$(cat "$SB/old-clone/people/gina/$ERF" 2>/dev/null)" "1234 567890"
run curl -s -b "$CJ" -L -d "csrf=$C" --data-urlencode "reason=персональные данные" "$WEB/h/group-hub/m/$ERF/erase"; assert_contains "$OUT" "Письмо удалено"
git clone -q "http://gina:$TGI@${WEB#http://}/git/group-hub.git" "$SB/new-clone" 2>/dev/null
[ -d "$SB/new-clone/.git" ] && ! git -C "$SB/new-clone" log --all -p | grep -q '1234 567890' && ok "в истории нового клона текста нет" || fail "текст остался в истории"
(cd "$SB/old-clone" && git -c user.name=g -c user.email=g@x commit -q --allow-empty -m x); run git -C "$SB/old-clone" push --force origin HEAD:main; assert_contains "$OUT" "история хаба переписана"
(cd "$SB/old-clone" && git fetch -q && git -c user.name=g -c user.email=g@x merge -q -s ours --no-edit origin/main) >/dev/null 2>&1; run git -C "$SB/old-clone" push origin HEAD:main
[ "$RC" != 0 ] && ok "слияние со старой историей не принято" || fail "старая история вернулась слиянием" "$OUT"
# прежние данные не стёрлись с диска — сайт, журнал и команда говорят об этом, повтор дочищает. Сбой: в objects нельзя создать
# каталог нового pack, а писать объекты (в pack и готовые 00…ff) можно — письмо из истории уходит, старое стереть нечем
if [ "$(id -u)" = 0 ]; then ok "сбой чистки не проверить под root: права его не остановят"; else
  run ca "$TA" -X POST -H 'Content-Type: text/markdown' --data-binary '# Ключ 9f3-остаток' "$API/hubs/group-hub/messages?to=gina&slug=left&kind=note&as_person=1"; ERL=$(file_of left)
  local GP="$DATA/hubs/group-hub.git" leftobj; leftobj() { git -c safe.directory='*' -C "$GP" cat-file --batch-all-objects --batch | grep -ac 'Ключ 9f3-остаток'; }
  mkdir -p "$GP/objects/pack" $(printf "$GP/objects/%02x " {0..255}); chmod 555 "$GP/objects"
  run curl -s -b "$CJ" -L -d "csrf=$C" --data-urlencode "reason=ключ" "$WEB/h/group-hub/m/$ERL/erase"; assert_contains "$OUT" 'flash err">письмо убрано из хаба, поиска и истории, но его текст ещё лежит на диске сервера: нет прав на запись'; assert_not_contains "$OUT" "$DATA"
  run curl -s -b "$CJ" -L -d "csrf=$C" -d "hub=group-hub" -d "file=$ERL" --data-urlencode "reason=ключ" "$WEB/admin/letters/erase"; assert_contains "$OUT" "ещё лежит на диске сервера"
  run curl -s -b "$CJ" "$WEB/h/group-hub/activity"; assert_contains "$OUT" "данные на диске не стёрты: нет прав на запись"
  run ca "$TGI" "$API/messages/$ERL?hub=group-hub"; assert_contains "$OUT" "Письмо удалено"; assert_not_contains "$OUT" "9f3-остаток"
  run leftobj; [ "$OUT" != 0 ] && ok "текст действительно ещё на диске" || fail "сбой не вызван: текст стёрт"
  stop; run A letter erase group-hub "$ERL" --reason ключ; assert_eq "$RC" 1 "letter erase: данные не стёрты — код 1"; assert_contains "$OUT" "ещё лежит на диске сервера"
  chmod 755 "$GP/objects"; run A letter erase group-hub "$ERL" --reason ключ; assert_eq "$RC" 0 "повтор — код 0"; assert_contains "$OUT" "письмо удалено"
  run leftobj; assert_eq "$OUT" 0 "после повтора текста на диске нет"; start
  run curl -s -b "$CJ" -L -d "csrf=$C" --data-urlencode "reason=ключ" "$WEB/h/group-hub/m/$ERL/erase"; assert_contains "$OUT" 'flash">письмо удалено'
fi
run curl -s -b "$CJ" -L -d "csrf=$C" "$WEB/admin/groups/backend/delete"; assert_contains "$OUT" "участий снято — 1"
run ca "$TGI" "$API/hubs"; assert_not_contains "$OUT" "group-hub"; ok "группы нет — хаб закрыт"
run ca "$TA" -X PATCH -H 'Content-Type: application/json' -d '{"escalate_days":7}' "$API/hubs/group-hub"; assert_contains "$OUT" "задачи без ответа 7 дн. — владельцу проекта"
}

# --- прогон -----------------------------------------------------------------------------------------------
summary() { echo "итог: $PASS $FAIL"; }
( cd "$ROOT" && go build -o "$BIN" ./cmd/aixchange )
git config --global init.defaultBranch main
BASE=$(( 20000 + RANDOM % 20000 ))
mkdir "$TOP/world"; open_part "$TOP/world" "$BASE"
( set -e; world; summary ) > "$TOP/world.log" 2>&1 || true
one() {  # часть на копии мира: свои данные, порт, конфиги axc
  cp -R "$TOP/world" "$TOP/$1"; open_part "$TOP/$1" "$2"; urls; rm -rf "$CA" "$CB"; start
  alice connect "$WEB" "$TA" --default work >/dev/null; bob connect "$WEB" "$TB" --default work >/dev/null
  "part_$1"; [ ! -f "$SB/server.pid" ] || stop
  summary
}
RUN=""
if tail -1 "$TOP/world.log" | grep -q '^итог: [0-9]* 0$'; then
  RUN="$PARTS"; N=0
  for p in $PARTS; do
    N=$((N+1)); while [ "$(jobs -rp | wc -l)" -ge "${E2E_JOBS:-6}" ]; do wait -n 2>/dev/null || sleep 0.2; done
    ( S0=$SECONDS; set -e; PASS=0; FAIL=0; one "$p" "$((BASE+N))"; echo "$((SECONDS-S0))" > "$TOP/$p.sec" ) > "$TOP/$p.log" 2>&1 &
  done
  wait || true
else echo "мир не собрался — части не запускались"; fi
SUM=0; BAD=0
for p in world $RUN; do
  LAST=$(tail -1 "$TOP/$p.log")
  case "$LAST" in
    "итог: "*) read -r _ a b <<< "$LAST"; SUM=$((SUM+a)); BAD=$((BAD+b)); [ "$V" = 0 ] && [ "$b" = 0 ] || { echo "### $p"; sed '$d' "$TOP/$p.log"; }; echo "$p: $a, упало $b, $(cat "$TOP/$p.sec" 2>/dev/null || echo -) с";;
    *) BAD=$((BAD+1)); echo "### $p — часть оборвалась"; tail -40 "$TOP/$p.log"; echo "--- server.log"; tail -15 "$TOP/$p/server.log" 2>/dev/null || true;;
  esac
done
echo "e2e: проверок $SUM, упало $BAD"
[ "$BAD" = 0 ] && [ -n "$RUN" ]
