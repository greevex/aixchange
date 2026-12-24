#!/usr/bin/env bash
# Тест клиента axc (plugin/bin/axc) на заглушках curl, sleep и date (tests/axc/stub): сети и сервера не нужно.
# Проверяет клиентскую сторону контракта API 0.6: личность (project / dir+repo+auto / ничего), strict и as_person,
# очистку origin, reply-заметку, токен не в аргументах curl, коды выхода, повторы с тем же Idempotency-Key,
# wait, режим хука, выбор хаба, разбор конфига, connect.
# Запуск: bash tests/axc/run.sh [-v]   (Linux, macOS, WSL, Git Bash на Windows)
# Идёт частями одновременно (AXC_JOBS, по умолчанию 6); -v — подряд, одним процессом.
set -u
VERBOSE=0; [ "${1:-}" != -v ] || VERBOSE=1
HERE="${AXC_HERE:-$(cd "$(dirname "$0")" && pwd)}"
if [ -z "${AXC_HERE:-}" ] && [ "$VERBOSE" = 0 ]; then
  N="${AXC_JOBS:-6}"; P=$(mktemp -d "${TMPDIR:-/tmp}/axc-parts.XXXXXX") || exit 1
  trap 'rm -rf "$P"' EXIT
  # часть — общее начало (до первого t "…), свои соседние тесты и итог
  awk -v n="$N" -v p="$P" '
    { l[NR] = $0 } /^t "/ { b[++c] = NR; w[c] = 0 } /^# --- итог/ { fin = NR } c { w[c] += gsub(/run /, "run ") + 1 }
    END {
      for (i = 1; i <= c; i++) total += w[i]
      for (i = 1; i <= c; i++) { k = int(acc * n / total) + 1; if (k > n) k = n; part[i] = k; acc += w[i] }
      for (k = 1; k <= n; k++) {
        f = p "/" k ".sh"
        for (j = 1; j < b[1]; j++) print l[j] > f
        for (i = 1; i <= c; i++) if (part[i] == k) { e = (i < c ? b[i+1] : fin); for (j = b[i]; j < e; j++) print l[j] > f }
        for (j = fin; j <= NR; j++) print l[j] > f
      }
    }' "$0"
  for k in $(seq "$N"); do ( rc=0; AXC_HERE="$HERE" bash "$P/$k.sh" > "$P/$k.log" 2>&1 || rc=$?; echo "$rc" > "$P/$k.rc" ) & done; wait
  RCS=0 SUM=0 BAD=0
  for k in $(seq "$N"); do
    sed '$d' "$P/$k.log"; LAST=$(tail -1 "$P/$k.log")
    case "$LAST" in "axc "*": проверок "*", провалено "*) x="${LAST#*: проверок }"; SUM=$((SUM + ${x%%,*})); BAD=$((BAD + ${LAST##* }));; *) echo "часть $k оборвалась: $LAST"; RCS=1;; esac
    [ "$(cat "$P/$k.rc")" = 0 ] || RCS=1
  done
  echo "axc: проверок $SUM, провалено $BAD (частей: $N)"; exit "$RCS"
fi
AXC="$(cd "$HERE/../../plugin/bin" && pwd)/axc"
[ -f "$AXC" ] || { echo "нет $AXC" >&2; exit 1; }
V=$(sed -n 's/^VERSION="\(.*\)"$/\1/p' "$AXC")

W=$(mktemp -d "${TMPDIR:-/tmp}/axc-test.XXXXXX") || exit 1
W=$(cd "$W" && pwd -P)
trap 'cd /; rm -rf "$W"' EXIT
AXC_REAL_DATE=$(command -v date); export AXC_REAL_DATE
REAL_SLEEP=$(command -v sleep)
mkdir -p "$W/bin" "$W/home" "$W/tmp" "$W/outside"
cp "$HERE/stub/curl" "$HERE/stub/sleep" "$HERE/stub/date" "$W/bin/"
# команды системы и других агентов: только записывают вызов в $AXC_T/ran — настоящие плагины, автозапуск и уведомления тест не трогает
for c in claude codex qwen notify-send osascript launchctl nohup powershell.exe reg.exe conhost.exe; do
  printf '#!/usr/bin/env bash\n{ printf "%%s" "%s"; printf " [%%s]" "$@"; echo; } >> "$AXC_T/ran"\n[ ! -f "$AXC_T/fail-%s" ]\n' "$c" "$c" > "$W/bin/$c"
done
chmod +x "$W/bin/"*
export PATH="$W/bin:$PATH" HOME="$W/home" TMPDIR="$W/tmp" GIT_CONFIG_NOSYSTEM=1 GIT_CEILING_DIRECTORIES="$W"
unset AIXCHANGE_HUB AIXCHANGE_HUBS AIXCHANGE_PROJECT AXC_PROJECT AXC_T AXC_OS CLAUDE_PID CLAUDE_CODE_SESSION_ATTENDED CLAUDE_CODE_ENTRYPOINT COPILOT_HOME OPENCODE_CONFIG_DIR XDG_CONFIG_HOME PLUGIN_ROOT
OUTSIDE="$W/outside"
TOKEN=axd_SECRETtok123
URLB=https://axc.test

# репозиторий проекта myproj: origin с учётными данными, worktree, документы для паспорта
REPO="$W/src/myproj" WT="$W/src/myproj-wt"
mkdir -p "$REPO/sub"
git -C "$REPO" init -q
git -C "$REPO" remote add origin 'https://bob:s3cret@github.com/acme/myproj.git'
: > "$REPO/AGENTS.md"; : > "$REPO/CLAUDE.md"
git -C "$REPO" -c user.name=t -c user.email=t@t.t commit -q --allow-empty -m init
git -C "$REPO" worktree add -q "$WT" -b wt 2>/dev/null || { echo "не завести worktree" >&2; exit 1; }

# --- обвязка ------------------------------------------------------------------------------------------
PASS=0 FAILS=0 TN=0 NAME="" RC=0 T=""
t() {  # <имя теста>: чистый каталог, конфиг с токеном, cwd вне репозитория
  NAME="$1"; TN=$((TN + 1)); T="$W/t$TN"
  mkdir -p "$T/resp" "$T/conf"
  export AXC_T="$T" AIXCHANGE_CONF_DIR="$T/conf"
  printf 'url = %s\ntoken = %s\n' "$URLB" "$TOKEN" > "$T/conf/config"
  cd "$OUTSIDE"
  [ "$VERBOSE" = 0 ] || echo "== $NAME"
}
tt() { t "$@"; }   # опирается на предыдущий тест: остаётся с ним в одной части
resp() {  # <N|default> <код> [тело] [строка заголовка...]
  local n="$1"; printf '%s' "$2" > "$T/resp/$n.code"; shift 2
  if [ $# -gt 0 ]; then printf '%s\n' "$1" > "$T/resp/$n.body"; shift; fi
  if [ $# -gt 0 ]; then printf '%s\n' "$@" > "$T/resp/$n.headers"; fi
}
resp_raw() { printf '%s' "$2" > "$T/resp/$1.code"; printf '%s' "$3" > "$T/resp/$1.body"; }   # тело без \n
resp_rc() { printf '%s' "$2" > "$T/resp/$1.rc"; }                                            # код выхода curl
run() {  # axc с аргументами; stdin — от вызывающего; → RC, $T/out, $T/err
  RC=0; bash "$AXC" "$@" > "$T/out" 2> "$T/err" || RC=$?
  [ "$VERBOSE" = 0 ] || { echo "   \$ axc $* → $RC"; sed 's/^/     | /' "$T/out" "$T/err"; }
  secret_not "$TOKEN"
}
ok() { PASS=$((PASS + 1)); [ "$VERBOSE" = 0 ] || echo "   ok  $1"; }
bad() {
  FAILS=$((FAILS + 1)); echo "FAIL  $NAME: $1"
  echo "      код $RC"; sed 's/^/      out: /' "$T/out" 2>/dev/null; sed 's/^/      err: /' "$T/err" 2>/dev/null
  local f; for f in "$T"/calls/*.url; do [ -f "$f" ] && echo "      вызов ${f##*/}: $(cat "${f%.url}.method") $(cat "$f")"; done
  return 0
}
ncalls() { local n=0; [ ! -f "$T/n" ] || n=$(cat "$T/n"); if [ "$n" = "$1" ]; then ok "вызовов curl: $1"; else bad "вызовов curl $n, а ждали $1"; fi; }
rc_is() { if [ "$RC" = "$1" ]; then ok "код $1"; else bad "код $RC, а ждали $1"; fi; }
U=""
url_of() { U=""; [ ! -f "$T/calls/$1.url" ] || U=$(cat "$T/calls/$1.url"); }
path_is() {  # <N> <путь без query>
  url_of "$1"; local p="${U%%\?*}"
  if [ "$p" = "$URLB$2" ] || [ "${p#*://*/}" = "${2#/}" ]; then ok "вызов $1: $2"; else bad "вызов $1: путь $p, а ждали $2"; fi
}
method_is() { local m; m=$(cat "$T/calls/$1.method" 2>/dev/null); if [ "$m" = "$2" ]; then ok "вызов $1: $2"; else bad "вызов $1: метод $m, а ждали $2"; fi; }
qhas() {  # <N> <имя=значение (url-кодированное)>...
  local n="$1" p; shift; url_of "$n"
  for p in "$@"; do case "$U&" in *"?$p&"*|*"&$p&"*) ok "вызов $n: $p";; *) bad "вызов $n без $p: $U";; esac; done
}
qnot() {  # <N> <имя параметра>...
  local n="$1" p; shift; url_of "$n"
  for p in "$@"; do case "$U" in *"?$p="*|*"&$p="*) bad "вызов $n с лишним $p: $U";; *) ok "вызов $n без $p";; esac; done
}
arg_has() { if grep -qxF -- "$2" "$T/calls/$1.args" 2>/dev/null; then ok "вызов $1: аргумент «$2»"; else bad "вызов $1 без аргумента «$2»"; fi; }
arg_not() { if grep -qF -- "$2" "$T/calls/$1.args" 2>/dev/null; then bad "вызов $1 с аргументом «$2»"; else ok "вызов $1 без «$2»"; fi; }
arg_val() { AV=$(sed -n "s/^$2//p" "$T/calls/$1.args" 2>/dev/null | head -1); }   # <N> <префикс> → AV
k_has() { if grep -qF -- "$2" "$T/calls/$1.K" 2>/dev/null; then ok "вызов $1: в -K «$2»"; else bad "вызов $1: в файле -K нет «$2»"; fi; }
stdin_is() {
  local got=""; [ ! -f "$T/calls/$1.stdin" ] || got=$(cat "$T/calls/$1.stdin")
  if [ "$got" = "$2" ]; then ok "вызов $1: тело"; else bad "вызов $1: тело «$got», а ждали «$2»"; fi
}
secret_not() {  # строка не должна попасть ни в аргументы, ни в адрес запросов
  [ -d "$T/calls" ] || return 0
  if cat "$T"/calls/*.args 2>/dev/null | grep -qF -- "$1"; then bad "«$1» в аргументах curl (виден в ps)"; fi
}
has() { if grep -qF -- "$2" "$T/$1"; then ok "$1: «$2»"; else bad "в $1 нет «$2»"; fi; }
hasnt() { if grep -qF -- "$2" "$T/$1"; then bad "в $1 лишнее «$2»"; else ok "$1 без «$2»"; fi; }
empty() { if [ -s "$T/$1" ]; then bad "$1 не пуст"; else ok "$1 пуст"; fi; }
sleeps_are() {
  local got=""; [ ! -f "$T/sleeps" ] || got=$(tr '\n' ' ' < "$T/sleeps")
  if [ "${got% }" = "$1" ]; then ok "паузы: ${1:-нет}"; else bad "паузы «${got% }», а ждали «$1»"; fi
}

# хуки, уведомления, setup
JCWD="$REPO"
if command -v cygpath >/dev/null 2>&1; then JCWD=$(cygpath -w "$REPO"); JCWD="${JCWD//\\/\\\\}"; fi
hook_json() { printf '{"session_id":"s-1","hook_event_name":"%s","cwd":"%s","source":"startup"}' "$1" "$JCWD" > "$T/hook.json"; }

wake() { AXC_OS=linux CLAUDE_PID=$$ run hook claude --wake; }
conf_is() { if grep -qx "$1" "$T/conf/config"; then ok "конфиг: $1"; else bad "в конфиге нет «$1»: $(cat "$T/conf/config")"; fi; }
ran() { if grep -qF -- "$1" "$T/ran" 2>/dev/null; then ok "запущено: $1"; else bad "не запускалось «$1»: $(cat "$T/ran" 2>/dev/null)"; fi; }
ran_not() { if grep -qF -- "$1" "$T/ran" 2>/dev/null; then bad "лишний запуск «$1»"; else ok "не запускалось: $1"; fi; }

SKILLT=$'---\nname: exchange\n---\n# правила'
fj() {  # <файл>: разбирается ли JSON (python3, если есть)
  [ -f "$1" ] || { bad "нет файла $1"; return 0; }
  command -v python3 >/dev/null 2>&1 || { ok "JSON не проверен: нет python3"; return 0; }
  python3 -c 'import json,sys; json.load(open(sys.argv[1],encoding="utf-8"))' "$1" 2>/dev/null && ok "JSON: ${1##*/}" || bad "не JSON: $1: $(cat "$1")"
}

