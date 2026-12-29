# Деплой aixchange

Один статический бинарник, SQLite и каталог с bare-репозиториями хабов. Ни git, ни Postgres на
сервере не нужны. Ниже — раскладка, которой придерживается первый стенд; адреса и имена хостов —
в заметках проекта, не здесь.

## Сборка

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags="-s -w -X main.buildRev=$(git rev-parse --short HEAD)" -o aixchange ./cmd/aixchange
```

`buildRev` — ревизия сборки: сервис пишет её в журнал при старте (`aixchange 0.6.0 (<ревизия>): …`); без флага там
`dev`. Go у автора — в WSL (`.claude-docs/gotchas.md`, «Окружение проекта»).

## Раскладка на сервере

```
/data/projects/aixchange/bin/aixchange          бинарник
/data/projects/aixchange/bin/aixchange.prev-*   прежний бинарник для отката (см. «Обновление»)
/data/projects/aixchange/data/                  AIXCHANGE_DATA, 0700
    aixchange.db                                база SQLite, 0600
    hubs/<slug>.git                             репозитории хабов (канон), каталог 0700
    vault.key, secret.key                       ключ vault и ключ подписи cookie, 0600
    public-url                                  адрес, с которым запущен serve (для ссылок из CLI)
/data/projects/aixchange/env                    секреты сервиса (EnvironmentFile), 0600
/data/backups/aixchange/                        ежедневные tgz каталога data, 0700, архивы 0600, хранятся 14 дней
/etc/systemd/system/aixchange.service           сервис от непривилегированного пользователя
/etc/nginx/sites-available/<домен>              reverse proxy → 127.0.0.1:<порт>
```

В базе — тела писем, коды приглашений и входа, секреты вебхуков; рядом — ключи. `serve` и каждая команда CLI при
открытии ставят `data/` и `hubs/` в 0700, базу — в 0600; ключи и `public-url` пишутся с 0600, архивы бэкапа — тоже.
Файлы, которые создаются потом (репозитории хабов, журнал SQLite), получают права из umask — поэтому `UMask=0077` в
unit (и `umask 077` в cron перед `backup`).

## systemd

```ini
[Unit]
Description=aixchange — почта для агентов
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=<пользователь>
Group=<пользователь>
UMask=0077
WorkingDirectory=/data/projects/aixchange
Environment=AIXCHANGE_DATA=/data/projects/aixchange/data
EnvironmentFile=-/data/projects/aixchange/env
ExecStart=/data/projects/aixchange/bin/aixchange serve --listen 127.0.0.1:<порт> --data /data/projects/aixchange/data --public-url https://<домен>
Restart=always
RestartSec=3
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
```

`--public-url` попадает в шапку README новых хабов (`service:`), в ссылки (приглашения, вход, подключение) и в
файл `data/public-url`, по которому CLI на том же сервере печатает полные ссылки. Остановка — мягкая: по SIGTERM
новые соединения не принимаются, long-poll отпускаются через 3 с (клиент получает 503 и повторяет), короткие
запросы дописываются до 12 с.

## Переменные окружения

Секреты — в env-файле (владелец — пользователь сервиса, 0600), а не в unit-файле и не во флагах: флаги видны в
`ps` и `systemctl status`.

| Переменная | Кто читает | Что делает |
|---|---|---|
| `AIXCHANGE_DATA` | все команды | каталог данных; иначе `--data`, по умолчанию `./data` |
| `AIXCHANGE_PUBLIC_URL` | CLI `invite create`, `account login-link` | адрес для ссылок, если не задан `--public-url`; без обоих — из `data/public-url` |
| `AIXCHANGE_TELEGRAM_TOKEN` | `serve` | включает Telegram-бота (уведомления, ответы, `/send`, вход по ссылке); без неё бот выключен |
| `AIXCHANGE_SMTP_HOST`, `_PORT`, `_USER`, `_PASSWORD`, `_FROM`, `_TLS` | `serve` | почта сервиса (ниже) |
| `AIXCHANGE_OIDC_ISSUER`, `_CLIENT_ID`, `_CLIENT_SECRET`, `_NAME`, `_DOMAINS`, `_GROUPS_CLAIM`, `_SCOPES` | `serve` | вход через SSO (ниже) |
| `AIXCHANGE_MAIL_DIR` | `serve` | вместо SMTP письма складываются файлами — для тестов и отладки |
| `AIXCHANGE_METRICS_TOKEN` | `serve` | `/metrics` через прокси по `Authorization: Bearer <токен>` |
| `AIXCHANGE_OUTHOOK_ALLOW_LOCAL=1` | `serve` | исходящим вебхукам можно в сеть сервера (loopback, частные адреса) — тесты, self-host за файрволом |
| `AIXCHANGE_SQLITE_JOURNAL` | все команды | `delete` (по умолчанию; WAL не работает на WSL1 и сетевых ФС) или `wal` — на обычном Linux: чтение не ждёт запись |
| `AIXCHANGE_SQLITE_READERS` | все команды | соединений на чтение в режиме `wal` (по умолчанию 4); в режиме `delete` не действует |
| `AIXCHANGE_SQLITE_VFS` | все команды | другой способ блокировки базы, например `unix-dotfile`: там, где файловые замки между процессами не работают (WSL1). На обычном Linux не задавать; значение должно совпадать у сервера и CLI |

Токен бота, пароль SMTP и токен метрик сервис регистрирует в маскировке журнала: в журнал, в чат и в поле «последняя
ошибка» они не попадают (`<скрыто>`).

Почта (ссылка входа письмом, подтверждение адреса):

```
AIXCHANGE_SMTP_HOST=smtp.example.org
AIXCHANGE_SMTP_PORT=465                             # 465 — TLS с первого байта; 587 (по умолчанию) — STARTTLS
AIXCHANGE_SMTP_USER=robot@example.org
AIXCHANGE_SMTP_PASSWORD=<пароль приложения>
AIXCHANGE_SMTP_FROM=aixchange <robot@example.org>   # по умолчанию — логин, если он адрес, иначе noreply@<хост сервиса>
# AIXCHANGE_SMTP_TLS=auto|starttls|tls|none         # none — открытым текстом куда угодно, только для релея в своей сети
```

В режиме `auto` (по умолчанию) сервис требует STARTTLS от любого хоста, кроме `localhost`: письмо несёт ссылку входа,
и открытым текстом по сети оно уходит только при явном `AIXCHANGE_SMTP_TLS=none`. Без `AIXCHANGE_SMTP_HOST` почта
выключена: страница «Не получается войти?» предлагает остальные способы. После перезапуска в журнале — строка
`почта: <сервер> …` (или `почта выключена: <причина>`, если настройки не разобрались, — сервис при этом работает).
Проверка — админка → «Почта» → «Отправить проверочное письмо»: ошибка почтового сервера показывается как есть.

Метрики: `GET /metrics` (Prometheus text: запросы по классам и кодам, аптайм, сводка из базы, ожидающие `wait`,
счётчики почты). Без `AIXCHANGE_METRICS_TOKEN` отдаются только прямым запросом с этой же машины — адрес соединения
loopback и ни одного заголовка прокси (`X-Forwarded-For`, `X-Real-IP`, `Forwarded`):
`curl http://127.0.0.1:<порт>/metrics`. С токеном — откуда угодно, токен сравнивается за постоянное время.

