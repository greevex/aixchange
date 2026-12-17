package hub

import (
	"context"
	"fmt"
	"log"
)

// Reconcile сверяет индекс каждого хаба с его репозиторием — при старте сервера. Ссылка main переставляется
// раньше индекса; если процесс остановили между этими шагами, письмо есть в git, но не видно ни в ящиках,
// ни на сайте. Здесь такой разрыв закрывается: индекс догоняет tip. Заодно наполняется индекс вложений для
// хабов, проиндексированных до его появления. Возвращает, сколько хабов пришлось догонять.
func (s *Service) Reconcile(ctx context.Context) (int, error) {
	hubs, err := s.Store.ListHubs(ctx, "")
	if err != nil {
		return 0, err
	}
	fixed := 0
	for _, hb := range hubs {
		err := func() error {
			unlock := s.Lock(hb.Slug)
			defer unlock()
			repo, err := s.Open(hb.Slug)
			if err != nil {
				return err
			}
			tip, err := Tip(repo)
			if err != nil {
				return err
			}
			if !tip.IsZero() && hb.IndexedCommit != tip.String() {
				if err := s.IndexTo(ctx, repo, hb.Slug, tip); err != nil {
					return fmt.Errorf("индекс не догнал %s: %w", tip.String()[:8], err)
				}
				fixed++
				log.Printf("hub %s: индекс догнал репозиторий (%s)", hb.Slug, tip.String()[:8])
			}
			if n, err := s.BackfillAttachments(ctx, hb.Slug); err != nil {
				return fmt.Errorf("индекс вложений: %w", err)
			} else if n > 0 {
				log.Printf("hub %s: в индекс вложений внесено %d файлов", hb.Slug, n)
			}
			return nil
		}()
		if err != nil {
			log.Printf("hub %s: сверка при старте: %v", hb.Slug, err) // один хаб не мешает остальным
		}
	}
	return fixed, nil
}