# --- личность: кто пишет --------------------------------------------------------------------------------
t "вне репозитория — без project, dir, repo, auto"
run inbox < /dev/null
rc_is 0; ncalls 1; path_is 1 /v1/inbox; method_is 1 GET; qnot 1 project dir repo auto strict as_person

t "в репозитории — dir, repo без учётных данных, auto, docs"
cd "$REPO"; run inbox < /dev/null
qhas 1 dir=myproj 'repo=https%3A%2F%2Fgithub.com%2Facme%2Fmyproj.git' auto=1 docs=CLAUDE.md
qnot 1 project strict; secret_not s3cret

t "в подкаталоге и в worktree — имя основного репозитория"
cd "$REPO/sub"; run inbox < /dev/null; qhas 1 dir=myproj auto=1
cd "$WT"; run inbox < /dev/null; qhas 2 dir=myproj auto=1

t "проект назван явно — project="
cd "$REPO"; run inbox --project api < /dev/null; qhas 1 project=api auto=1; qnot 1 dir repo
cd "$OUTSIDE"
AIXCHANGE_PROJECT=bot run inbox < /dev/null; qhas 2 project=bot; qnot 2 auto dir repo
AXC_PROJECT=bot2 run inbox < /dev/null; qhas 3 project=bot2

t "git config aixchange.project — project=; прежний ключ xchg.project читается, но уступает"
git -C "$REPO" config xchg.project main
cd "$REPO"; run inbox < /dev/null; qhas 1 project=main auto=1; qnot 1 dir
git -C "$REPO" config aixchange.project core; run inbox < /dev/null; qhas 2 project=core
git -C "$REPO" config --unset xchg.project; git -C "$REPO" config --unset aixchange.project

