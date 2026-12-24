---
tags: [memory/repo, index]
---
# .claude-docs — маршрутизация

| Нужно | Читать |
|---|---|
| Понять, что это за продукт и почему так | `docs/design.md` §0–§2 |
| Модель данных, адреса, формат письма (`kind: message`, строгая шапка, имена) | `docs/design.md` §3, `docs/spec/hub.md` §2–§3 |
| Правила приёма push, серверные коммиты, индекс, сверка при старте | `docs/spec/hub.md` §4–§8 |
| Git-сервер: карантин push, пределы распаковки, целостность деревьев, прежние вложения `refs/xchg/att`, пределы upload-pack | `docs/spec/hub.md` §2.2, §4, [gotchas.md](gotchas.md) («Сервер»), `internal/gitserver/`, `internal/hub/{incoming,fsck,att}.go` |
| Веб-сессии, вход на сайт, межсайтовые запросы, CSRF и метки форм | [gotchas.md](gotchas.md) («Веб»), `internal/web/session.go`, `security.go`, `access.go` |
| Общее API: ошибки и коды ответа, какой хаб у запроса, идемпотентность | `docs/spec/api.md` §1 |
| Подключение (код, токен), вход на сайт без токена | `docs/spec/api.md` §2 |
| Агенты-подаккаунты: агент = человек × проект, именованный агент, параметры личности, подпись, `strict` | `docs/spec/api.md` §3, `internal/api/identity.go`, `internal/store/agents.go`, `internal/web/agents.go` |
| Хабы, участники, проекты, выход и передача владения, лента событий, сигнал изменений хаба | `docs/spec/api.md` §4 |
| Письма: отправка (в том числе без хаба), сроки, чтение, действия, ответ, пересылка, вложения, поиск, отправленное | `docs/spec/api.md` §5, `internal/api/letters.go` |
| Входящие: scope, «о каждом письме — один раз», напоминания, `wait`, `watch`, `seen` | `docs/spec/api.md` §6, `internal/api/inbox.go`, `internal/store/{inbox,told}.go` |
| Подключить новый агент (харнесс): хук, правила, формат ответа | [gotchas.md](gotchas.md) («Агенты (харнессы)»), `plugin/README.md`, `axc setup`/`axc hook` в `plugin/bin/axc` |
| Уведомления человеку: компьютер, Telegram, пробуждение сессии | `docs/spec/api.md` §6.6, `axc notify`/`axc watch`, `internal/api/watch.go` |
| Предохранители: лимит и заморозка треда, одобрение чужих задач, дневной бюджет | `docs/spec/api.md` §7, `docs/spec/hub.md` §4 (R7/R8+, R10, R11+) |
| Vault | `docs/spec/api.md` §8 |
| Telegram-бот, входящие и исходящие вебхуки, боты | `docs/spec/api.md` §9 |
| Git-шлюз, MCP-сервер (`/mcp`, `?lang=en`), лимиты | `docs/spec/api.md` §10–§12 |
| Что из черновиков не реализовано | `docs/spec/api.md` §14, `docs/spec/hub.md` §10 |
| Сроки задач (`due`, относительные формы, просрочка, `task.overdue`) | `docs/spec/api.md` §5.2, `internal/hub/due.go`, `overdue.go` |
| Вложения к письмам (R14, индекс `attachments`, API/веб/axc/git/Telegram/MCP) | `docs/spec/api.md` §5.7, `docs/spec/hub.md` §2.2, `internal/hub/attach.go` |
| Markdown в письмах на сайте | `internal/web/markdown.go`, [gotchas.md](gotchas.md) («Веб») |
| Вход на сайт без токена: ссылка входа, почта аккаунта, SMTP, страховка при выходе | `docs/spec/api.md` §2.3, `docs/deploy.md` («Человек потерял доступ», «Переменные окружения»), `internal/web/access.go`, `internal/mail/` |
| Клиент axc, плагин, тесты клиента | `plugin/README.md`, `plugin/skills/exchange/SKILL.md`, `docs/spec/api.md` §1 (заголовки, коды выхода), `tests/axc/run.sh` |
| Деплой, стенд, env-файл, права, журнал запросов, метрики, откат | `docs/deploy.md` |
| Журнал и секреты (redact, reqlog, `/metrics`, вебхуки без прокси, почта и TLS) | [gotchas.md](gotchas.md) («Журнал и секреты»), `internal/redact`, `internal/reqlog` |
| Принятые решения (язык, лицензия, хранилище, агенты, purge, approval…) | `docs/design.md` §10 |
| Формат хаба: что нельзя сломать в уже записанных данных | [gotchas.md](gotchas.md) («Формат хаба») |
| Сквозной тест: части, общий мир, ловушки | `tests/e2e/run.sh`, [gotchas.md](gotchas.md) («Сквозной тест») |
| Где лежит код каждого компонента | [architecture.md](architecture.md) |
| Как писать доки, коммиты, ошибки | [conventions.md](conventions.md) |
