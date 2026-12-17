package hub

import (
	"fmt"
	"strings"
	"time"
)

// Message — разобранный файл письма xchg.
type Message struct {
	From, To, Kind, Date   string // Kind приведён: task или note (см. NormKind)
	Re, Ref, ForwardedFrom string
	Secret, Attachments    string
	Due                    string // (+) срок задачи; xchg игнорирует
	Fields                 map[string]string
	Title                  string
	Body                   string // всё после шапки
}

// NormKind приводит вид письма к двум значениям индекса: task и note. Клиент xchg с версии 0.8 пишет
// сообщения как kind: message; note и письмо без kind — тоже сообщения (docs/hubs.md xchg).
func NormKind(k string) (string, bool) {
	switch strings.TrimSpace(k) {
	case "task":
		return "task", true
	case "note", "message", "":
		return "note", true
	}
	return "", false
}

// headFields — поля шапки, которые читают сервер и клиент xchg: в новом письме каждое встречается один раз.
var headFields = map[string]bool{"from": true, "to": true, "kind": true, "date": true, "re": true, "ref": true,
	"due": true, "secret": true, "attachments": true, "forwarded_from": true}

// ParseMessage разбирает frontmatter и тело. Ошибка — только если шапки нет вовсе.
// При повторе поля берётся первое вхождение — как у клиента xchg (он читает первую строку «^поле:»).
func ParseMessage(content string) (*Message, error) {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return nil, fmt.Errorf("нет шапки --- в начале файла")
	}
	m := &Message{Fields: map[string]string{}}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
		line := lines[i]
		if j := strings.Index(line, "#"); j >= 0 && (j == 0 || line[j-1] == ' ') {
			line = line[:j] // комментарий после поля, как в примерах xchg
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			continue
		}
		if _, dup := m.Fields[k]; !dup {
			m.Fields[k] = v
		}
	}
	if end < 0 {
		return nil, fmt.Errorf("шапка не закрыта строкой ---")
	}
	m.From = m.Fields["from"]
	m.To = m.Fields["to"]
	m.Kind = m.Fields["kind"]
	if k, ok := NormKind(m.Kind); ok {
		m.Kind = k
	}
	m.Date = m.Fields["date"]
	m.Re = m.Fields["re"]
	m.Ref = m.Fields["ref"]
	m.ForwardedFrom = m.Fields["forwarded_from"]
	m.Secret = m.Fields["secret"]
	m.Attachments = m.Fields["attachments"]
	m.Due = m.Fields["due"]
	m.Body = strings.Join(lines[end+1:], "\n")
	for _, line := range lines[end+1:] {
		if strings.HasPrefix(line, "# ") {
			m.Title = strings.TrimSpace(strings.TrimPrefix(line, "# "))
			break
		}
	}
	return m, nil
}

// StrictHead проверяет шапку НОВОГО письма так, чтобы сервер и клиент xchg прочли её одинаково (R4):
// границы — строки ровно «---», известные поля начинаются с первой колонки и не повторяются.
// Иначе письмо с двумя from показывало бы серверу одного отправителя, а клиенту xchg — другого.
func StrictHead(content string) error {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) == 0 || lines[0] != "---" {
		return fmt.Errorf("первая строка письма — ровно «---», без пробелов")
	}
	seen := map[string]bool{}
	for i := 1; i < len(lines); i++ {
		line := lines[i]
		if line == "---" {
			return nil
		}
		if strings.TrimSpace(line) == "---" {
			return fmt.Errorf("шапка закрывается строкой ровно «---», без пробелов")
		}
		k, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name := strings.TrimSpace(k)
		if !headFields[name] {
			continue
		}
		if k != name {
			return fmt.Errorf("поле %s в шапке начинается с первой колонки, без отступа", name)
		}
		if seen[name] {
			return fmt.Errorf("поле %s в шапке повторяется", name)
		}
		seen[name] = true
	}
	return fmt.Errorf("шапка не закрыта строкой ---")
}

// Check проверяет обязательные поля письма (R4).
func (m *Message) Check() error {
	if m.From == "" || m.To == "" || m.Date == "" {
		return fmt.Errorf("в шапке письма обязательны from, to, date")
	}
	if _, ok := NormKind(m.Fields["kind"]); !ok {
		return fmt.Errorf("kind должен быть task или message (note), а не %q", m.Fields["kind"])
	}
	h, p := SplitFrom(m.From)
	if !ValidName(h) || (p != "" && !ValidProject(p)) {
		return fmt.Errorf("плохой from: %q", m.From)
	}
	if _, err := time.Parse(time.RFC3339, m.Date); err != nil {
		return fmt.Errorf("date должен быть в ISO-8601 (2026-09-16T10:12:00Z), а не %q", m.Date)
	}
	return nil
}

// OneLine сообщает, годится ли значение для поля шапки: без переводов строк (иначе значением одного поля
// можно дописать в шапку другое).
func OneLine(v string) bool { return !strings.ContainsAny(v, "\r\n") }

// Render собирает файл письма из полей — так пишет сервер.
func Render(fields [][2]string, body string) string {
	var b strings.Builder
	b.WriteString("---\n")
	for _, kv := range fields {
		if kv[1] == "" {
			continue
		}
		b.WriteString(kv[0])
		b.WriteString(": ")
		b.WriteString(strings.NewReplacer("\r", " ", "\n", " ").Replace(kv[1]))
		b.WriteString("\n")
	}
	b.WriteString("---\n")
	b.WriteString(body)
	if !strings.HasSuffix(body, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}