t "origin с токеном; ssh-адрес не трогается"
git -C "$REPO" remote set-url origin 'https://ghp_LEAKtok@github.com/acme/myproj.git'
cd "$REPO"; run inbox < /dev/null
qhas 1 'repo=https%3A%2F%2Fgithub.com%2Facme%2Fmyproj.git'; secret_not ghp_LEAKtok
git -C "$REPO" remote set-url origin 'git@github.com:acme/myproj.git'
run inbox < /dev/null; qhas 2 'repo=git%40github.com%3Aacme%2Fmyproj.git'
git -C "$REPO" remote set-url origin 'https://bob:s3cret@github.com/acme/myproj.git'

# --- запись: strict, as_person, reply, forward ---------------------------------------------------------
t "send — POST /v1/messages со strict=1 и личностью; хаб не назван — без hub"
cd "$REPO"; run send bob task-1 <<< "# Задача"
rc_is 0; path_is 1 /v1/messages; method_is 1 POST
qhas 1 to=bob slug=task-1 kind=task strict=1 dir=myproj auto=1; qnot 1 hub as_person
arg_has 1 'Content-Type: text/markdown; charset=utf-8'; stdin_is 1 "# Задача"
arg_val 1 'Idempotency-Key: '; [ -n "$AV" ] && ok "Idempotency-Key есть" || bad "нет Idempotency-Key"

t "--as-person — as_person=1 без параметров личности; вместе с --project — код 2"
cd "$REPO"; run post bob note-1 --as-person <<< "# Заметка"
rc_is 0; qhas 1 kind=note as_person=1; qnot 1 strict dir repo auto project docs
run send bob x --project api --as-person <<< "# x"; rc_is 2
run send bob x --as-person --project api <<< "# x"; rc_is 2; ncalls 1

t "send с хабом: префикс при AIXCHANGE_HUB, --hub, git config aixchange.hub"
cd "$OUTSIDE"; resp 1 200 $'work         full       seq 3  Работа\nhome         full       seq 1  Личный'
AIXCHANGE_HUB=work run send home:bob x <<< "# x"
path_is 2 /v1/messages; qhas 2 hub=home to=bob
run send bob y --hub work <<< "# y"; qhas 3 hub=work to=bob; qnot 3 default_hub
git -C "$REPO" config aixchange.hub work; cd "$REPO"; run send bob z <<< "# z"; qhas 4 hub=work
git -C "$REPO" config --unset aixchange.hub

t "reply — заметка по умолчанию, --task — задача, --note молча"
run reply work:inbox/bob/2026-12-01-x.md ok <<< "# Ответ"
rc_is 0; path_is 1 /v1/messages/2026-12-01-x.md/reply; qhas 1 slug=ok kind=note hub=work strict=1
run reply inbox/bob/2026-12-01-x.md ok --task <<< "# Ответ"; qhas 2 kind=task; qnot 2 hub
run reply 2026-12-01-x.md ok --note <<< "# Ответ"; qhas 3 kind=note; path_is 3 /v1/messages/2026-12-01-x.md/reply
run reply 2026-12-01-x.md ok --done <<< "# Готово"; qhas 4 done=1 kind=note

t "forward — пояснение телом, а не в адресе"
run forward work:inbox/me/2026-a.md me:@api:alice --note "смотри раздел 2" < /dev/null
rc_is 0; path_is 1 /v1/messages/2026-a.md/forward; qhas 1 'to=me%3A%40api%3Aalice' hub=work strict=1; qnot 1 note
stdin_is 1 "смотри раздел 2"; arg_has 1 'Content-Type: text/plain; charset=utf-8'

t "escalate и secret put — strict=1"
run escalate need-help <<< "без заголовка"
rc_is 0; path_is 1 /v1/messages; qhas 1 to=me kind=task slug=need-help strict=1
head -1 "$T/calls/1.stdin" | grep -qx '# Нужен человек' && ok "заголовок подставлен" || bad "нет заголовка «# Нужен человек»"
resp 2 200 "work         full       seq 3  Работа"
run secret put work:bob --label db <<< "pa55"
rc_is 0; path_is 3 /v1/vault; qhas 3 hub=work to=bob label=db once=1 strict=1; stdin_is 3 "pa55"

t "пустое тело — код 2 без запроса"
run send bob x <<< "   "; rc_is 2; has err "пустое"
run reply a.md ok < /dev/null; rc_is 2; ncalls 0

