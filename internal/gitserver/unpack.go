package gitserver

import (
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"

	"github.com/greevex/aixchange/internal/hub"
)

// Распаковка push с пределами. Pack присылает любой участник хаба с токеном, а go-git верит заявленным
// размерам: объект «на 2 ГБ» из пары мегабайт нулей или дельта с таким же заявленным результатом
// раздували память процесса. Поэтому pack сначала целиком ложится файлом в карантин (без замка хаба, с
// дедлайном чтения), затем проходит предварительный просмотр заголовков — число объектов, заявленный
// размер каждого объекта и результата каждой дельты, суммарный объём, — и только потом разбирается go-git
// в хранилище карантина. go-git 5.19 сам обрезает распаковку объекта по заявленному размеру
// (ErrInflatedSizeMismatch), так что заявленное и есть потолок.

const (
	maxPushObjects  = 50_000    // объектов в одном pack
	maxPushUnpacked = 256 << 20 // байт распаковки на pack: объекты, дельты и их результаты
	maxTreeBytes    = 8 << 20   // дерево, коммит, тег
	maxObjectBytes  = max(hub.MaxBlobBytes, maxTreeBytes)
	maxPushBody     = maxPushUnpacked + 64<<20 // тело push после gzip: сжатый pack не больше распакованного
	maxUploadBody   = 8 << 20                  // тело запроса upload-pack (want/have)
	readIdle        = 2 * time.Minute          // сколько ждать следующего байта тела запроса
)

// limitError — отказ по пределам: повтор не поможет, клиенту — строка «aixchange: отказ — …».
type limitError struct{ msg string }

func (e *limitError) Error() string { return e.msg }

func limitf(format string, a ...any) error { return &limitError{msg: fmt.Sprintf(format, a...)} }

// body — тело запроса: gzip распаковывается, после распаковки — не больше limit байт.
func body(r *http.Request, rd io.Reader, limit int64) (io.Reader, error) {
	if rd == nil {
		rd = r.Body
	}
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(rd)
		if err != nil {
			return nil, err
		}
		rd = zr
	}
	return &capReader{r: rd, max: limit}, nil
}

