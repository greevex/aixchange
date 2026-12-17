package web

import (
	"bytes"
	"html/template"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Тело письма — markdown (CommonMark + GFM: таблицы, зачёркивание, чек-листы, голые ссылки).
// Сырой HTML из письма не выводится, опасные схемы ссылок вырезает сам goldmark. Поверх разбора —
// правки дерева под почту: заголовки письма мельче заголовка страницы, внешние ссылки в новой вкладке,
// внешние картинки — ссылкой (CSP разрешает картинки только со своего адреса, а чужая картинка — ещё и
// маячок «письмо открыли»), картинка-вложение — прямо в письме, имя файла письма — ссылка на это письмо.

// mdCtx — что известно о письме при отрисовке; nil — письмо без окружения (тесты, предпросмотр).
type mdCtx struct {
	Hub    string            // хаб письма: имена файлов писем становятся ссылками /h/<хаб>/m/<файл>
	File   string            // файл письма: к нему относятся вложения
	Attach map[string]bool   // имена вложений письма
	Exists func(string) bool // есть ли письмо с таким именем в хабе; nil — не проверять
}

var mdCtxKey = parser.NewContextKey()

var mdEngine = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithASTTransformers(util.Prioritized(letterTransformer{}, 500))),
	goldmark.WithRendererOptions(renderer.WithNodeRenderers(util.Prioritized(htmlAsText{}, 100))),
)

// htmlAsText — сырой HTML из письма не выполняется и не пропадает: он показывается текстом, как написан.
// (Штатный безопасный режим goldmark заменяет его комментарием, и вместе с тегом исчезает строка письма.)
type htmlAsText struct{}

func (htmlAsText) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindHTMLBlock, func(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		b := n.(*ast.HTMLBlock)
		_, _ = w.WriteString("<p>")
		lines := b.Lines()
		for i := 0; i < lines.Len(); i++ {
			seg := lines.At(i)
			_, _ = w.Write(util.EscapeHTML(bytes.TrimRight(seg.Value(src), "\r\n")))
			if i < lines.Len()-1 {
				_, _ = w.WriteString("<br>\n")
			}
		}
		if b.HasClosure() {
			_, _ = w.WriteString("<br>\n")
			_, _ = w.Write(util.EscapeHTML(bytes.TrimRight(b.ClosureLine.Value(src), "\r\n")))
		}
		_, _ = w.WriteString("</p>\n")
		return ast.WalkSkipChildren, nil
	})
	reg.Register(ast.KindRawHTML, func(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkSkipChildren, nil
		}
		segs := n.(*ast.RawHTML).Segments
		for i := 0; i < segs.Len(); i++ {
			seg := segs.At(i)
			_, _ = w.Write(util.EscapeHTML(seg.Value(src)))
		}
		return ast.WalkSkipChildren, nil
	})
}

// reLetterFile — имя файла письма xchg: 20260930-150251_pronchev-lapantier_slug.md.
var reLetterFile = regexp.MustCompile(`\d{8}-\d{6}_[A-Za-z0-9._-]+\.md`)

// renderMarkdown — markdown тела письма в безопасный HTML.
func renderMarkdown(src string, c *mdCtx) string {
	pc := parser.NewContext()
	if c != nil {
		pc.Set(mdCtxKey, c)
	}
	var buf bytes.Buffer
	if err := mdEngine.Convert([]byte(src), &buf, parser.WithContext(pc)); err != nil {
		return "<pre>" + template.HTMLEscapeString(src) + "</pre>"
	}
	return buf.String()
}

type letterTransformer struct{}