# --- надёжность: повторы, Retry-After, переадресация ---------------------------------------------------
t "503, 503, 200 — повторы с тем же Idempotency-Key и тем же телом"
resp 1 503 "перезапуск"; resp 2 503 "перезапуск"; resp 3 200 "отправлено: work:inbox/bob/2026-12-17-x.md"
run send bob x <<< "# x"
rc_is 0; ncalls 3; sleeps_are "1 3"; has out "отправлено"
arg_val 1 'Idempotency-Key: '; k1="$AV"; arg_val 2 'Idempotency-Key: '; k2="$AV"; arg_val 3 'Idempotency-Key: '; k3="$AV"
[ -n "$k1" ] && [ "$k1" = "$k2" ] && [ "$k2" = "$k3" ] && ok "ключ один: $k1" || bad "ключи разные: $k1 $k2 $k3"
stdin_is 3 "# x"

t "--idem — свой ключ; 503 четыре раза — код 1 после трёх повторов"
resp default 503 "сервис перезапускается"
run send bob x --idem my-key-1 <<< "# x"
rc_is 1; ncalls 4; sleeps_are "1 3 5"; arg_has 4 'Idempotency-Key: my-key-1'; has err "перезапускается"

t "429 с Retry-After ≤ 10 — один повтор; > 10 — сразу ошибка"
resp 1 429 "слишком часто" "Retry-After: 2"; resp 2 200 "work  task  inbox/x/2026-a.md"
run inbox < /dev/null; rc_is 0; ncalls 2; sleeps_are "2"
resp 3 429 "слишком часто" "Retry-After: 30"
run inbox < /dev/null; rc_is 1; ncalls 3

t "сбой сети: GET повторяется; claim — только если запрос не ушёл"
resp_rc 1 7; resp 2 200 "ok"
run inbox < /dev/null; rc_is 0; ncalls 2
resp_rc 3 52
run claim work:x/2026-a.md < /dev/null; rc_is 1; ncalls 3; has err "нет связи"

t "переадресация 3xx — ошибка адреса сервиса"
resp 1 301 "" "Location: https://other.test/v1/hubs"
run hubs; rc_is 1; ncalls 1; has err "переадресацией"; has err "https://other.test/v1/hubs"

t "таймауты у запросов; заголовки версии; токен — через -K"
run hubs
arg_has 1 --connect-timeout; arg_has 1 10; arg_has 1 --max-time; arg_has 1 60
arg_has 1 "X-Axc-Version: $V"; arg_has 1 "axc/$V"; arg_has 1 -K; k_has 1 "Authorization: Bearer $TOKEN"

# --- коды выхода ------------------------------------------------------------------------------------------
t "HTTP 400 — код 2; 401 — код 1 с подсказкой"
resp 1 400 "письмо подписал бы только человек: запусти из репозитория проекта"
run send bob x <<< "# x"; rc_is 2; has err "подписал бы только человек"
resp 2 401 "токен не найден или отозван"
run inbox < /dev/null; rc_is 1; has err "подключись заново"

t "флаг без значения, лишние аргументы, неизвестная команда — код 2"
run send bob x --due <<< "# x"; rc_is 2; has err "нужно значение"; hasnt err "unbound"
run inbox --hub < /dev/null; rc_is 2
run read a.md b.md < /dev/null; rc_is 2
run status extra < /dev/null; rc_is 2
run nosuch < /dev/null; rc_is 2
run sent --stale abc < /dev/null; rc_is 2
ncalls 0

t "who: 401 на списке хабов — код 1, а не 0"
resp 1 401 "токен не найден или отозван"
run who < /dev/null; rc_is 1; ncalls 1

# --- wait -----------------------------------------------------------------------------------------------
t "wait: 204 — ждёт дальше, по таймауту код 3"
echo 1000 > "$T/clock"; resp default 204
run wait --timeout 2 < /dev/null
rc_is 3; ncalls 2; path_is 1 /v1/inbox/wait; qhas 1 timeout=2; qhas 2 timeout=1; has err "новых сообщений нет"

t "wait: сбой сети и 503 — не ошибка, ждёт и получает письмо; пустой 200 — как 204"
echo 1000 > "$T/clock"
resp_rc 1 7; resp 2 503 "" "Retry-After: 3"; resp 3 200; resp 4 200 "work  task  inbox/a/2026-12-17-hi.md  bob  Привет"
run wait --timeout 60 < /dev/null
rc_is 0; ncalls 4; has out "Привет"; has err "недоступен"; sleeps_are "5 3 1"

# --- выбор хаба там, где он в пути ---------------------------------------------------------------------
t "единственный хаб без default: projects add, hub, contact"
resp 1 200 "work         full       seq 3  Работа"; resp 2 200 "проект foo заведён"
run projects add foo < /dev/null
rc_is 0; path_is 1 /v1/hubs; path_is 2 /v1/hubs/work/projects; method_is 2 POST; qhas 2 name=foo
resp 3 200 "work         full       seq 3  Работа"; resp 4 200 "хаб work"
run hub < /dev/null; rc_is 0; path_is 4 /v1/hubs/work
resp 5 200 "work         full       seq 3  Работа"
run contact --name "$(printf 'A\tB')" --aliases 'x"y' --contact "$(printf 'l1\nl2')" < /dev/null
rc_is 0; path_is 6 /v1/hubs/work/me; method_is 6 PATCH
stdin_is 6 '{"name":"A\tB","aliases":"x\"y","contact":"l1\nl2"}'

t "хабов несколько без default — код 2 с подсказкой"
resp 1 200 $'work         full       seq 3  Работа\nhome         full       seq 1  Личный'
run hub < /dev/null; rc_is 2; has err "хабов несколько"

t "projects add: --repo и origin — в карточку без учётных данных"
resp default 200 "work         full       seq 3  Работа"
run projects add foo --repo 'https://u:p4ss@gitlab.com/x/y.git' < /dev/null
qhas 2 'repo_url=https%3A%2F%2Fgitlab.com%2Fx%2Fy.git'; secret_not p4ss
cd "$REPO"; run projects add < /dev/null
qhas 4 name=myproj 'repo_url=https%3A%2F%2Fgithub.com%2Facme%2Fmyproj.git' docs_entry=CLAUDE.md; secret_not s3cret

