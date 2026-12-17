package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/greevex/aixchange/internal/store"
)

// errIndexMoved — отметку индекса за время транзакции сдвинул другой процесс; транзакция откатывается.
var errIndexMoved = errors.New("индекс хаба уже сдвинут другим процессом")

// Index применяет коммиты (родители раньше детей) к индексу хаба и переставляет отметку from → tip. Если
// отметка уже не from (её сдвинул другой процесс), ничего не записывается и возвращается errIndexMoved.
func Index(ctx context.Context, st *store.Store, repo *git.Repository, slug string, commits []*object.Commit, from string, tip plumbing.Hash) error {
	received := time.Now().UTC().Format(time.RFC3339) // письма приняты сейчас: по этому времени считаются лимиты
	return st.Batch(ctx, func(tx *store.Tx) error {
		for _, c := range commits {
			if err := indexCommit(ctx, tx, repo, slug, c, received); err != nil {
				return fmt.Errorf("коммит %s: %w", c.Hash.String()[:8], err)
			}
		}
		ok, err := tx.MoveIndexedCommit(slug, from, tip.String())
		if err == nil && !ok {
			err = errIndexMoved
		}
		return err
	})
}

// Reindex пересобирает индекс хаба с нуля по всей истории main. События без коммита (участники, настройки хаба,
// треды, одобрения, просрочки, бюджет) в git не записаны — они переносятся в той же транзакции: после событий из git,
// с новыми seq и прежними типом, файлом, данными и временем. События из git получают время своего коммита.
func Reindex(ctx context.Context, st *store.Store, repo *git.Repository, slug string) (int, error) {
	tip, err := Tip(repo)
	if err != nil {
		return 0, err
	}
	var commits []*object.Commit
	if !tip.IsZero() {
		if commits, err = CommitsBetween(repo, plumbing.ZeroHash, tip, 0); err != nil {
			return 0, err
		}
	}
	err = st.Batch(ctx, func(tx *store.Tx) error {
		kept, err := tx.ServiceEvents(slug)
		if err != nil {
			return err
		}
		if err := tx.ClearIndex(slug); err != nil {
			return err
		}
		for _, c := range commits {
			before, err := tx.HubSeq(slug)
			if err != nil {
				return err
			}
			// пересборка: когда письмо принял сервер, уже не узнать — берём дату из шапки
			if err := indexCommit(ctx, tx, repo, slug, c, ""); err != nil {
				return fmt.Errorf("коммит %s: %w", c.Hash.String()[:8], err)
			}
			if err := tx.StampEvents(slug, before, c.Committer.When); err != nil {
				return err
			}
		}
		if err := tx.SlotTimesFromEvents(slug); err != nil {
			return err
		}
		for _, e := range kept {
			if err := tx.RestoreEvent(e); err != nil {
				return err
			}
		}
		if tip.IsZero() {
			return nil
		}
		return tx.SetIndexedCommit(slug, tip.String())
	})
	if err != nil {
		return len(commits), err
	}
	seq, _ := st.HubSeq(ctx, slug)
	return len(commits), st.AfterReindex(ctx, slug, seq)
}

