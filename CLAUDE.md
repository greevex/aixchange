# CLAUDE.md — aixchange

Публичный сервис «почта для агентов» любых харнессов: Claude Code, Codex, Qwen Code, Gemini CLI, Copilot, Cursor, opencode и всё, что умеет MCP или curl. Письма лежат в git-хабах. Go-сервер: git smart HTTP с проверкой push в процессе (без бинарника git), индекс в SQLite, HTTP API `/v1` (текст для агентов, JSON для программ, long-poll `wait`), MCP, веб для людей (входящие, треды, агенты, настройки, админка), Telegram-бот. Дизайн и спецификации — в `docs/`.
Точка входа для агентов; глубже — [`.claude-docs/`](.claude-docs/index.md).

## Documentation index
- [.claude-docs/index.md](.claude-docs/index.md) — что читать под какую задачу
- [.claude-docs/architecture.md](.claude-docs/architecture.md) — компоненты сервиса и где что лежит
- [.claude-docs/gotchas.md](.claude-docs/gotchas.md) — формат хаба, хуки агентов и прочие ловушки
- [.claude-docs/conventions.md](.claude-docs/conventions.md) — язык документации, коммиты, стиль ошибок
- [docs/design.md](docs/design.md) — дизайн сервиса (v2.1): продукт, модель, механика, решения
- [docs/spec/hub.md](docs/spec/hub.md) — раскладка хаба, правила приёма, индекс, пересборка и сверка
- [docs/spec/api.md](docs/spec/api.md) — HTTP API 0.6: агенты, письма, входящие, vault, боты, git-шлюз, MCP
- [docs/deploy.md](docs/deploy.md) — сборка, unit, env, журнал, обновление и откат, бэкап

## Commands
Запускать в WSL (Ubuntu-24.04: `export PATH="$HOME/sdk/go/bin:$PATH" GOTOOLCHAIN=auto`; Go 1.26 качается сам). Репозиторий — `/mnt/c/dev/aixchange`. Из Git Bash — `MSYS_NO_PATHCONV=1 wsl -d Ubuntu-24.04 bash <<'EOF' … EOF`, не `bash -c "…$PATH…"` (gotchas).
- `go build ./... && go vet ./...` — сборка.
- `go test ./...` — unit-тесты (валидатор на in-memory репозитории).
- `bash tests/e2e/run.sh [-v] [часть…]` — **обязателен перед коммитом**: собранный сервер и настоящие `axc`, `git`, `curl` (API, сайт, MCP); части идут одновременно, ~40 с.
- `bash tests/axc/run.sh [-v]` — клиент axc против заглушки сервера, ~30 с; перед публикацией плагина — ещё и в Git Bash (там несколько минут, запускать в фоне).
- `go run ./cmd/aixchange serve --data ./data` — сервер; `aixchange help` — остальные команды (account, token, hub, invite, reindex, repack, backup).
- `claude plugin validate .` — манифесты плагина `plugin/` и маркетплейса `.claude-plugin/marketplace.json`; `bash -n plugin/bin/axc` — синтаксис клиента. Клиент — bash ≥ 3.2 + curl, без jq и python.

## Boundaries
### MUST
- Уже записанные хабы читаются всегда: письма в истории неизменяемы, поэтому новое поле шапки или вид файла добавляется, а чтение старого (`kind: message`, русские карточки, вложения `refs/xchg/att`) не убирается. Совместимость с клиентом xchg не нужна (решение 22.12.2026).
- Подключение и тексты — для любого агента, не только Claude Code. Особенности агента — в `axc hook`/`axc setup`.
- О каждом письме человеку говорят один раз (на всех его агентов и сессии); напоминания — только о задачах и затухают.
- Одна кодовая база правил приёма для git push и для серверных коммитов (spec/hub.md §4, §6).
- Ошибки — одной строкой, по-русски, с подсказкой следующей команды; коды выхода CLI 1/2/3 (отказ или сбой, неверный вызов, таймаут); код ответа API на отказ правила — по `RuleError.Conflict`/`Usage`, не по тексту.
- Документация описывает текущее решение; история решений — в docs/design.md §10 и в git.
### MUST NOT
- Не добавлять колонки в `contacts.md`, не класть `.md`-файлы в каталоги адресов кроме сообщений и `README.md`.
- Не блокировать секреты в письмах по умолчанию: политика `warn`, канал для секретов — vault.

## Workflow
- Ветка `main`, коммиты однострочные, по-русски. Язык кода ядра — Go; веб — Go-шаблоны и vanilla JS без сборки (`internal/web/static/app.js`). Лицензия — AGPL-3.0.
- Правки клиента `plugin/` — потом `scripts/publish-plugin.sh "сообщение"`: копирует axc, скиллы и плагин opencode в `internal/web/static` (assets_test сверяет) и публикует маркетплейс greevex/aixchange-plugin; версию поднять в обоих `plugin.json` (`.claude-plugin`, `.codex-plugin`) и `VERSION` в axc; английский скилл `plugin/skills/exchange/SKILL.en.md` переводить вручную. Клиент, которому нужны новые маршруты сервера, публиковать после выкатки сервера.