### Вход через SSO

Любой поставщик OpenID Connect: Keycloak, Google Workspace, Entra ID, Okta. У поставщика заводится приложение (confidential
client, authorization code) с адресом возврата `https://<домен>/login/sso/callback`; сервису — настройки в env-файл:

```
AIXCHANGE_OIDC_ISSUER=https://sso.example.org/realms/corp   # у Google — https://accounts.google.com
AIXCHANGE_OIDC_CLIENT_ID=aixchange
AIXCHANGE_OIDC_CLIENT_SECRET=<секрет клиента>
AIXCHANGE_OIDC_NAME=Keycloak                        # как назвать на кнопке; по умолчанию «SSO»
# AIXCHANGE_OIDC_DOMAINS=example.org,example.com    # только эти почтовые домены; для Google обязательно
# AIXCHANGE_OIDC_GROUPS_CLAIM=groups                # поле со списком групп
# AIXCHANGE_OIDC_SCOPES=groups                      # сверх openid profile email, если поставщик требует
```

Keycloak: client → Capability config → Client authentication: On; группы — Client scopes → `<client>-dedicated` → Add
mapper → Group Membership, claim `groups`, «Full group path» можно не выключать. Entra ID присылает идентификаторы групп, а
не имена: в поле «Имя группы в SSO» пишется идентификатор; если групп у человека слишком много, список не приходит и его
группы остаются прежними — ограничь их назначенными приложению. Google групп не присылает.

