package web

import (
	"strings"
	"testing"
)

func md(src string, c *mdCtx) string { return renderMarkdown(src, c) }

func TestMarkdownBasics(t *testing.T) {
	got := md("# Заголовок\n\nТекст с **жирным**, *курсивом*, `кодом` и ~~зачёркнутым~~.\n\n1. раз\n2. два\n   - вложенный\n\n> цитата\n\n```go\nfmt.Println(\"<b>\")\n```\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n- [x] сделано\n- [ ] нет\n", nil)
	for _, want := range []string{
		"<h3>Заголовок</h3>", "<strong>жирным</strong>", "<em>курсивом</em>", "<code>кодом</code>", "<del>зачёркнутым</del>",
		"<ol>", "<ul>", "<blockquote>", `<pre><code class="language-go">`, "&lt;b&gt;", "<table>", "<th>a</th>", "<td>2</td>",
		`type="checkbox"`, "checked",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("нет %q в:\n%s", want, got)
		}
	}
}

func TestMarkdownIsSafe(t *testing.T) {
	got := md("<script>alert(1)</script>\n\n<img src=x onerror=alert(1)>\n\ninline <b onclick=\"x()\">html</b>\n\n[жми](javascript:alert(1)) [и тут](data:text/html;base64,AAAA) [vb](vbscript:x)\n\n![x](javascript:alert(2))\n\n<a href=\"javascript:alert(3)\">a</a>\n", nil)
	for _, bad := range []string{"<script", "<img", "<b ", "<a href=\"javascript", `href="javascript`, `href="vbscript`, `href="data:`, `src="javascript`} {
		if strings.Contains(strings.ToLower(got), bad) {
			t.Errorf("в выводе осталось %q:\n%s", bad, got)
		}
	}
	// сырой HTML виден текстом, а не пропадает
	for _, want := range []string{"&lt;script&gt;alert(1)&lt;/script&gt;", "inline &lt;b onclick=&quot;x()&quot;&gt;html&lt;/b&gt;"} {
		if !strings.Contains(got, want) {
			t.Errorf("нет %q в:\n%s", want, got)
		}
	}
}

func TestMarkdownLinksAndImages(t *testing.T) {
	c := &mdCtx{Hub: "work", File: "20260917-100000_alice_plan.md", Attach: map[string]bool{"shot.png": true, "схема 1.png": true},
		Exists: func(f string) bool { return f == "20260916-090000_bob-api_spec.md" }}
	got := md("Смотри https://example.com/a?b=1 и [доку](https://example.com/doc), ещё [локальное](docs/x.md) и [якорь](#p).\n\n"+
		"Ответ на 20260916-090000_bob-api_spec.md, а 20260101-000000_x_нет.md и 20260915-090000_bob_missing.md — не ссылки.\n\n"+
		"`20260916-090000_bob-api_spec.md` в коде — не ссылка.\n\n"+
		"![снимок](shot.png) ![схема](схема%201.png) ![чужая](https://evil.example/pixel.gif) ![нет](missing.png)\n", c)
	for _, want := range []string{
		`<a href="https://example.com/a?b=1" target="_blank" rel="noopener noreferrer nofollow">`,
		`<a href="https://example.com/doc" target="_blank" rel="noopener noreferrer nofollow">доку</a>`,
		`локальное (docs/x.md)`, `<a href="#p">якорь</a>`,
		`<a href="/h/work/m/20260916-090000_bob-api_spec.md">20260916-090000_bob-api_spec.md</a>`,
		`<code>20260916-090000_bob-api_spec.md</code>`,
		`<img src="/h/work/m/20260917-100000_alice_plan.md/a/shot.png" alt="снимок" loading="lazy">`,
		`/a/%D1%81%D1%85%D0%B5%D0%BC%D0%B0%201.png" alt="схема"`,
		`<a href="https://evil.example/pixel.gif" target="_blank" rel="noopener noreferrer nofollow">🖼 чужая</a>`,
		`🖼 нет`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("нет %q в:\n%s", want, got)
		}
	}
	for _, bad := range []string{`href="docs/x.md"`, `m/20260915-090000_bob_missing.md"`, `<img src="https://evil`, `src="missing.png"`} {
		if strings.Contains(got, bad) {
			t.Errorf("не должно быть %q в:\n%s", bad, got)
		}
	}
}

func TestMarkdownLineBreaks(t *testing.T) {
	// короткие строки человека — строки
	if got := md("Привет!\nПроверь, пожалуйста:\nпервое\nвторое\n", nil); strings.Count(got, "<br>") != 3 {
		t.Errorf("короткие строки должны остаться строками:\n%s", got)
	}
	// свёрстанный по ширине абзац течёт
	long := strings.Repeat("слово ", 14)
	if got := md(long+"\n"+long+"\nхвост.\n", nil); strings.Contains(got, "<br>") {
		t.Errorf("свёрстанный абзац не должен рваться:\n%s", got)
	}
	// в списке — то же правило
	if got := md("- пункт\n  продолжение\n", nil); !strings.Contains(got, "<br>") {
		t.Errorf("перенос в пункте списка:\n%s", got)
	}
}

func TestRenderLetterHead(t *testing.T) {
	got := string(renderLetter("---\nfrom: alice\nto: bob\nkind: task\ndate: 2026-09-17T10:00:00Z\ndue: 2026-09-20\n---\n# Заголовок\n\nтекст\n", nil))
	if !strings.Contains(got, `<div class="fm">due: 2026-09-20</div>`) || !strings.Contains(got, `<div class="md"><h3>Заголовок</h3>`) || strings.Contains(got, "from: alice") {
		t.Errorf("шапка и тело:\n%s", got)
	}
}
