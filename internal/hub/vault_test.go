package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"

	"github.com/greevex/aixchange/internal/store"
)

type vaultEnv struct {
	ctx  context.Context
	st   *store.Store
	svc  *Service
	dir  string
	repo *git.Repository
}

func newVaultEnv(t *testing.T) *vaultEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := NewService(st, dir, "https://x.test")
	for _, e := range []error{svc.Register(ctx, "alice", "Alice", "a@x"), svc.Register(ctx, "bob", "Bob", "b@x"), svc.Register(ctx, "carol", "Carol", "c@x"),
		svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false), svc.AddMember(ctx, "work", "bob", "member"), svc.AddMember(ctx, "work", "carol", "member")} {
		if e != nil {
			t.Fatal(e)
		}
	}
	repo, err := svc.Open("work")
	if err != nil {
		t.Fatal(err)
	}
	return &vaultEnv{ctx: ctx, st: st, svc: svc, dir: dir, repo: repo}
}

// read — чтение секрета так, как его делают API и сайт: свежая запись из базы, потом ReadSecret.
func (e *vaultEnv) read(svc *Service, id Identity, secID string) ([]byte, error) {
	sec, err := e.st.GetSecret(e.ctx, secID)
	if err != nil {
		return nil, err
	}
	return svc.ReadSecret(e.ctx, id, "d_test", sec)
}

func vaultStatus(err error) int {
	var ve *ErrVault
	if errors.As(err, &ve) {
		return ve.Status
	}
	return 0
}

func randomKeyHex(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return []byte(hex.EncodeToString(k) + "\n")
}

var (
	vAlice = Identity{Handle: "alice", Kind: "device", Role: "owner"}
	vBob   = Identity{Handle: "bob", Kind: "device", Role: "member"}
	vCarol = Identity{Handle: "carol", Kind: "device", Role: "member"}
)