// capReader — io.LimitReader с отказом: молча оборванный поток выглядел бы повреждённым pack.
type capReader struct {
	r    io.Reader
	n    int64
	max  int64
	over bool
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.over {
		return 0, c.err()
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.max {
		c.over = true
		return n, c.err()
	}
	return n, err
}

func (c *capReader) err() error {
	return limitf("тело запроса больше %d МБ: раздели push на части", c.max>>20)
}

// idleReader продлевает дедлайн чтения тела, пока данные идут: клиент, который замолчал на idle, получает
// обрыв, а не держит запрос вечно. Без поддержки дедлайнов у ResponseWriter — просто чтение.
type idleReader struct {
	r    io.Reader
	rc   *http.ResponseController
	idle time.Duration
	last time.Time
	off  bool
}

func (ir *idleReader) Read(p []byte) (int, error) {
	if now := time.Now(); !ir.off && now.Sub(ir.last) > time.Second {
		if err := ir.rc.SetReadDeadline(now.Add(ir.idle)); err != nil {
			ir.off = true
		}
		ir.last = now
	}
	return ir.r.Read(p)
}

// clear снимает дедлайн, когда тело прочитано: дальше идут проверка и ответ.
func (ir *idleReader) clear() {
	if !ir.off && !ir.last.IsZero() {
		_ = ir.rc.SetReadDeadline(time.Time{})
	}
}

// unpack кладёт объекты pack'а pf в хранилище карантина in. Thin-pack'и (ref-delta на объекты, которых нет
// в pack'е) разрешаются через хаб — так шлёт настоящий git push. Пустой pack (только ссылки) — не ошибка.
func unpack(in *hub.Incoming, pf io.Reader) error {
	if pf == nil {
		return nil
	}
	br := bufio.NewReader(pf)
	head, err := br.Peek(4)
	if errors.Is(err, io.EOF) || (err == nil && string(head) != "PACK") {
		return nil
	}
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(in.Dir(), "push-*.pack")
	if err != nil {
		return err
	}
	defer func() { // разобранный pack больше не нужен, а квота хаба считается вместе с карантином
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	if _, err := io.Copy(f, br); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := checkPack(bufio.NewReader(f)); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	p, err := packfile.NewParserWithStorage(packfile.NewScanner(f), in.Storer(), sizeObserver{})
	if err != nil {
		return err
	}
	_, err = p.Parse()
	if errors.Is(err, packfile.ErrMalformedPackFile) || errors.Is(err, packfile.ErrInflatedSizeMismatch) ||
		errors.Is(err, packfile.ErrInvalidDelta) {
		return errBadPack(err)
	}
	return err
}

// errBadPack — pack не разбирается: это не предел, а повреждение (или не git на том конце).
func errBadPack(err error) error {
	return &limitError{msg: "pack повреждён (" + err.Error() + "): git fsck в клоне и повтори push"}
}

// checkPack — предварительный просмотр pack'а: заголовки объектов и начала дельт (там записан размер
// результата). Распаковывается каждый объект, но не больше заявленного, а заявленное проверено до распаковки.
func checkPack(r io.Reader) error {
	sc := packfile.NewScanner(r)
	_, count, err := sc.Header()
	if err != nil {
		return errBadPack(err)
	}
	if count > maxPushObjects {
		return limitf("в push %d объектов, предел %d: раздели push на части", count, maxPushObjects)
	}
	var total int64
	add := func(n int64) error {
		if total += n; total > maxPushUnpacked {
			return limitf("push после распаковки больше %d МБ: раздели его на части", maxPushUnpacked>>20)
		}
		return nil
	}
	head := &deltaHead{}
	for i := uint32(0); i < count; i++ {
		oh, err := sc.NextObjectHeader()
		if err != nil {
			return errBadPack(err)
		}
		lim := int64(maxObjectBytes)
		switch oh.Type {
		case plumbing.BlobObject:
			lim = hub.MaxBlobBytes
		case plumbing.CommitObject, plumbing.TreeObject, plumbing.TagObject:
			lim = maxTreeBytes
		case plumbing.OFSDeltaObject, plumbing.REFDeltaObject:
		default:
			return errBadPack(fmt.Errorf("объект типа %d", oh.Type))
		}
		if err := tooBig(oh.Type, oh.Length, lim); err != nil {
			return err
		}
		if err := add(oh.Length); err != nil {
			return err
		}
		head.n = 0
		n, _, err := sc.NextObject(head)
		if err == nil && n != oh.Length {
			err = fmt.Errorf("объект %d байт, заявлено %d", n, oh.Length)
		}
		if err != nil {
			return errBadPack(err)
		}
		if !oh.Type.IsDelta() {
			continue
		}
		target, ok := head.target()
		if !ok {
			return errBadPack(errors.New("заголовок дельты"))
		}
		if err := tooBig(plumbing.AnyObject, target, maxObjectBytes); err != nil {
			return err
		}
		if err := add(target); err != nil {
			return err
		}
	}
	return nil
}

func tooBig(t plumbing.ObjectType, n, lim int64) error {
	if n <= lim {
		return nil
	}
	what := "объект"
	switch t {
	case plumbing.BlobObject:
		what = "файл"
	case plumbing.TreeObject:
		what = "дерево"
	case plumbing.CommitObject:
		what = "коммит"
	case plumbing.OFSDeltaObject, plumbing.REFDeltaObject:
		what = "дельта"
	}
	return limitf("%s в push: %d байт после распаковки, предел %d МБ", what, n, lim>>20)
}

// deltaHead — начало дельты: два числа LEB128 (размер базы и размер результата); остальное — в никуда.
type deltaHead struct {
	b [20]byte
	n int
}

func (d *deltaHead) Write(p []byte) (int, error) {
	if d.n < len(d.b) {
		d.n += copy(d.b[d.n:], p)
	}
	return len(p), nil
}

func (d *deltaHead) target() (int64, bool) {
	b := d.b[:d.n]
	var v [2]uint64
	for k := range v {
		for shift := uint(0); ; shift += 7 {
			if len(b) == 0 || shift > 56 {
				return 0, false
			}
			c := b[0]
			b = b[1:]
			v[k] |= uint64(c&0x7f) << shift
			if c&0x80 == 0 {
				break
			}
		}
	}
	if v[1] > 1<<40 {
		return 1 << 40, true
	}
	return int64(v[1]), true
}

// sizeObserver — предел по типу для объектов из дельт: тип результата дельты известен только после разбора.
type sizeObserver struct{}

func (sizeObserver) OnHeader(uint32) error { return nil }

func (sizeObserver) OnInflatedObjectHeader(t plumbing.ObjectType, n int64, _ int64) error {
	lim := int64(maxTreeBytes)
	if t == plumbing.BlobObject {
		lim = hub.MaxBlobBytes
	}
	return tooBig(t, n, lim)
}

func (sizeObserver) OnInflatedObjectContent(plumbing.Hash, int64, uint32, []byte) error { return nil }

func (sizeObserver) OnFooter(plumbing.Hash) error { return nil }
