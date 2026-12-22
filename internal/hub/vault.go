package hub

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"

	"github.com/greevex/aixchange/internal/store"
)

// Vault v1 — секреты отдельным каналом: значение шифруется на сервере (AES-256-GCM, ключ в
// <data>/vault.key), живёт до TTL, читается адресатом; одноразовый исчезает после первого чтения.
// Сквозное шифрование на ключи устройств (age) — следующая версия, формат API тот же.

// ErrVault — отказ vault с HTTP-статусом.
type ErrVault struct {
	Status int
	Msg    string
}

func (e *ErrVault) Error() string { return e.Msg }

func vaultErr(status int, format string, a ...any) error {
	return &ErrVault{Status: status, Msg: fmt.Sprintf(format, a...)}
}

// SecretRequest — что кладём в vault.
type SecretRequest struct {
	To, Label, Project string
	Value              []byte
	TTL                time.Duration
	Once               bool
}

const (
	maxSecretBytes = 64 << 10
	defaultTTL     = 7 * 24 * time.Hour
)

// ParseTTL — «7d», «12h», «30m», «90s»; пусто — по умолчанию 7 дней.
func ParseTTL(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return defaultTTL, nil
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("ttl: число дней, например 7d")
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("ttl: 7d, 12h или 30m")
	}
	return d, nil
}

// Отпечаток ключа vault лежит в базе (vault_meta): потерянный или подменённый vault.key не превращается молча
// в новый ключ, после которого все секреты в базе — мусор.
const vaultKeyMeta = "key_fingerprint"

var (
	errVaultKeyMismatch = &ErrVault{Status: 503, Msg: "ключ vault не совпадает с тем, которым зашифрованы секреты: восстанови data/vault.key из бэкапа"}
	errVaultKeyLost     = &ErrVault{Status: 503, Msg: "ключа vault нет (data/vault.key), а секреты в базе зашифрованы им: восстанови data/vault.key из бэкапа"}
)

// keyFingerprint — отпечаток ключа: по нему ключ узнаётся, но не восстанавливается.
func keyFingerprint(key []byte) string {
	h := sha256.Sum256(append([]byte("aixchange vault key\x00"), key...))
	return hex.EncodeToString(h[:16])
}

// vaultKey читает ключ (лениво, один раз на процесс). Ключ не тот или пропал, а секреты им зашифрованы, —
// ошибка vault (503): секреты не читаются и не пишутся, остальной сервис работает; после восстановления файла
// следующий вызов ключ подхватит. Новый ключ создаётся, только если в базе нет ни отпечатка, ни живых секретов.
func (s *Service) vaultKey() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vault != nil {
		return s.vault, nil
	}
	key, err := s.loadVaultKey(context.Background(), filepath.Join(s.DataDir, "vault.key"))
	if err != nil {
		var ve *ErrVault
		if errors.As(err, &ve) {
			log.Printf("vault: %s (%s)", ve.Msg, s.DataDir)
		}
		return nil, err
	}
	s.vault = key
	return key, nil
}

func (s *Service) loadVaultKey(ctx context.Context, path string) ([]byte, error) {
	want, err := s.Store.VaultMeta(ctx, vaultKeyMeta)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		key, err := hex.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("%s: ожидается 32 байта hex", path)
		}
		fp := keyFingerprint(key)
		if want != "" {
			if want != fp {
				return nil, errVaultKeyMismatch
			}
			return key, nil
		}
		// стенд до отпечатков: ключ проверяется на живом секрете (если он есть) и запоминается
		sample, err := s.Store.LiveCiphertext(ctx)
		if err != nil {
			return nil, err
		}
		if sample != nil {
			if _, err := openWith(key, sample); err != nil {
				return nil, errVaultKeyMismatch
			}
		}
		return key, s.rememberKey(ctx, fp)
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if want != "" {
		return nil, errVaultKeyLost
	}
	if sample, err := s.Store.LiveCiphertext(ctx); err != nil {
		return nil, err
	} else if sample != nil {
		return nil, errVaultKeyLost
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	// сначала файл, потом отпечаток: сбой между ними оставит ключ без отпечатка (его запомнит следующее чтение),
	// а не отпечаток без ключа (vault был бы заблокирован навсегда)
	if err := writeVaultKey(path, key); err != nil {
		return nil, err
	}
	return key, s.rememberKey(ctx, keyFingerprint(key))
}

func (s *Service) rememberKey(ctx context.Context, fp string) error {
	got, err := s.Store.InitVaultMeta(ctx, vaultKeyMeta, fp)
	if err != nil {
		return err
	}
	if got != fp {
		return errVaultKeyMismatch
	}
	return nil
}

// writeVaultKey пишет ключ атомарно: временный файл 0600 рядом (os.CreateTemp), fsync, rename, fsync каталога —
// после сбоя питания на диске либо ключа нет, либо он целый.
func writeVaultKey(path string, key []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".vault.key-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // после rename файла под этим именем уже нет
	if _, err := f.WriteString(hex.EncodeToString(key) + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func (s *Service) seal(plain []byte) ([]byte, error) {
	key, err := s.vaultKey()
	if err != nil {
		return nil, err
	}
	return sealWith(key, plain)
}

func sealWith(key, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return append(nonce, gcm.Seal(nil, nonce, plain, nil)...), nil
}

func (s *Service) unseal(blob []byte) ([]byte, error) {
	key, err := s.vaultKey()
	if err != nil {
		return nil, err
	}
	return openWith(key, blob)
}

func openWith(key, blob []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(blob) < gcm.NonceSize() {
		return nil, fmt.Errorf("шифртекст повреждён")
	}
	return gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], nil)
}