func indexCommit(ctx context.Context, tx *store.Tx, repo *git.Repository, slug string, c *object.Commit, received string) error {
	parentTree, err := TreeOf(repo, FirstParent(c))
	if err != nil {
		return err
	}
	tree, err := c.Tree()
	if err != nil {
		return err
	}
	changes, err := Changes(ctx, parentTree, tree)
	if err != nil {
		return err
	}
	sha := c.Hash.String()
	for _, ch := range changes {
		switch {
		case ch.Path == "contacts.md" && ch.Action != Delete:
			content, err := BlobContent(repo, ch.Hash)
			if err != nil {
				return err
			}
			var rows []struct{ Login, Name, Aliases, Contact string }
			for _, r := range ParseContacts(content) {
				rows = append(rows, struct{ Login, Name, Aliases, Contact string }{r.Login, r.Name, r.Aliases, r.Contact})
			}
			if err := tx.SyncContacts(slug, rows); err != nil {
				return err
			}
			seq, err := tx.NextSeq(slug)
			if err != nil {
				return err
			}
			if err := tx.Event(slug, seq, "contacts.changed", "contacts.md", "", sha); err != nil {
				return err
			}
			continue
		}
		loc, ok := ParsePath(ch.Path)
		if !ok {
			continue
		}
		if loc.Base == "README.md" && ch.Action != Delete {
			if err := indexCard(tx, repo, slug, loc, ch, sha); err != nil {
				return err
			}
			continue
		}
		if IsAttachmentFile(loc.Base) && ch.Action == Insert {
			if err := indexAttachment(tx, repo, slug, loc, ch, c.Author.Name, sha); err != nil {
				return err
			}
			continue
		}
		if !IsMessageFile(loc.Base) {
			continue
		}
		switch ch.Action {
		case Insert:
			if err := indexNewMessage(tx, repo, slug, loc, ch, sha, received); err != nil {
				return err
			}
		case Rename:
			if err := indexMove(tx, repo, slug, loc, ch, sha, received); err != nil {
				return err
			}
		case Modify:
			// чужие письма не редактируют; в импорте — переиндексируем как новое
			if err := indexNewMessage(tx, repo, slug, loc, ch, sha, received); err != nil {
				return err
			}
		}
	}
	return nil
}

func indexCard(tx *store.Tx, repo *git.Repository, slug string, loc Loc, ch Change, sha string) error {
	content, err := BlobContent(repo, ch.Hash)
	if err != nil {
		return err
	}
	// Карточки и паспорта пишут и старый xchg (по-русски), и новый (по-английски): читаем оба.
	field := func(keys ...string) string {
		for _, line := range strings.Split(content, "\n") {
			for _, key := range keys {
				if strings.HasPrefix(line, key+":") {
					return strings.TrimSpace(strings.TrimPrefix(line, key+":"))
				}
			}
		}
		return ""
	}
	switch loc.Kind {
	case DirProject:
		if err := tx.UpsertProject(slug, loc.Project, field("Repository", "Репозиторий"), field("Owner", "Владелец")); err != nil {
			return err
		}
		if ch.Action == Insert {
			return event(tx, slug, "project.added", loc.Path, map[string]string{"project": loc.Project}, sha)
		}
	case DirAgent:
		if err := tx.UpsertSlot(slug, loc.Project, loc.User, field("Repository", "Репозиторий"), field("Repository docs", "Документация репозитория")); err != nil {
			return err
		}
		if ch.Action == Insert {
			return event(tx, slug, "slot.added", loc.Path, map[string]string{"project": loc.Project, "handle": loc.User}, sha)
		}
	}
	return nil
}

func statusFor(loc Loc, to string) (status, claimedBy string) {
	if loc.Done {
		return "done", ""
	}
	if loc.Kind == DirAgent && loc.Label() != to {
		return "open", loc.User + "/" + loc.Project
	}
	return "open", ""
}