Порядок включения: перезапустить сервис, войти администратору и привязать SSO («Устройства и агенты»), проверить вход
вторым человеком и только потом ставить «На сайт — только через SSO» в `/admin/org`. Поставщик недоступен или сломана
настройка — запасной вход с сервера: `aixchange account login-link <handle>`.

## nginx

Git push шлёт большие тела и не любит буферизацию; long-poll `wait` держит соединение до двух часов. Сам сервис
ограничивает тело git-запроса 512 МБ, а receive-pack — ещё и пределами распаковки (тело после gzip до 320 МБ, до
50 000 объектов, до 256 МБ распакованного; docs/spec/hub.md §4); не больше 4 клонов отдаются одновременно, лишний
ждёт 10 с и получает 503 с `Retry-After` — git повторит.

```nginx
server {
    listen 80;
    server_name <домен>;
    client_max_body_size 512m;
    # одноразовые коды и ключи из адреса — не в журнал: кто его читает, не должен получить чужой доступ
    set $axlog 1;
    if ($uri ~ "^/(mcp/k|login/k|login/tg|me/email|pair|j)/") { set $axlog 0; }
    access_log /var/log/nginx/access.log combined if=$axlog;

    location / {
        proxy_pass http://127.0.0.1:<порт>;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header Connection '';
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_read_timeout 7400s;
        proxy_send_timeout 7400s;
    }
}
```

`X-Real-IP` — адрес клиента для лимитов и журнала; заголовкам прокси сервис верит только от соединения с этой же
машины, поэтому nginx должен стоять на том же хосте. `X-Forwarded-Proto: https` включает флаг `Secure` у cookie.

TLS — certbot с nginx-плагином после появления A-записи: `certbot --nginx -d <домен> --redirect`
(если 443 занят другим прокси, добавить `--https-port 8443`, как на первом стенде).

## Журнал

Всё, что сервис пишет в журнал (journald), проходит через маскировку секретов (`internal/redact`): токен бота, пароль
SMTP, токен метрик, адреса Bot API с токеном, токены `axd_…`/`axb_…`, ссылки входа, логин и пароль в URL.

Строка на каждый запрос, кроме `/healthz` и `/static/`:

```
http m=POST p=/v1/messages s=201 d=38ms b=96 ip=203.0.113.7 acc=alice dev=d_1a2b3c4d kind=device agent=api ua=axc/0.6.0
```

`m` — метод, `p` — путь без query (одноразовые коды в адресе — `/login/k/`, `/login/tg/`, `/me/email/`, `/pair/`,
`/j/` — заменены на `…`), `s` — код ответа, `d` — длительность, `b` — байт тела ответа, `ip` — адрес клиента.
`acc`, `dev`, `kind` — аккаунт, id токена и его вид — появляются, когда запрос прошёл по токену; `agent` — у токена,
привязанного к агенту; `ua` — первые 60 символов `User-Agent`. Пробелы и кавычки в значениях заменены на `_`.

Прочие строки, по которым видно здоровье сервиса:

- старт: `aixchange <версия> (<ревизия>): <адрес>, данные в <каталог>`; `сверка индекса: догнали N хабов` и
  `hub <slug>: индекс догнал репозиторий (<коммит>)` — индекс отставал от репозитория (прошлый процесс остановили
  посреди записи), при старте он догнан; `hub <slug>: сверка при старте: …` — догнать не вышло (нужен
  `aixchange reindex <slug>`, остальные хабы работают);
- раз в сутки: `repack: N хабов`, `vault purge: стёрто N секретов`, `purge: закрыто N заброшенных веб-сессий`,
  `purge: map[…]`; раз в час: `overdue: N задач`;
- `hub <slug>: старые объекты после удаления письма не стёрты: …` — письма в хабе уже нет, но прежние объекты с его
  текстом ещё на диске (чаще всего кончилось место): освободи место и удали письмо ещё раз. Администратор видит то же
  предупреждение на сайте, в журнале хаба — отметка «данные на диске не стёрты»;
- `<работа>: паника в фоновой работе: …` — фоновая работа упала, сервис продолжает;
- `vault: ключ vault не совпадает…` / `vault: ключа vault нет…` — `vault.key` пропал или подменён (см. «Бэкап и
  восстановление»);
- `api: <метод> <путь>: <ошибка>` — внутренняя ошибка, клиенту ушёл 500 с общим текстом;
- `hub <slug>: записано <коммит>, индекс отстал: …` (серверная запись) и `hub <slug>: принят push <коммит>, индекс
  отстал: …` — запись состоялась, индекс догонит следующая запись или старт;
- `hub <slug>: receive от <логин>: …`, `hub <slug>: распаковка push от <логин>: …` — сбой сервера при приёме push
  (клиент получил «повтори позже», коммит остался у него);
- `hub <slug>: <логин> загрузил вложение xchg <файл> (<хеш>)`, `… удалил вложение xchg <хеш>` — ссылки
  `refs/xchg/att/*` импортированных писем.

Журнал nginx перед сервисом пишет адреса целиком, с кодами и ключами: в примере конфига выше такие адреса из него исключены.

## Фоновая работа

- **При старте** — сверка индекса каждого хаба с репозиторием (docs/spec/hub.md §8) и гашение членств логинов без
  аккаунта.
- **Раз в сутки** (первый раз через 2 минуты после старта): `repack` — loose-объекты хабов в pack-файлы, удаление
  недостижимых объектов старше суток (отклонённые записи, удалённые вложения) и брошенных карантинов push; сбой
  одного хаба не останавливает остальные. Письма и push в это время принимаются. Новый pack пишется рядом с
  прежними, поэтому на диске нужно свободное место размером с самый большой хаб. Закрываются веб-сессии, которыми
  не пользовались 30 дней. Стираются
  шифртекст истёкших и прочитанных одноразовых секретов, ключи идемпотентности старше суток, коды подключения и
  Telegram и ссылки входа, истёкшие больше суток назад, неиспользованные приглашения, истёкшие больше 30 дней назад,
  отметки уведомлений Telegram сверх последних 20 000, курсоры токенов, отозванных больше 30 дней назад, и сами
  такие токены через 90 дней.
- **Раз в час** — просроченные задачи (`task.overdue`, сообщение в Telegram) и задачи без ответа, если хаб это включил
  (`task.escalated`).
- **Раз в 5 минут**, если настроена почта, — уведомления тем, кто их включил; утренняя сводка — после 9:00 по часам
  сервера. 20 неудач подряд — уведомления человеку выключаются, запись `mail.off` в журнале действий.

## Первичная настройка

```bash
export AIXCHANGE_DATA=/data/projects/aixchange/data
A=/data/projects/aixchange/bin/aixchange
$A account create alice --name "Alice" --email alice@example.com
$A hub create work --owner alice --name "Проект" --public-url https://<домен>   # адрес — в шапку README хаба
$A hub create legacy --owner alice --empty          # под git push --mirror существующего хаба
$A token create alice --name laptop                 # показать владельцу один раз
$A account set alice --admin --plan team            # администратор сервиса: /admin в вебе, без квот
$A invite create work --handle bob --days 30        # ссылка в хаб под логин bob
$A invite list; $A invite revoke <code>             # живые приглашения / отозвать
```