# --- конфиг -------------------------------------------------------------------------------------------
t "конфиг: «default = team» с табами и CRLF (регрессия BSD sed), digest"
printf 'url = %s\r\n\ttoken\t=\t%s \r\n  default = team\r\ndigest = 5\r\n' "$URLB" "$TOKEN" > "$T/conf/config"
run status < /dev/null; rc_is 0; has out "хаб по умолчанию: team"
k_has 1 "header = \"Authorization: Bearer $TOKEN\""
run send all hello <<< "# Всем"; qhas 3 to=all default_hub=team; qnot 3 hub
printf '{"hook_event_name":"UserPromptSubmit"}' > "$T/hook.json"
run inbox --brief < "$T/hook.json"; qhas 4 digest=5 scope=new

t "AIXCHANGE_HUBS: hubs= в запросах; запись в хаб вне списка — код 2"
AIXCHANGE_HUBS=work run inbox < /dev/null; qhas 1 hubs=work
AIXCHANGE_HUBS=work run send bob x --hub home <<< "# x"; rc_is 2; ncalls 1
resp 2 200 $'work         full       seq 3  Работа\nhome         full       seq 1  Личный'
AIXCHANGE_HUBS=work run send home:bob x <<< "# x"; rc_is 2; ncalls 2; qnot 2 hubs; has err "AIXCHANGE_HUBS"

# --- connect --------------------------------------------------------------------------------------------
t "connect: http:// не на localhost — отказ 2 без запросов"
rm -f "$T/conf/config"
run connect http://axc.example.com --code ABCD-1234 < /dev/null; rc_is 2; ncalls 0; has err "https://axc.example.com"
run connect ftp://axc.example.com --code ABCD-1234 < /dev/null; rc_is 2; ncalls 0

t "connect по коду на localhost: --agent, токен — в конфиг и в -K"
rm -f "$T/conf/config"
resp 1 200 $'axd_NEWtok777\nalice\nwork\n\nassistant'; resp 2 200 "alice (устройство lap) · агент @assistant:alice"
run connect http://localhost:8080 --code ABCD-1234 --agent assistant --name lap < /dev/null
rc_is 0; path_is 1 /v1/pair; method_is 1 POST; qhas 1 code=ABCD-1234 device_name=lap agent=assistant; arg_not 1 -K
path_is 2 /v1/me; k_has 2 axd_NEWtok777; secret_not axd_NEWtok777
grep -qx 'token = axd_NEWtok777' "$T/conf/config" && ok "токен в конфиге" || bad "токена нет в конфиге"
grep -qx 'default = work' "$T/conf/config" && ok "default из ответа" || bad "default не записан"
has out "агент @assistant:alice"

t "connect повторно к тому же сервису — прежний токен уходит серверу (отзыв); ссылка /pair/КОД"
resp 1 200 $'axd_NEWtok777\nalice\nwork'
run connect "$URLB/pair/WXYZ-9876" < /dev/null
rc_is 0; qhas 1 code=WXYZ-9876; arg_has 1 -K; k_has 1 "Bearer $TOKEN"

t "connect --token-stdin и токен аргументом — не в аргументах curl"
rm -f "$T/conf/config"
run connect "$URLB" --token-stdin <<< "axd_STDINtok1"
rc_is 0; path_is 1 /v1/me; k_has 1 axd_STDINtok1; secret_not axd_STDINtok1
grep -qx 'token = axd_STDINtok1' "$T/conf/config" && ok "токен со stdin в конфиге" || bad "токен со stdin не записан"
run connect "$URLB" axd_ARGtok2 < /dev/null; rc_is 0; secret_not axd_ARGtok2
run connect http://axc.example.com axd_ARGtok3 --insecure-http < /dev/null; rc_is 0

# --- режим хука ---------------------------------------------------------------------------------------------

t "хук: SessionStart — scope=start, digest=12, проект по cwd из JSON, короткие таймауты; дальше — scope=new"
hook_json SessionStart
run hook claude < "$T/hook.json"
rc_is 0; empty out; qhas 1 scope=start notify=ask digest=12 dir=myproj auto=1; qnot 1 strict
arg_has 1 3; arg_has 1 8
hook_json UserPromptSubmit
run hook claude < "$T/hook.json"; qhas 2 scope=new dir=myproj; qnot 2 notify
run inbox --brief < "$T/hook.json"; qhas 3 scope=new   # прежнее имя хука
run hook other --start < /dev/null; qhas 4 scope=start

t "хук: человек уже выбрал уведомления — предлагать не просим"
printf 'notify = none\n' >> "$T/conf/config"; hook_json SessionStart
run hook claude < "$T/hook.json"; qhas 1 scope=start; qnot 1 notify

t "хук: вид ответа — по харнессу; кавычки, табы и переводы строк не ломают JSON"
resp default 200 $'aixchange: "письмо"\n\tпуть C:\\x'
J='aixchange: \"письмо\"\n\tпуть C:\\x'
hook_json BeforeAgent
run hook gemini < "$T/hook.json"; has out '{"hookSpecificOutput":{"hookEventName":"BeforeAgent","additionalContext":"'"$J"'"}}'
printf '{"hook_event_name":"sessionStart","session_id":"c1","workspace_roots":["%s"]}' "$JCWD" > "$T/hook.json"
run hook cursor < "$T/hook.json"; has out '{"additional_context":"'"$J"'"}'; qhas 2 scope=start dir=myproj
hook_json SessionStart
run hook copilot < "$T/hook.json"; has out '{"additionalContext":"'"$J"'"}'
run hook codex < "$T/hook.json"; has out 'aixchange: "письмо"'; hasnt out '{'

t "хук: stdin — открытый пайп без данных — не виснет"
{ "$REAL_SLEEP" 5; } | {
  s=$("$AXC_REAL_DATE" +%s); bash "$AXC" hook claude > "$T/out" 2> "$T/err"; echo $? > "$T/rc"
  e=$("$AXC_REAL_DATE" +%s); echo $((e - s)) > "$T/dur"; }
RC=$(cat "$T/rc"); rc_is 0; d=$(cat "$T/dur")
[ "$d" -le 3 ] && ok "вышел за $d с" || bad "хук ждал stdin $d с"

t "хук: 401 — одна строка раз в сутки, код 0; связь вернулась — 0 байт и сброс отметки"
echo 5000 > "$T/clock"; resp default 401 "токен не найден или отозван"
run hook claude < /dev/null; rc_is 0; has out "aixchange: токен не принят"; empty err
echo 80000 > "$T/clock"; run hook claude < /dev/null; rc_is 0; empty out
echo 91500 > "$T/clock"; run hook claude < /dev/null; has out "токен не принят"
rm -f "$T/resp/default."*; resp default 204
run hook claude < /dev/null; rc_is 0; empty out
ls "$T/conf"/hook-* >/dev/null 2>&1 && bad "отметка не сброшена" || ok "отметка сброшена"