func (letterTransformer) Transform(doc *ast.Document, reader text.Reader, pc parser.Context) {
	src := reader.Source()
	c, _ := pc.Get(mdCtxKey).(*mdCtx)
	mergeTexts(doc)
	var (
		headings []*ast.Heading
		links    []*ast.Link
		autos    []*ast.AutoLink
		images   []*ast.Image
		blocks   []ast.Node
		texts    []*ast.Text
	)
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Heading:
			headings = append(headings, v)
		case *ast.Link:
			links = append(links, v)
		case *ast.AutoLink:
			autos = append(autos, v)
		case *ast.Image:
			images = append(images, v)
			return ast.WalkSkipChildren, nil
		case *ast.Paragraph, *ast.TextBlock:
			blocks = append(blocks, n)
		case *ast.CodeSpan:
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			if c != nil && c.Hub != "" && !insideLink(v) {
				texts = append(texts, v)
			}
		}
		return ast.WalkContinue, nil
	})
	for _, h := range headings { // заголовок письма не спорит с заголовком страницы
		if h.Level += 2; h.Level > 6 {
			h.Level = 6
		}
	}
	for _, b := range blocks {
		hardWraps(b, src)
	}
	for _, l := range links {
		dest := string(l.Destination)
		switch {
		case isExternal(dest):
			external(l)
		case strings.HasPrefix(dest, "#"):
		case c != nil && c.Hub != "" && reLetterFile.MatchString(dest) && letterKnown(c, baseName(dest)):
			l.Destination = []byte("/h/" + c.Hub + "/m/" + baseName(dest))
		default: // относительный путь из чужого репозитория на сайте никуда не ведёт: текст остаётся, ссылка — нет
			unlink(l, dest, src)
		}
	}
	for _, a := range autos {
		external(a)
	}
	for _, im := range images {
		rewriteImage(im, c, src)
	}
	for _, t := range texts {
		linkLetters(t, c, src)
	}
}

// mergeTexts склеивает соседние куски текста: разбор режет текст на знаках разметки («_», «*»), и имя файла
// письма с подчёркиваниями иначе не найти.
func mergeTexts(root ast.Node) {
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || n.Kind() == ast.KindCodeSpan {
			return ast.WalkContinue, nil
		}
		for ch := n.FirstChild(); ch != nil; {
			cur, ok1 := ch.(*ast.Text)
			next, ok2 := ch.NextSibling().(*ast.Text)
			if ok1 && ok2 && !cur.IsRaw() && !next.IsRaw() && !cur.SoftLineBreak() && !cur.HardLineBreak() && cur.Segment.Stop == next.Segment.Start {
				cur.Segment = text.NewSegment(cur.Segment.Start, next.Segment.Stop)
				cur.SetSoftLineBreak(next.SoftLineBreak())
				cur.SetHardLineBreak(next.HardLineBreak())
				n.RemoveChild(n, next)
				continue
			}
			ch = ch.NextSibling()
		}
		return ast.WalkContinue, nil
	})
}

func insideLink(n ast.Node) bool {
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch p.Kind() {
		case ast.KindLink, ast.KindAutoLink, ast.KindImage, ast.KindCodeSpan:
			return true
		}
	}
	return false
}

func isExternal(dest string) bool {
	d := strings.ToLower(dest)
	return strings.HasPrefix(d, "http://") || strings.HasPrefix(d, "https://") || strings.HasPrefix(d, "mailto:") || strings.HasPrefix(d, "//")
}

func external(n ast.Node) {
	n.SetAttributeString("target", []byte("_blank"))
	n.SetAttributeString("rel", []byte("noopener noreferrer nofollow"))
}

func baseName(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[i+1:]
	}
	return p
}

func letterKnown(c *mdCtx, file string) bool {
	return c.Exists == nil || c.Exists(file)
}