func indexNewMessage(tx *store.Tx, repo *git.Repository, slug string, loc Loc, ch Change, sha, received string) error {
	content, err := BlobContent(repo, ch.Hash)
	if err != nil {
		return err
	}
	m, err := ParseMessage(content)
	if err != nil {
		return nil // импорт: нечитаемые файлы пропускаем
	}
	h, p := SplitFrom(m.From)
	status, claimedBy := statusFor(loc, m.To)
	root := loc.Base
	if m.Re != "" {
		root = m.Re
		if prev, err := tx.GetMessage(slug, m.Re); err != nil {
			return err
		} else if prev != nil && prev.ThreadRoot != "" {
			root = prev.ThreadRoot
		}
	}
	seq, err := tx.NextSeq(slug)
	if err != nil {
		return err
	}
	due, _ := NormDue(m.Due) // непонятный срок из чужого письма просто не индексируется
	if received == "" {
		received = m.Date
	}
	if _, ok := NormKind(m.Fields["kind"]); !ok {
		m.Kind = "note" // импорт: письмо с незнакомым kind читают как сообщение, а не держат вечно открытым
	}
	row := &store.MessageRow{
		Hub: slug, File: loc.Base, Dir: loc.Dir, FromHandle: h, FromProject: p, ToLabel: m.To, Kind: m.Kind,
		Title: m.Title, Date: m.Date, Re: m.Re, Ref: m.Ref, Secret: m.Secret, Status: status, ClaimedBy: claimedBy,
		ThreadRoot: root, Trust: "member", SecretFlag: ScanSecrets(m.Body) != "", SeqCreated: seq, SeqUpdated: seq, CommitSHA: sha,
		Due: due, ReceivedAt: received,
	}
	if m.Kind == "note" {
		row.Status = "note"
	}
	if err := tx.UpsertMessage(row); err != nil {
		return err
	}
	if err := tx.PutBody(slug, loc.Base, m.Title, m.Body); err != nil {
		return err
	}
	return tx.Event(slug, seq, "message.created", loc.Base, payload(map[string]string{
		"path": loc.Path, "from": m.From, "to": m.To, "kind": m.Kind, "title": m.Title,
	}), sha)
}

// indexAttachment — событие attachment.added (письмо, имя, размер, кто): лента, вебхуки, ожидающие агенты.
func indexAttachment(tx *store.Tx, repo *git.Repository, slug string, loc Loc, ch Change, by, sha string) error {
	letter, name, ok := SplitAttachment(loc.Base)
	if !ok {
		return nil
	}
	size := int64(0)
	if blob, err := repo.BlobObject(ch.Hash); err == nil {
		size = blob.Size
	}
	title := ""
	if row, _ := tx.GetMessage(slug, letter); row != nil {
		title = row.Title
	}
	if err := tx.BumpAttachments(slug, letter); err != nil {
		return err
	}
	if err := tx.PutAttachment(slug, letter, name, ch.Path, size, by); err != nil {
		return err
	}
	seq, err := tx.NextSeq(slug)
	if err != nil {
		return err
	}
	return tx.Event(slug, seq, "attachment.added", letter, payload(map[string]string{
		"path": ch.Path, "name": name, "size": fmt.Sprint(size), "title": title, "by": by,
	}), sha)
}

func indexMove(tx *store.Tx, repo *git.Repository, slug string, loc Loc, ch Change, sha, received string) error {
	row, err := tx.GetMessage(slug, loc.Base)
	if err != nil {
		return err
	}
	if row == nil {
		// письмо не индексировалось (например, импорт с пропуском) — индексируем по месту
		return indexNewMessage(tx, repo, slug, loc, ch, sha, received)
	}
	status, claimedBy := statusFor(loc, row.ToLabel)
	if row.Kind == "note" {
		status = "note"
	}
	seq, err := tx.NextSeq(slug)
	if err != nil {
		return err
	}
	if err := tx.MoveMessage(slug, loc.Base, loc.Dir, status, claimedBy, seq, sha); err != nil {
		return err
	}
	typ := "task.moved"
	switch {
	case loc.Done:
		typ = "task.done"
	case claimedBy != "" && row.ClaimedBy == "":
		typ = "task.claimed"
	case claimedBy == "" && row.ClaimedBy != "":
		typ = "task.released"
	}
	return tx.Event(slug, seq, typ, loc.Base, payload(map[string]string{
		"from_path": ch.OldPath, "path": loc.Path, "by": claimedBy, "was": row.ClaimedBy, "to": row.ToLabel, "title": row.Title,
	}), sha)
}

func event(tx *store.Tx, slug, typ, file string, data map[string]string, sha string) error {
	seq, err := tx.NextSeq(slug)
	if err != nil {
		return err
	}
	return tx.Event(slug, seq, typ, file, payload(data), sha)
}

func payload(data map[string]string) string {
	b, _ := json.Marshal(data)
	return string(b)
}