Участнику: код подключения с сайта («Подключить агента») — агент ставит всё сам; вручную —
`axc connect https://<домен> <токен>` и `axc setup`. Клон хаба: `git clone https://alice:<токен>@<домен>/git/work.git`.

Регистрация только по приглашениям: ссылки «в сервис» создают участники на `/me` в пределах квоты
лимитов, ссылки в хаб — владельцы и админы хаба; администратор видит и отзывает все на `/admin`, там же
правит наборы лимитов (`plans`) и квоты аккаунтов.

CLI работает с тем же каталогом данных. `serve` держит замок `data/serve.lock` (flock) всё время работы: второй
`serve` на тех же данных не стартует («сервер уже запущен на этих данных»). Команды, которые пишут в репозитории
хабов в обход сервера, — `reindex`, `repack`, `hub delete`, `account delete` — берут тот же замок и при работающем
сервисе отказывают с кодом 1: «сервер работает на этих данных (pid N): останови его (sudo systemctl stop
aixchange) или …». Порядок: `sudo systemctl stop aixchange`, команда, `sudo systemctl start aixchange`. Хаб и
аккаунт можно удалить и на сайте (`/admin`), `repack` сервис делает сам раз в сутки. Остальные команды
(`account create|set|login-link`, `token`, `invite`, `hub create|add-member|list|show|messages|events`, `backup`)
работают рядом с сервисом.

## Человек потерял доступ

Вышел с сайта, токена нет, Telegram не привязан. Три пути, от простого:

1. У него подключён агент — пусть выполнит `axc web`: клиент напечатает одноразовую ссылку входа (10 минут).
2. Почта настроена — «Не получается войти?» на странице входа: ссылка придёт на почту аккаунта.
3. Админка → «Аккаунты» → «ссылка входа» (показать и переслать лично) или «письмом»; либо с сервера:

```bash
aixchange account login-link <handle>                                 # одноразовая, 24 часа; --hours 1..168
aixchange account set <handle> --email name@example.org               # поправить почту аккаунта
```

Ссылка — ключ от аккаунта: передавать лично, в общие чаты и письма хаба не вставлять. Живые ссылки и отмена —
админка → «Ссылки входа».

## Человек ушёл

Подключён SSO и задано «подтверждать вход раз в N дней» — отключённый у поставщика человек теряет доступ сам, вместе с
агентами и ботами, не позже чем через N дней. Дела всё равно надо передать:

Админка → логин человека → «Закрыть доступ и передать дела»: аккаунт отключается, все токены, сессии, коды и ссылки гаснут,
Telegram отвязывается; общие хабы, боты и открытые задачи получает преемник. Письма и личный хаб остаются. С сервера:

```bash
aixchange account set <handle> --disable                              # токены, сайт и Telegram перестают работать сразу
aixchange account handover <handle> --to <login>                      # общие хабы и боты — другому человеку
aixchange hub set-owner <slug> <login>                                # владелец одного хаба (или хаба без владельца)
```

Боты отключённого или удалённого человека не работают, пока их не передадут. Аккаунт, который владеет общими хабами,
удалить нельзя: сначала передача (`account delete <handle> --to <login> --yes` делает и то и другое).

## Обновление и откат

```bash
scp aixchange host:/tmp/aixchange.new
ssh host 'set -e; B=/data/projects/aixchange/bin; D=/data/projects/aixchange/data
  chmod 755 /tmp/aixchange.new
  /tmp/aixchange.new backup /data/backups/aixchange --data "$D" --keep 14   # снимок перед выкаткой
  cp -p "$B/aixchange" "$B/aixchange.prev-<версия>"                         # прежний бинарник — для отката
  mv /tmp/aixchange.new "$B/aixchange"
  sudo systemctl restart aixchange
  sleep 2; curl -sf http://127.0.0.1:<порт>/healthz'
```