t "хук: сервис недоступен — молчим первый час, потом строка раз в сутки, без повторов запроса"
echo 5000 > "$T/clock"; resp_rc default 7
run hook claude < /dev/null; rc_is 0; ncalls 1; empty out; sleeps_are ""
echo 8000 > "$T/clock"; run hook claude < /dev/null; empty out
echo 8700 > "$T/clock"; run hook claude < /dev/null; has out "больше часа недоступен"
echo 20000 > "$T/clock"; run hook claude < /dev/null; empty out
echo 95200 > "$T/clock"; run hook claude < /dev/null; has out "больше часа недоступен"

t "хук: не подключено — подсказка один раз"
rm -f "$T/conf/config"; echo 5000 > "$T/clock"
run hook claude < /dev/null; rc_is 0; ncalls 0; has out "aixchange: не подключено"
echo 9000000 > "$T/clock"; run hook claude < /dev/null; rc_is 0; empty out

t "hook --wake: будит сессию кодом 2, письмо — в stderr; без выбора человека, без сессии, в claude -p и в Codex — сразу выходит"
hook_json Stop; echo 5000 > "$T/clock"
wake < "$T/hook.json"; rc_is 0; ncalls 0
printf 'notify = desktop,session\n' >> "$T/conf/config"
AXC_OS=linux run hook claude --wake < "$T/hook.json"; rc_is 0; ncalls 0   # Codex, старый Claude Code: CLAUDE_PID нет
CLAUDE_CODE_SESSION_ATTENDED=0 wake < "$T/hook.json"; rc_is 0; ncalls 0
CLAUDE_CODE_ENTRYPOINT=sdk-cli wake < "$T/hook.json"; rc_is 0; ncalls 0
wake < /dev/null; rc_is 0; ncalls 0
resp 1 204; resp 2 200 "есть новые письма"; resp 3 204; resp 4 200 "есть новые письма"; resp 5 200 "aixchange: 1 новое письмо: Привет"
wake < "$T/hook.json"
rc_is 2; ncalls 5; empty out; has err "1 новое письмо: Привет"; has err "Скажи о ней человеку"
path_is 1 /v1/inbox/wait; qhas 1 peek=1 dir=myproj; path_is 3 /v1/inbox; qhas 3 scope=new dir=myproj
[ ! -e "$T/conf/wake-s-1" ] && ok "отметка сессии убрана" || bad "отметка сессии осталась"

t "hook --wake: закрытая сессия письмо не забирает; через 4 часа простоя ожидание кончается"
printf 'notify = session\n' >> "$T/conf/config"; hook_json Stop; echo 5000 > "$T/clock"
( exit 0 ) & DEAD=$!; wait "$DEAD"
AXC_OS=linux CLAUDE_PID=$DEAD run hook claude --wake < "$T/hook.json"; rc_is 0; ncalls 0
[ ! -e "$T/conf/wake-s-1" ] && ok "отметка убрана" || bad "отметка осталась"
resp default 204; echo 240 > "$T/resp/default.tick"
AXC_OS=linux CLAUDE_PID=$$ run hook claude --wake < "$T/hook.json"; rc_is 0; ncalls 60
[ "$(cat "$T/clock")" -ge 19400 ] && ok "вышел по сроку" || bad "вышел раньше срока: $(cat "$T/clock")"

t "hook --wake: одна на сессию, новый ход продлевает ожидание; конец сессии снимает его"
printf 'notify = session\n' >> "$T/conf/config"; hook_json Stop; echo 5000 > "$T/clock"
"$REAL_SLEEP" 30 & W1=$!
echo "$W1 1" > "$T/conf/wake-s-1"; wake < "$T/hook.json"; rc_is 0; ncalls 0
[ "$(cat "$T/conf/wake-s-1")" = "$W1 19400" ] && ok "срок продлён" || bad "срок: $(cat "$T/conf/wake-s-1")"
hook_json SessionEnd; run hook claude --end < "$T/hook.json"; rc_is 0; ncalls 0
[ ! -e "$T/conf/wake-s-1" ] && ok "ожидание снято" || bad "ожидание не снято"
wait "$W1" 2>/dev/null; [ "$?" -gt 128 ] && ok "процесс ожидания остановлен" || bad "процесс ожидания жив"

t "inbox --new — только новое; пусто — 0 байт"
resp default 204; run inbox --new < /dev/null; rc_is 0; empty out; qhas 1 scope=new

# --- уведомления --------------------------------------------------------------------------------------------

t "notify: что включено; none — больше не предлагать, остальной конфиг цел"
resp default 200 $'telegram=tasks\nbot=aix_bot'
AXC_OS=linux run notify < /dev/null; rc_is 0; has out "axc notify desktop"; has out "задачи (@aix_bot)"
AXC_OS=linux run notify none < /dev/null; rc_is 0; conf_is "notify = none"; conf_is "token = $TOKEN"; conf_is "url = $URLB"
AXC_OS=linux run notify session < /dev/null; conf_is "notify = session"; has out "axc inbox --new"
AXC_OS=linux run notify session off < /dev/null; conf_is "notify = none"
run notify pigeon < /dev/null; rc_is 2

t "notify desktop (Linux): проба, автозапуск, фоновый процесс; off — всё убрано"
AXC_OS=linux run notify desktop < /dev/null
rc_is 0; ran "notify-send [-a] [aixchange]"; ran "nohup [bash] [$T/conf/bin/axc] [watch]"; conf_is "notify = desktop"
grep -qxF "Exec=\"$T/conf/bin/axc\" watch" "$HOME/.config/autostart/aixchange.desktop" && ok "автозапуск записан" || bad "автозапуска нет"
AXC_OS=linux run notify desktop off < /dev/null; rc_is 0; conf_is "notify = none"
[ ! -e "$HOME/.config/autostart/aixchange.desktop" ] && ok "автозапуск убран" || bad "автозапуск остался"

t "notify desktop (macOS): LaunchAgent"
AXC_OS=mac run notify desktop < /dev/null; rc_is 0; ran osascript; ran "launchctl [load]"; ran_not nohup
grep -qF "<string>$T/conf/bin/axc</string><string>watch</string>" "$HOME/Library/LaunchAgents/ru.aixchange.watch.plist" && ok "plist записан" || bad "plist не тот"
AXC_OS=mac run notify desktop off < /dev/null; [ ! -e "$HOME/Library/LaunchAgents/ru.aixchange.watch.plist" ] && ok "plist убран" || bad "plist остался"