// PutSecret шифрует значение и сохраняет его для адресата с учётом лимитов отправителя.
func (s *Service) PutSecret(ctx context.Context, slug string, repo *git.Repository, id Identity, req SecretRequest) (*store.Secret, error) {
	if len(req.Value) == 0 {
		return nil, vaultErr(400, "пустое значение секрета")
	}
	if len(req.Value) > maxSecretBytes {
		return nil, vaultErr(413, "секрет больше %d КБ", maxSecretBytes>>10)
	}
	if len(req.Label) > 100 {
		return nil, vaultErr(400, "метка длиннее 100 символов")
	}
	tree, _, err := TipTree(repo)
	if err != nil {
		return nil, err
	}
	addr, err := ParseAddr(req.To, id.Handle, ResolverFromContacts(ContactsOf(tree)), func(p string) bool { return HasProject(tree, p) })
	if err != nil {
		return nil, vaultErr(422, "%s", err.Error())
	}
	plan, err := s.PlanOf(ctx, id.Handle)
	if err != nil {
		return nil, err
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = defaultTTL
	}
	if plan.SecretDays > 0 && ttl > time.Duration(plan.SecretDays)*24*time.Hour {
		return nil, quota("лимит «%s»: срок секрета до %d дней", plan.Title, plan.SecretDays)
	}
	if plan.Secrets > 0 {
		n, err := s.Store.CountActiveSecrets(ctx, id.Handle)
		if err != nil {
			return nil, err
		}
		if n >= plan.Secrets {
			return nil, quota("лимит «%s»: %d активных секретов", plan.Title, plan.Secrets)
		}
	}
	sealed, err := s.seal(req.Value)
	if err != nil {
		return nil, err
	}
	sec := &store.Secret{
		Hub: slug, ToLabel: addr.Label(), ToKind: int(addr.Kind), ToProject: addr.Project, ToUser: addr.User,
		Label: strings.TrimSpace(req.Label), FromHandle: id.Handle, FromProject: req.Project, Ciphertext: sealed, Once: req.Once,
		ExpiresAt: time.Now().UTC().Add(ttl).Format(time.RFC3339),
	}
	if err := s.Store.PutSecret(ctx, sec); err != nil {
		return nil, err
	}
	sec.Ciphertext = nil
	s.Record(ctx, "secret.put", sec.ToLabel, slug, sec.ID+" «"+sec.Label+"»")
	return sec, nil
}

// CanReadSecret — адресат ли участник: человек — по логину; проект — по слоту, который был у участника уже тогда,
// когда секрет положили (слот любой участник заводит себе сам — поздний слот секрета не открывает); all — любой участник.
func (s *Service) CanReadSecret(ctx context.Context, id Identity, sec *store.Secret) bool {
	switch DirKind(sec.ToKind) {
	case DirAll:
		return true
	case DirPerson, DirAgent:
		return sec.ToUser == id.Handle
	case DirProject:
		ok, err := s.Store.HadSlot(ctx, sec.Hub, sec.ToProject, id.Handle, sec.CreatedAt)
		return err == nil && ok
	}
	return false
}

// secretGone — статус секрета, который уже не читается: отозван, истёк, одноразовый прочитан; nil — живой.
func secretGone(sec *store.Secret) error {
	switch {
	case sec.Revoked:
		return vaultErr(410, "секрет %s отозван", sec.ID)
	case sec.Expired():
		return vaultErr(410, "срок секрета %s истёк", sec.ID)
	case sec.Once && sec.Reads > 0:
		return vaultErr(410, "секрет %s уже прочитан (одноразовый)", sec.ID)
	}
	return nil
}

// ReadSecret отдаёт значение адресату и записывает чтение; одноразовый после этого недоступен. Кто не адресат,
// не автор и не админ хаба, получает «секрета нет» (404), как на несуществующий id: чужому не сообщается даже
// статус (отозван, истёк, прочитан). Автор и админ видят статус, но значение читает только адресат.
func (s *Service) ReadSecret(ctx context.Context, id Identity, device string, sec *store.Secret) ([]byte, error) {
	addressee := s.CanReadSecret(ctx, id, sec)
	if !addressee && sec.FromHandle != id.Handle && !id.Admin() {
		return nil, vaultErr(404, "секрета %s нет", sec.ID)
	}
	if err := secretGone(sec); err != nil {
		return nil, err
	}
	if !addressee {
		return nil, vaultErr(403, "секрет %s адресован %s", sec.ID, sec.ToLabel)
	}
	// Расшифровка — в память сервиса до того, как чтение засчитано: сбой ключа (503) или битый шифртекст не сжигает
	// одноразовый секрет. Наружу значение уходит только после атомарного ClaimSecretRead: проверки выше сделаны
	// по снимку записи, и параллельное второе чтение одноразового получает 410.
	value, err := s.unseal(sec.Ciphertext)
	if err != nil {
		return nil, err
	}
	ok, err := s.Store.ClaimSecretRead(ctx, sec.ID, id.Handle, device)
	if err != nil {
		return nil, err
	}
	if !ok {
		if cur, err := s.Store.GetSecret(ctx, sec.ID); err == nil {
			if gone := secretGone(cur); gone != nil {
				return nil, gone
			}
		}
		return nil, vaultErr(410, "секрет %s уже недоступен", sec.ID)
	}
	s.Record(ctx, "secret.read", sec.ToLabel, sec.Hub, sec.ID+" «"+sec.Label+"», от "+sec.FromHandle)
	return value, nil
}

// RevokeSecret отзывает секрет.
func (s *Service) RevokeSecret(ctx context.Context, sec *store.Secret) error {
	if err := s.Store.RevokeSecret(ctx, sec.ID); err != nil {
		return err
	}
	s.Record(ctx, "secret.revoke", sec.ToLabel, sec.Hub, sec.ID+" «"+sec.Label+"»")
	return nil
}
