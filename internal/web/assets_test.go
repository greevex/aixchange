package web

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// Все шаблоны разбираются при старте: ошибка в них — паника New, а не 500 в проде.
func TestTemplatesParse(t *testing.T) {
	h := New(nil, []byte("secret"), "http://x.test")
	for _, name := range []string{"overview", "en", "dev", "simple", "limits", "login", "invite", "pair", "pairtext", "token", "telegram",
		"inbox", "hubs", "hub_letters", "hub_people", "hub_projects", "hub_secrets", "hub_settings", "hub_connect", "hub_activity", "compose", "thread", "me", "admin", "error",
		"deep", "loginlink", "recover", "admin_link", "logout"} {
		if h.pages[name] == nil {
			t.Errorf("нет шаблона %s", name)
		}
	}
}

// Сервер раздаёт копии файлов плагина (/axc, /skill, /plugin/opencode.js); копии не должны отставать от plugin/.
func TestEmbeddedPluginAssetsMatch(t *testing.T) {
	for _, c := range []struct{ embedded, source string }{
		{"static/axc", "../../plugin/bin/axc"},
		{"static/skill.md", "../../plugin/skills/exchange/SKILL.md"},
		{"static/skill.en.md", "../../plugin/skills/exchange/SKILL.en.md"},
		{"static/opencode.js", "../../plugin/opencode/aixchange.js"},
	} {
		want, err := os.ReadFile(c.source)
		if err != nil {
			t.Skipf("%s: %v", c.source, err)
		}
		got, err := assets.ReadFile(c.embedded)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))) {
			t.Errorf("%s отстаёт от %s: cp %s internal/web/%s", c.embedded, c.source, c.source, c.embedded)
		}
	}
}

// Шапка письма не попадает в тело: from/to/kind/date уже в карточке, прочие поля — одной строкой .fm.
func TestRenderBodyHidesHead(t *testing.T) {
	got := string(renderBody("---\nfrom: alice\nto: bob\nkind: task\ndate: 2026-09-17T10:00:00Z\ndue: 2026-09-20\nref: docs/x.md\n---\n# Заголовок\n\nтекст\n"))
	if strings.Contains(got, "from: alice") || strings.Contains(got, ">---<") {
		t.Fatalf("шапка в теле: %s", got)
	}
	if !strings.Contains(got, `<div class="fm">due: 2026-09-20 · ref: docs/x.md</div>`) || !strings.Contains(got, "текст") {
		t.Fatalf("поля шапки/тело: %s", got)
	}
	if got := string(renderBody("просто текст без шапки")); !strings.Contains(got, "просто текст") || strings.Contains(got, "fm") {
		t.Fatalf("без шапки: %s", got)
	}
	if got := string(renderBody("---\nfrom: a\nto: b\nkind: note\ndate: x\n---\nтело")); strings.Contains(got, "fm") || !strings.Contains(got, "тело") {
		t.Fatalf("шапка без лишних полей не рисуется: %s", got)
	}
}

// Фильтр вебхука по-человечески: пресеты, перечисления и неизвестные типы как есть.
func TestEventsLabel(t *testing.T) {
	for in, want := range map[string]string{"*": "все события", "member.*,hub.*": "только администрирование", "message.created,task.overdue": "письма, просрочено", "custom.x": "custom.x", "": "все события"} {
		if got := eventsLabel(in); got != want {
			t.Errorf("eventsLabel(%q) = %q, want %q", in, got, want)
		}
	}
}