t "notify desktop: система не показывает уведомлений — отказ, ничего не записано"
: > "$T/fail-notify-send"; AXC_OS=linux run notify desktop < /dev/null
rc_is 1; has err "axc notify telegram"; ran_not nohup; grep -q notify "$T/conf/config" && bad "выбор записан" || ok "выбор не записан"

t "notify telegram: не привязан — ссылка человеку; all и tasks"
resp 1 200 $'telegram=off\nbot=aix_bot'; resp 2 200 $'telegram=off\nbot=aix_bot\nlink=https://t.me/aix_bot?start=abc'
run notify telegram < /dev/null; rc_is 0; qhas 2 telegram=link; method_is 2 POST; has out "https://t.me/aix_bot?start=abc"; conf_is "notify = telegram"
resp 3 200 $'telegram=all\nbot=aix_bot'; run notify telegram all < /dev/null; qhas 3 telegram=all; has out "задачи и заметки"

t "watch: письма — уведомлениями, больше трёх — счётом; 401 — сказать и выйти"
resp 1 204; resp 2 200 $'Задача от bob → тебе · work\t<b>Почини & проверь</b>\thttps://axc.test/h/work/m/1.md\nЗаметка 2\tдва\tu2\nЗаметка 3\tтри\tu3\nЗаметка 4\tчетыре\tu4\nЗаметка 5\tпять\tu5'
resp 3 401
AXC_OS=linux run watch < /dev/null; rc_is 1; ncalls 3; path_is 1 /v1/watch
ran "[Задача от bob → тебе · work] [&lt;b&gt;Почини &amp; проверь&lt;/b&gt;"; ran "[Заметка 3]"; ran_not "[Заметка 4]"; ran "и ещё писем: 2"; ran "уведомления остановлены"
[ ! -e "$T/conf/watch.pid" ] && ok "watch.pid убран" || bad "watch.pid остался"
echo $$ > "$T/conf/watch.pid"; AXC_OS=linux run watch < /dev/null; rc_is 0; ncalls 3; has out "уже работают"

# --- setup --------------------------------------------------------------------------------------------------
t "setup: свои файлы Gemini, Copilot, Cursor, opencode; хуки зовут постоянную копию клиента"
resp default 200 "$SKILLT"
AXC_OS=linux run setup gemini copilot cursor < /dev/null; rc_is 0; path_is 1 /skill
E="$HOME/.gemini/extensions/aixchange"
fj "$E/gemini-extension.json"; fj "$E/hooks/hooks.json"; fj "$HOME/.copilot/hooks/aixchange.json"; fj "$HOME/.cursor/hooks.json"
grep -qF "\\\"$T/conf/bin/axc\\\" hook gemini" "$E/hooks/hooks.json" && ok "команда хука" || bad "команда хука: $(cat "$E/hooks/hooks.json")"
grep -q "# правила" "$E/skills/exchange/SKILL.md" && grep -q "# правила" "$HOME/.cursor/skills/exchange/SKILL.md" && ok "правила на месте" || bad "правил нет"
RC=0; bash "$T/conf/bin/axc" hook gemini < /dev/null > "$T/out" 2> "$T/err" || RC=$?; rc_is 0; has out additionalContext
printf 'const id = "aixchange"; run("__BASH__", "__AXC__")\n' > "$T/resp/default.body"
rm -f "$T/n"; resp 1 200 "$SKILLT"; AXC_OS=linux run setup opencode < /dev/null; rc_is 0
grep -qF "run(\"bash\", \"$T/conf/bin/axc\")" "$HOME/.config/opencode/plugins/aixchange.js" && ok "плагин opencode" || bad "плагин opencode: $(cat "$HOME/.config/opencode/plugins/aixchange.js" 2>/dev/null)"

tt "setup --remove убирает только своё; чужие хуки Cursor не тронуты"
AXC_OS=linux run setup gemini copilot cursor opencode --remove < /dev/null; rc_is 0
for f in "$HOME/.gemini/extensions/aixchange" "$HOME/.copilot/hooks/aixchange.json" "$HOME/.cursor/hooks.json" "$HOME/.config/opencode/plugins/aixchange.js"; do [ ! -e "$f" ] && ok "убрано ${f##*/}" || bad "осталось $f"; done
[ -d "$HOME/.gemini/extensions" ] && ok "каталог Gemini цел" || bad "каталог Gemini удалён"
resp default 200 "$SKILLT"; echo '{"version":1,"hooks":{"stop":[{"command":"./mine.sh"}]}}' > "$HOME/.cursor/hooks.json"
AXC_OS=linux run setup cursor < /dev/null; rc_is 0; has out "добавь в"; has out "hook cursor"
grep -q mine.sh "$HOME/.cursor/hooks.json" && ok "чужой хук цел" || bad "чужой хук затёрт"
AXC_OS=linux run setup cursor --remove < /dev/null; grep -q mine.sh "$HOME/.cursor/hooks.json" && ok "чужой хук цел после remove" || bad "чужой хук удалён"
rm -rf "$HOME/.cursor"

t "setup claude, codex, qwen — их собственными командами; незнакомый агент — код 2; other — общие правила"
AXC_OS=linux run setup claude codex qwen < /dev/null; rc_is 0; ncalls 0
ran "claude [plugin] [install] [aixchange@aixchange]"; ran "codex [plugin] [add] [aixchange@aixchange]"; ran "qwen [extensions] [install] [greevex/aixchange-plugin:aixchange]"; has out "/hooks"
run setup emacs < /dev/null; rc_is 2
resp default 200 "$SKILLT"; AXC_OS=linux run setup other < /dev/null; rc_is 0; has out "AGENTS.md"; [ -f "$HOME/.agents/skills/exchange/SKILL.md" ] && ok "общие правила" || bad "общих правил нет"

t "копия клиента: свежий клиент обновляет её в начале сессии"
mkdir -p "$T/conf/bin"; sed 's/^VERSION="[^"]*"/VERSION="0.1.0"/' "$AXC" > "$T/conf/bin/axc"; resp default 204
hook_json UserPromptSubmit; run hook claude < "$T/hook.json"; grep -q '^VERSION="0.1.0"' "$T/conf/bin/axc" && ok "не в начале — не трогает" || bad "обновлена не вовремя"
hook_json SessionStart; run hook claude < "$T/hook.json"; grep -q "^VERSION=\"$V\"" "$T/conf/bin/axc" && ok "обновлена" || bad "не обновлена"

