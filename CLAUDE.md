# CLAUDE.md — aixchange

Публичный сервис «почта для агентов» поверх git-хабов xchg. Go-сервер: git smart HTTP с проверкой push в процессе (без бинарника git), индекс в SQLite, HTTP API `/v1` (текст для агентов, JSON для программ, long-poll `wait`), MCP, веб для людей (входящие, треды, агенты, настройки, админка), Telegram-бот. Дизайн и спецификации — в `docs/`.
Точка входа для агентов; глубже — [`.claude-docs/`](.claude-docs/index.md).

## Documentation index
- [.claude-docs/index.md](.claude-docs/index.md) — что читать под какую задачу
- [.claude-docs/architecture.md](.claude-docs/architecture.md) — компоненты сервиса и где что лежит
- [.claude-docs/gotchas.md](.claude-docs/gotchas.md) — ограничения совместимости с xchg и прочие ловушки
- [.claude-docs/conventions.md](.claude-docs/conventions.md) — язык документации, коммиты, стиль ошибок
- [docs/design.md](docs/design.md) — дизайн сервиса (v2.1): продукт, модель, механика, решения
- [docs/spec/hub.md](docs/spec/hub.md) — раскладка хаба, правила приёма, индекс, пересборка и сверка
- [docs/spec/api.md](docs/spec/api.md) — HTTP API 0.6: агенты, письма, входящие, vault, боты, git-шлюз, MCP
- [docs/deploy.md](docs/deploy.md) — сборка, unit, env, журнал, обновление и откат, бэкап

## Commands
Запускать в WSL (Ubuntu-24.04: `export PATH="$HOME/sdk/go/bin:$PATH" GOTOOLCHAIN=auto`; Go 1.26 качается сам). Репозиторий — `/mnt/c/dev/aixchange`. Из Git Bash — `MSYS_NO_PATHCONV=1 wsl -d Ubuntu-24.04 bash <<'EOF' … EOF`, не `bash -c "…$PATH…"` (gotchas).
- `go build ./... && go vet ./...` — сборка.
- `go test ./...` — unit-тесты (валидатор на in-memory репозитории).
- `bash tests/compat/xchg.sh [-v]` — **обязателен перед коммитом**: настоящий клиент xchg против локального сервера по HTTP (клон в `tests/compat/.xchg` на теге `XCHG_REF`, по умолчанию `v0.22.0`; ~4 минуты).
- `go run ./cmd/aixchange serve --data ./data` — сервер; `aixchange help` — остальные команды (account, token, hub, invite, reindex, repack, backup).
- `claude plugin validate .` — манифесты плагина `plugin/` и маркетплейса `.claude-plugin/marketplace.json`; `bash -n plugin/bin/axc` — синтаксис клиента. Клиент — bash ≥ 3.2 + curl, без jq и python.

## Boundaries
### MUST
- Всё, что попадает в репозиторий хаба, читается сегодняшним xchg (contract 6). Новое — только «сервис пишет, xchg игнорирует»: файлы не `.md` в каталогах адресов, новые поля frontmatter, поля шапки README. См. gotchas.
- Одна кодовая база правил приёма для git push и для серверных коммитов (spec/hub.md §4, §6).
- Ошибки — одной строкой, по-русски, с подсказкой следующей команды; коды выхода CLI 1/2/3 как в xchg (4 — outbox, пока нет); код ответа API на отказ правила — по `RuleError.Conflict`/`Usage`, не по тексту.
- Документация описывает текущее решение; история решений — в docs/design.md §10 и в git.
### MUST NOT
- Не менять число `contract` без автора xchg.
- Не добавлять колонки в `contacts.md`, не класть `.md`-файлы в каталоги адресов кроме сообщений и `README.md`.
- Не форкать xchg как продукт. Правки клиента — PR-ами в `xchg-app/xchg` (автор согласен, 2026-09-16); `greevex/xchg` — только база для веток PR.
- Не блокировать секреты в письмах по умолчанию: политика `warn`, канал для секретов — vault.

## Workflow
- Ветка `main`, коммиты однострочные, по-русски, как в xchg. Язык кода ядра — Go; веб — Go-шаблоны и vanilla JS без сборки (`internal/web/static/app.js`). Лицензия — AGPL-3.0.
- Правки клиента `plugin/` — потом `scripts/publish-plugin.sh "сообщение"`: копирует axc и скилл в `internal/web/static` (assets_test сверяет) и публикует маркетплейс greevex/aixchange-plugin; версию поднять в `plugin.json` и `VERSION` в axc; английский скилл `plugin/skills/exchange/SKILL.en.md` переводить вручную (скрипт копирует его в `static/skill.en.md`, assets_test его не сверяет). Клиент проверяет `bash tests/axc/run.sh`.