// Ключ vault: создаётся атомарно (0600, без временных файлов), отпечаток в базе; чужой ключ в файле — 503 и
// файл не перезаписан; файла нет — новый не создаётся; файл вернули из бэкапа — читается без перезапуска.
func TestVaultKeyGuard(t *testing.T) {
	e := newVaultEnv(t)
	sec, err := e.svc.PutSecret(e.ctx, "work", e.repo, vAlice, SecretRequest{To: "bob", Value: []byte("v1")})
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(e.dir, "vault.key")
	orig, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(keyPath); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("права vault.key: %v", fi.Mode().Perm())
	}
	if left, _ := filepath.Glob(filepath.Join(e.dir, ".vault.key-*")); len(left) != 0 {
		t.Fatalf("остались временные файлы: %v", left)
	}
	if fp, _ := e.st.VaultMeta(e.ctx, vaultKeyMeta); fp == "" || fp != keyFingerprint(mustKey(t, orig)) {
		t.Fatalf("отпечаток ключа в базе: %q", fp)
	}
	if v, err := e.read(NewService(e.st, e.dir, ""), vBob, sec.ID); err != nil || string(v) != "v1" {
		t.Fatalf("после перезапуска: %q %v", v, err)
	}

	// в файле чужой ключ: секреты не читаются и не пишутся, файл никто не перезаписывает
	other := randomKeyHex(t)
	if err := os.WriteFile(keyPath, other, 0o600); err != nil {
		t.Fatal(err)
	}
	s3 := NewService(e.st, e.dir, "")
	if _, err := e.read(s3, vBob, sec.ID); vaultStatus(err) != 503 || !strings.Contains(err.Error(), "не совпадает") || !strings.Contains(err.Error(), "из бэкапа") {
		t.Fatalf("чужой ключ: %v", err)
	}
	if _, err := s3.PutSecret(e.ctx, "work", e.repo, vAlice, SecretRequest{To: "bob", Value: []byte("v2")}); vaultStatus(err) != 503 {
		t.Fatalf("запись с чужим ключом: %v", err)
	}
	if b, _ := os.ReadFile(keyPath); string(b) != string(other) {
		t.Fatal("файл ключа перезаписан")
	}

	// файла нет: новый ключ не создаётся
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	s4 := NewService(e.st, e.dir, "")
	if _, err := e.read(s4, vBob, sec.ID); vaultStatus(err) != 503 || !strings.Contains(err.Error(), "ключа vault нет") {
		t.Fatalf("без файла: %v", err)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("без файла создан новый ключ: %v", err)
	}

	// вернули из бэкапа — тот же процесс подхватывает ключ
	if err := os.WriteFile(keyPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := e.read(s4, vBob, sec.ID); err != nil || string(v) != "v1" {
		t.Fatalf("после восстановления: %q %v", v, err)
	}

	// живых секретов нет, но отпечаток записан: пропавший файл всё равно не заменяется новым ключом
	if err := e.st.RevokeSecret(e.ctx, sec.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if _, err := NewService(e.st, e.dir, "").PutSecret(e.ctx, "work", e.repo, vAlice, SecretRequest{To: "bob", Value: []byte("v3")}); vaultStatus(err) != 503 {
		t.Fatalf("отпечаток без файла: %v", err)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatal("при записанном отпечатке создан новый ключ")
	}
}

// Стенд до отпечатков: ключ проверяется на живом секрете и только тогда запоминается.
func TestVaultKeyOldStand(t *testing.T) {
	e := newVaultEnv(t)
	keyHex := randomKeyHex(t)
	blob, err := sealWith(mustKey(t, keyHex), []byte("old"))
	if err != nil {
		t.Fatal(err)
	}
	sec := &store.Secret{Hub: "work", ToLabel: "bob", ToKind: int(DirPerson), ToUser: "bob", FromHandle: "alice", Ciphertext: blob,
		ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}
	if err := e.st.PutSecret(e.ctx, sec); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(e.dir, "vault.key")

	// ни файла, ни отпечатка, но живой секрет есть — новый ключ его бы похоронил
	if _, err := e.read(e.svc, vBob, sec.ID); vaultStatus(err) != 503 {
		t.Fatalf("без файла при живом секрете: %v", err)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatal("создан новый ключ при живых секретах")
	}
	// в файле чужой ключ — не запоминаем его
	if err := os.WriteFile(keyPath, randomKeyHex(t), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.read(NewService(e.st, e.dir, ""), vBob, sec.ID); vaultStatus(err) != 503 || !strings.Contains(err.Error(), "не совпадает") {
		t.Fatalf("чужой ключ на старом стенде: %v", err)
	}
	if fp, _ := e.st.VaultMeta(e.ctx, vaultKeyMeta); fp != "" {
		t.Fatalf("чужой ключ запомнен: %q", fp)
	}
	// настоящий ключ — читается и запоминается
	if err := os.WriteFile(keyPath, keyHex, 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := e.read(NewService(e.st, e.dir, ""), vBob, sec.ID); err != nil || string(v) != "old" {
		t.Fatalf("настоящий ключ: %q %v", v, err)
	}
	if fp, _ := e.st.VaultMeta(e.ctx, vaultKeyMeta); fp != keyFingerprint(mustKey(t, keyHex)) {
		t.Fatalf("отпечаток не записан: %q", fp)
	}
}

// Секрет на @проект читают те, у кого слот был на момент создания секрета; заведший слот позже получает 404,
// как на несуществующий секрет, — и про статус тоже. Автор видит статус, но значение не читает.
func TestVaultProjectSecretLateSlot(t *testing.T) {
	e := newVaultEnv(t)
	addProject := func(id Identity) {
		t.Helper()
		unlock := e.svc.Lock("work")
		defer unlock()
		if _, err := e.svc.AddProject(e.ctx, "work", e.repo, id, "api", "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	addProject(vAlice)
	addProject(vBob)
	sec, err := e.svc.PutSecret(e.ctx, "work", e.repo, vAlice, SecretRequest{To: "@api", Value: []byte("db-pass")})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // created_at — с точностью до секунды
	addProject(vCarol)
	if !e.st.HasSlot(e.ctx, "work", "api", "carol") {
		t.Fatal("слот carol не заведён")
	}

	if v, err := e.read(e.svc, vBob, sec.ID); err != nil || string(v) != "db-pass" {
		t.Fatalf("слот до секрета: %q %v", v, err)
	}
	full, _ := e.st.GetSecret(e.ctx, sec.ID)
	if e.svc.CanReadSecret(e.ctx, vCarol, full) {
		t.Fatal("поздний слот видит секрет в списке")
	}
	if _, err := e.read(e.svc, vCarol, sec.ID); vaultStatus(err) != 404 || !strings.Contains(err.Error(), "нет") {
		t.Fatalf("поздний слот: %v", err)
	}

	// одноразовый человеку: автор видит статус, чужой — 404 и до, и после чтения
	once, err := e.svc.PutSecret(e.ctx, "work", e.repo, vAlice, SecretRequest{To: "bob", Value: []byte("x"), Once: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.read(e.svc, vAlice, once.ID); vaultStatus(err) != 403 || !strings.Contains(err.Error(), "адресован bob") {
		t.Fatalf("автор до чтения: %v", err)
	}
	if _, err := e.read(e.svc, vCarol, once.ID); vaultStatus(err) != 404 {
		t.Fatalf("чужой до чтения: %v", err)
	}
	if _, err := e.read(e.svc, vBob, once.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.read(e.svc, vAlice, once.ID); vaultStatus(err) != 410 {
		t.Fatalf("автор после чтения: %v", err)
	}
	if _, err := e.read(e.svc, vCarol, once.ID); vaultStatus(err) != 404 {
		t.Fatalf("чужой после чтения узнал статус: %v", err)
	}
	if err := e.st.RevokeSecret(e.ctx, sec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.read(e.svc, vCarol, sec.ID); vaultStatus(err) != 404 {
		t.Fatalf("чужой узнал об отзыве: %v", err)
	}
	if _, err := e.read(e.svc, vBob, sec.ID); vaultStatus(err) != 410 || !strings.Contains(err.Error(), "отозван") {
		t.Fatalf("адресат после отзыва: %v", err)
	}
}

// Гонка одноразового: все запросы прочитали запись до первого чтения (reads = 0), значение получает ровно один,
// остальные — 410; шифртекст стёрт, в журнале одно чтение. Постоянный читается повторно и шифртекст сохраняет.
func TestVaultOnceParallelReads(t *testing.T) {
	e := newVaultEnv(t)
	sec, err := e.svc.PutSecret(e.ctx, "work", e.repo, vAlice, SecretRequest{To: "bob", Value: []byte("one-time"), Once: true})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := e.st.GetSecret(e.ctx, sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	var got atomic.Int32
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cp := *snap
			v, err := e.svc.ReadSecret(e.ctx, vBob, "d_test", &cp)
			switch {
			case err == nil && string(v) == "one-time":
				got.Add(1)
			case vaultStatus(err) == 410 && strings.Contains(err.Error(), "уже прочитан"):
			default:
				errs <- fmt.Errorf("%q %v", v, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got.Load() != 1 {
		t.Fatalf("значение получили %d раз, ждали ровно 1", got.Load())
	}
	cur, _ := e.st.GetSecret(e.ctx, sec.ID)
	if cur.Reads != 1 || len(cur.Ciphertext) != 0 {
		t.Fatalf("после чтения: reads=%d, шифртекст %d байт", cur.Reads, len(cur.Ciphertext))
	}
	if reads, _ := e.st.SecretReads(e.ctx, sec.ID); len(reads) != 1 || reads[0].Handle != "bob" {
		t.Fatalf("журнал чтений: %+v", reads)
	}

	keep, err := e.svc.PutSecret(e.ctx, "work", e.repo, vAlice, SecretRequest{To: "bob", Value: []byte("many")})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if v, err := e.read(e.svc, vBob, keep.ID); err != nil || string(v) != "many" {
			t.Fatalf("постоянный, чтение %d: %q %v", i+1, v, err)
		}
	}
	if cur, _ := e.st.GetSecret(e.ctx, keep.ID); cur.Reads != 2 || len(cur.Ciphertext) == 0 {
		t.Fatalf("постоянный после двух чтений: reads=%d, шифртекст %d байт", cur.Reads, len(cur.Ciphertext))
	}
}

func mustKey(t *testing.T, hexKey []byte) []byte {
	t.Helper()
	k, err := hex.DecodeString(strings.TrimSpace(string(hexKey)))
	if err != nil || len(k) != 32 {
		t.Fatalf("ключ: %v", err)
	}
	return k
}