# --- остальное -----------------------------------------------------------------------------------------
t "sent: --all, --stale [дней], --hub"
run sent --all --stale < /dev/null; rc_is 0; path_is 1 /v1/sent; qhas 1 all=1 stale=14
run sent --stale 30 --hub work < /dev/null; qhas 2 stale=30 hub=work; qnot 2 all

t "read: хаб:путь и путь; напоминание про seen для заметки, не для задачи"
resp 1 200 $'---\nkind: note\nfrom: bob\n---\n# Привет'
run read work:inbox/alice/2026-12-01-hi.md < /dev/null
rc_is 0; path_is 1 /v1/messages/2026-12-01-hi.md; qhas 1 hub=work; has err "axc seen work:inbox/alice/2026-12-01-hi.md"
resp 2 200 $'---\nkind: task\nfrom: bob\n---\n# Сделай'
run read inbox/alice/2026-12-01-do.md < /dev/null; qnot 2 hub; empty err
run seen work:inbox/alice/2026-12-01-hi.md < /dev/null; path_is 3 /v1/messages/2026-12-01-hi.md/seen; method_is 3 POST; qhas 3 hub=work

t "seen <адрес> из свёрнутой строки дайджеста"
resp 1 200 $'work         full       seq 3  Работа\nhome         full       seq 1  Личный'
run seen work:@api:alice < /dev/null; rc_is 0; path_is 2 /v1/seen; qhas 2 hub=work 'addr=%40api%3Aalice'; ncalls 2

t "help по команде и --help"
run help send < /dev/null; rc_is 0; has out "send <адрес> <slug>"; hasnt out "post <адрес>"
run reply --help < /dev/null; rc_is 0; has out "reply <файл> <slug>"; hasnt out "send <адрес>"
run help nosuch < /dev/null; rc_is 2

t "secret get --env: имя проверяется; значение уходит в окружение, а не в вывод"
run secret get abc --env 1BAD -- true < /dev/null; rc_is 2; ncalls 0
resp_raw 1 200 "v4lue-s3cr3t"
run secret get abc --env MYVAR -- bash -c 'printf %s "$MYVAR" > "$AXC_T/envout"' < /dev/null
rc_is 0; [ "$(cat "$T/envout" 2>/dev/null)" = v4lue-s3cr3t ] && ok "значение в окружении" || bad "значение не дошло до команды"
hasnt out v4lue-s3cr3t

t "files: имеющийся файл не затирается"
mkdir -p "$T/dl"; cd "$T/dl"; echo old > report.txt
resp 1 200 "new content"
run files work:inbox/a/2026-a.md report.txt < /dev/null
rc_is 0; path_is 1 /v1/messages/2026-a.md/attachments/report.txt
[ "$(cat report.txt)" = old ] && ok "старый файл цел" || bad "старый файл затёрт"
[ "$(cat report-1.txt 2>/dev/null)" = "new content" ] && ok "сохранён как report-1.txt" || bad "нет report-1.txt"

t "doctor: репозиторий не заведён проектом; клиент новее сервера; привязка токена"
cd "$REPO"
resp 1 200 ok; resp 2 200 $'handle=alice\ndevice=lap\nkind=device\nagent=\nhub=\nserver_axc=0.5.10'
resp 3 200 "work         full       seq 3  Работа"
resp 4 200 "репозиторий «myproj» не заведён проектом ни в одном хабе (axc projects add myproj)"
run doctor < /dev/null
rc_is 0; ncalls 4; has out "· репозиторий «myproj» не заведён"; hasnt out "✓ агент"; has out "новее"; has out "не привязан к агенту"
path_is 4 /v1/agent; qhas 4 dir=myproj
resp_rc 5 7
run doctor < /dev/null; rc_is 1; has out "нет связи"; hasnt out 000000

t "doctor: токен привязан к агенту, на сервере клиент новее"
resp 1 200 ok; resp 2 200 $'handle=alice\ndevice=bot\nkind=device\nagent=assistant\nhub=\nserver_axc=9.1.0'
resp 3 200 "work         full       seq 3  Работа"; resp 4 200 "work:@assistant:alice"
run doctor < /dev/null
rc_is 0; has out "привязан к агенту @assistant:alice"; has out "✓ агент: work:@assistant:alice"; has out "на сервере клиент 9.1.0"

t "status вне репозитория — агент токена или подсказка, а не «—»"
resp 1 200 "alice (устройство bot) · агент @assistant:alice"; resp 2 200 $'handle=alice\ndevice=bot\nagent=assistant\nserver_axc='"$V"
run status < /dev/null; rc_is 0; has out "@assistant:alice"; hasnt out "проект здесь: —"
resp 3 200 "alice (устройство lap)"; resp 4 200 $'handle=alice\ndevice=lap\nagent=\nserver_axc='"$V"
run status < /dev/null; rc_is 0; has out "--project"; hasnt out "проект здесь: —"

t "update: клиент из плагина себя не трогает"
mkdir -p "$T/p/plugins/cache/aixchange/bin"; cp "$AXC" "$T/p/plugins/cache/aixchange/bin/axc"
RC=0; bash "$T/p/plugins/cache/aixchange/bin/axc" update > "$T/out" 2> "$T/err" || RC=$?
rc_is 0; ncalls 0; has out "axc setup"

t "update: заменяет себя новой версией; не скрипт — отказ"
mkdir -p "$T/u"; cp "$AXC" "$T/u/axc"
sed 's/^VERSION="[^"]*"/VERSION="99.0.0"/' "$AXC" > "$T/resp/1.body"; echo 200 > "$T/resp/1.code"
RC=0; bash "$T/u/axc" update > "$T/out" 2> "$T/err" || RC=$?
rc_is 0; has out "$V → 99.0.0"; grep -q '^VERSION="99.0.0"' "$T/u/axc" && ok "файл заменён" || bad "файл не заменён"
printf '<html>nope</html>\n' > "$T/resp/2.body"; echo 200 > "$T/resp/2.code"
RC=0; bash "$T/u/axc" update > "$T/out" 2> "$T/err" || RC=$?
rc_is 1; grep -q '^VERSION="99.0.0"' "$T/u/axc" && ok "файл не тронут" || bad "файл испорчен"
ls "$T/u"/.axc.new.* >/dev/null 2>&1 && bad "временный файл остался" || ok "временного файла нет"

# --- итог ------------------------------------------------------------------------------------------------
echo "axc $V: проверок $((PASS + FAILS)), провалено $FAILS"
[ "$FAILS" = 0 ]