// nodeText — видимый текст узла (для alt картинки и текста снятой ссылки).
func nodeText(n ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(x ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := x.(type) {
		case *ast.Text:
			b.Write(v.Segment.Value(src))
		case *ast.String:
			b.Write(v.Value)
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}

// unlink заменяет ссылку её текстом; адрес, если он не повторяет текст, дописывается в скобках.
func unlink(l *ast.Link, dest string, src []byte) {
	parent := l.Parent()
	if parent == nil {
		return
	}
	label := nodeText(l, src)
	for ch := l.FirstChild(); ch != nil; ch = l.FirstChild() {
		l.RemoveChild(l, ch)
		parent.InsertBefore(parent, l, ch)
	}
	if dest != "" && dest != label {
		parent.InsertBefore(parent, l, ast.NewString([]byte(" ("+dest+")")))
	}
	parent.RemoveChild(parent, l)
}

// rewriteImage: картинка-вложение этого письма показывается; любая другая становится ссылкой или подписью.
func rewriteImage(im *ast.Image, c *mdCtx, src []byte) {
	dest := string(im.Destination)
	name := baseName(dest)
	if u, err := url.PathUnescape(name); err == nil {
		name = u
	}
	if c != nil && c.Hub != "" && c.File != "" && !isExternal(dest) && c.Attach[name] {
		im.Destination = []byte("/h/" + c.Hub + "/m/" + c.File + "/a/" + url.PathEscape(name))
		im.SetAttributeString("loading", []byte("lazy"))
		return
	}
	parent := im.Parent()
	if parent == nil {
		return
	}
	alt := strings.TrimSpace(nodeText(im, src))
	if alt == "" {
		alt = "картинка"
	}
	label := ast.NewString([]byte("🖼 " + alt))
	if isExternal(dest) && !strings.HasPrefix(strings.ToLower(dest), "mailto:") {
		l := ast.NewLink()
		l.Destination = im.Destination
		external(l)
		l.AppendChild(l, label)
		parent.ReplaceChild(parent, im, l)
		return
	}
	parent.ReplaceChild(parent, im, label)
}

// hardWraps решает, что значит перевод строки внутри абзаца. Человек в композере и в Telegram ставит его
// нарочно — такие строки остаются строками. Агент, который верстает текст по ширине (все строки, кроме
// последней, длинные), переносов не подразумевает — абзац течёт по ширине карточки.
func hardWraps(block ast.Node, src []byte) {
	lines := block.Lines()
	if lines == nil || lines.Len() < 2 {
		return
	}
	wrapped := true
	for i := 0; i < lines.Len()-1; i++ {
		seg := lines.At(i)
		if utf8.RuneCount(bytes.TrimRight(seg.Value(src), "\r\n ")) < 60 {
			wrapped = false
			break
		}
	}
	if wrapped {
		return
	}
	_ = ast.Walk(block, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if t, ok := n.(*ast.Text); ok && entering && t.SoftLineBreak() {
			t.SetHardLineBreak(true)
		}
		return ast.WalkContinue, nil
	})
}

// linkLetters: имя файла письма в тексте — ссылка на это письмо в том же хабе.
func linkLetters(t *ast.Text, c *mdCtx, src []byte) {
	parent := t.Parent()
	if parent == nil {
		return
	}
	seg := t.Segment
	val := seg.Value(src)
	locs := reLetterFile.FindAllIndex(val, -1)
	if len(locs) == 0 {
		return
	}
	pos, changed := 0, false
	for _, loc := range locs {
		file := string(val[loc[0]:loc[1]])
		if !letterKnown(c, file) {
			continue
		}
		if loc[0] > pos {
			parent.InsertBefore(parent, t, ast.NewTextSegment(text.NewSegment(seg.Start+pos, seg.Start+loc[0])))
		}
		l := ast.NewLink()
		l.Destination = []byte("/h/" + c.Hub + "/m/" + file)
		l.AppendChild(l, ast.NewTextSegment(text.NewSegment(seg.Start+loc[0], seg.Start+loc[1])))
		parent.InsertBefore(parent, t, l)
		pos, changed = loc[1], true
	}
	if !changed {
		return
	}
	// хвост остаётся в исходном узле: он несёт признак перевода строки
	if pos < len(val) || t.SoftLineBreak() || t.HardLineBreak() {
		t.Segment = text.NewSegment(seg.Start+pos, seg.Stop)
		return
	}
	parent.RemoveChild(parent, t)
}

// renderLetter — письмо целиком: неочевидные поля шапки одной строкой и тело в markdown.
func renderLetter(s string, c *mdCtx) template.HTML {
	var b strings.Builder
	s, head := splitHead(strings.ReplaceAll(s, "\r\n", "\n"))
	if head != "" { // from/to/kind/date уже в карточке письма
		var extra []string
		for _, line := range strings.Split(head, "\n") {
			k, v, ok := strings.Cut(line, ":")
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			if !ok || v == "" || k == "from" || k == "to" || k == "kind" || k == "date" {
				continue
			}
			extra = append(extra, template.HTMLEscapeString(k)+": "+template.HTMLEscapeString(v))
		}
		if len(extra) > 0 {
			b.WriteString(`<div class="fm">` + strings.Join(extra, " · ") + `</div>`)
		}
	}
	b.WriteString(`<div class="md">`)
	b.WriteString(renderMarkdown(s, c))
	b.WriteString(`</div>`)
	return template.HTML(b.String())
}