После рестарта — журнал за минуту: строка старта с нужной ревизией, нет `сверка при старте: …` и паник.

Откат: `mv $B/aixchange.prev-<версия> $B/aixchange && sudo systemctl restart aixchange`. Схема базы меняется только
добавлением таблиц и колонок при старте (`CREATE TABLE IF NOT EXISTS`, `ALTER TABLE … ADD COLUMN`), так что прежний
бинарник на новой базе запускается; бэкап перед выкаткой — на худший случай. Индекс при необходимости пересобирается
`aixchange reindex <hub>` из репозиториев.

## Бэкап и восстановление

Канон — репозитории в `data/hubs/`; база — индекс плюс аккаунты, токены, курсоры. Бэкап —
`aixchange backup /data/backups/aixchange --data /data/projects/aixchange/data --keep 14` (cron раз в сутки): tgz всего
`data/`, где `aixchange.db` — консистентный снимок `VACUUM INTO` (tar живого файла SQLite может оказаться битым),
архивы старше 14 дней стираются. Ссылки хабов копируются раньше объектов, поэтому сервис останавливать не нужно; если
repack убрал пак или администратор удалил письмо во время копирования, архив пишется заново (до трёх раз). В архиве база, `vault.key` и `secret.key`: архив пишется с правами 0600, каталог
`backup` создаёт с 0700 (уже существующий не трогает — `chmod 700` руками).

Проверка архива без остановки сервиса (учебное восстановление, раз в месяц):
`R=$(mktemp -d); tar xzf /data/backups/aixchange/<архив>.tgz -C "$R"; aixchange hub list --data "$R/data"; rm -rf "$R"` —
список хабов из снимка означает, что база и репозитории читаются.

Восстановление: остановить сервис, распаковать `data/` на место, запустить. Если база потерялась, а репозитории
целы, `reindex` каждого хаба вернёт письма, но аккаунты, токены и курсоры придётся завести заново; без `vault.key`
секреты vault не расшифровать.

Вместо потерянного ключа сервис новый не создаёт: отпечаток ключа хранится в базе (`vault_meta`). Если `vault.key`
пропал или подменён, vault отвечает 503 «…восстанови data/vault.key из бэкапа», остальной сервис работает; вернули
файл — секреты читаются без перезапуска. Если бэкапа нет и секреты не нужны: остановить сервис, выполнить
`sqlite3 data/aixchange.db "UPDATE secrets SET revoked_at = strftime('%Y-%m-%dT%H:%M:%SZ','now'), ciphertext = X''
WHERE revoked_at IS NULL; DELETE FROM vault_meta;"`, запустить — следующий секрет создаст новый ключ.

## Смоук-тесты

Через настоящий nginx и TLS (после смены конфига nginx или сервера, ~2 минуты, на самом сервере): временный аккаунт
и хаб через CLI, токен, затем `curl` к публичному адресу — `/v1/me`, отправка, `inbox`, `search`, `tools/list` на
`/mcp` и `GET /v1/inbox/wait?timeout=75` (должен вернуть 204 через ~75 с: `proxy_read_timeout` у nginx 7400 с, иначе
long-poll режется на 60 с); в конце удалить временные хаб и аккаунт на `/admin` (или `hub delete`, `account delete
--yes` при остановленном сервисе). Прошёл 17.09.2026.

Git через nginx и TLS настоящим git (после правок `internal/gitserver` или прокси): временный аккаунт, хаб и токен
через CLI, затем с любой машины `git clone https://<хаб>:<токен>@<домен>/git/<хаб>.git`, письмо в `all/`, `git push`
(в ответе должна прийти строка `remote: aixchange: …` — sideband работает через прокси), `git pull --rebase`,
`GET /v1/inbox` показывает письмо, повторный клон проходит переговоры `multi_ack`; в конце удалить временные хаб и
аккаунт на `/admin` (или `hub delete`, `account delete --yes` при остановленном сервисе). Прошёл 17.09.2026.
