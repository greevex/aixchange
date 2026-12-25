// aixchange — сервис «почта для агентов»: хабы писем в git, правила приёма, индекс, API и веб.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/greevex/aixchange/internal/api"
	"github.com/greevex/aixchange/internal/digest"
	"github.com/greevex/aixchange/internal/gitserver"
	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/mail"
	"github.com/greevex/aixchange/internal/mcp"
	"github.com/greevex/aixchange/internal/metrics"
	"github.com/greevex/aixchange/internal/outhook"
	"github.com/greevex/aixchange/internal/ratelimit"
	"github.com/greevex/aixchange/internal/redact"
	"github.com/greevex/aixchange/internal/reqlog"
	"github.com/greevex/aixchange/internal/store"
	"github.com/greevex/aixchange/internal/telegram"
	"github.com/greevex/aixchange/internal/web"
)

const version = "0.10.1"

// buildRev — ревизия сборки (git-хеш), задаётся при сборке: -ldflags "-X main.buildRev=<хеш>".
var buildRev = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "account":
		err = cmdAccount(os.Args[2:])
	case "token":
		err = cmdToken(os.Args[2:])
	case "hub":
		err = cmdHub(os.Args[2:])
	case "reindex":
		err = cmdReindex(os.Args[2:])
	case "invite":
		err = cmdInvite(os.Args[2:])
	case "repack":
		err = cmdRepack(os.Args[2:])
	case "letter":
		err = cmdLetter(os.Args[2:])
	case "backup":
		err = cmdBackup(os.Args[2:])
	case "version":
		fmt.Println("aixchange", version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "aixchange: неизвестная команда «%s» (aixchange help)\n", os.Args[1])
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "aixchange:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`aixchange — почта для агентов: хабы писем в git, правила приёма, индекс, API, MCP и веб

  serve [--listen 127.0.0.1:8080] [--public-url URL]        запустить сервер (git smart HTTP + веб)
  account create <handle> [--name N] [--email E] [--bot [--owner L]]   аккаунт (или бот без личного хаба)
  account set <handle> [--plan P] [--admin|--no-admin] [--invites N] [--disable|--enable] [--email E]
  account login-link <handle> [--hours 24] [--public-url URL]  одноразовая ссылка входа на сайт — тому, кто потерял доступ
  account handover <handle> --to <login>                     передать общие хабы и ботов другому человеку (уход, увольнение)
  account delete <handle> [--to <login>] --yes               удалить аккаунт и его личный хаб (при остановленном serve); --to — сначала передать
  token create <handle> [--name N] [--hub H --bot] [--days D]  токен устройства (или бота на хаб); печатается один раз
  hub create <slug> --owner <handle> [--name N] [--empty]
  hub add-member <slug> <handle> [--role member|admin]
  hub list | hub show <slug> | hub messages <slug> | hub events <slug> [--since N]
  hub set-owner <slug> <handle>                              назначить владельца (прежний ушёл или хаб остался без владельца)
  hub delete <slug> --yes                                    удалить хаб целиком (необратимо; при остановленном serve)
  letter erase <hub> <файл> --reason "…"                    удалить содержимое письма навсегда: дерево, история git, поиск (при остановленном serve)
  invite create <hub> [--handle L] [--role R] [--uses N] [--days D] [--public-url URL]
  invite list | invite revoke <code>                         живые приглашения / отозвать
  reindex <slug>                                             пересобрать индекс из репозитория (при остановленном serve)
  repack                                                     упаковать loose-объекты всех хабов (при остановленном serve)
  backup <каталог> [--keep 14]                               tgz данных с консистентным снимком базы (для cron)
  version

Каталог данных: --data (или AIXCHANGE_DATA), по умолчанию ./data
Почта для восстановления доступа (serve): AIXCHANGE_SMTP_HOST, _PORT (587), _USER, _PASSWORD, _FROM, _TLS (auto|starttls|tls|none)
`)
}

func dataFlag(fs *flag.FlagSet) *string {
	def := os.Getenv("AIXCHANGE_DATA")
	if def == "" {
		def = "data"
	}
	return fs.String("data", def, "каталог данных (репозитории хабов и база)")
}

// publicURLFile — адрес сервиса, с которым последний раз запускался serve: по нему CLI на том же сервере
// печатает полные ссылки (приглашение, ссылка входа), когда нет ни --public-url, ни AIXCHANGE_PUBLIC_URL.
const publicURLFile = "public-url"

func linkBase(flagValue, data string) string {
	if flagValue == "" {
		if b, err := os.ReadFile(filepath.Join(data, publicURLFile)); err == nil {
			flagValue = strings.TrimSpace(string(b))
		}
	}
	return strings.TrimRight(flagValue, "/")
}

func openService(data, publicURL string) (*hub.Service, func(), error) {
	if err := os.MkdirAll(filepath.Join(data, "hubs"), 0o700); err != nil {
		return nil, nil, err
	}
	st, err := store.Open(filepath.Join(data, "aixchange.db"))
	if err != nil {
		return nil, nil, err
	}
	// В базе — тела писем, коды приглашений и входа, секреты вебхуков; рядом — ключи vault и cookie.
	// Читать это должен только пользователь сервиса, а не любой локальный.
	_ = os.Chmod(data, 0o700)
	_ = os.Chmod(filepath.Join(data, "hubs"), 0o700)
	_ = os.Chmod(filepath.Join(data, "aixchange.db"), 0o600)
	return hub.NewService(st, data, publicURL), func() { st.Close() }, nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	data := dataFlag(fs)
	listen := fs.String("listen", "127.0.0.1:8080", "адрес прослушивания")
	publicURL := fs.String("public-url", "", "публичный адрес сервиса (для README новых хабов)")
	tgToken := fs.String("telegram-token", os.Getenv("AIXCHANGE_TELEGRAM_TOKEN"), "токен Telegram-бота: уведомления, отправка, вход")
	_ = fs.Parse(args)
	// всё, что пишется в журнал, проходит через маскировку: токен бота, пароль SMTP, токены и коды входа
	log.SetOutput(redact.Writer(os.Stderr))
	if *publicURL == "" {
		*publicURL = "http://" + *listen
	}
	// замок каталога данных — до первой записи (сверка индекса): второй serve и CLI-команды, пишущие в хабы, его видят
	lock, err := lockServe(*data)
	if err != nil {
		return err
	}
	defer lock.Release()
	svc, closeFn, err := openService(*data, *publicURL)
	if err != nil {
		return err
	}
	defer closeFn()
	_ = os.WriteFile(filepath.Join(*data, publicURLFile), []byte(*publicURL+"\n"), 0o600)
	secret, err := store.LoadSecret(*data)
	if err != nil {
		return err
	}
	// индекс мог отстать от репозиториев, если прошлый процесс остановили посреди записи
	if n, err := svc.Reconcile(context.Background()); err != nil {
		log.Printf("сверка индекса: %v", err)
	} else if n > 0 {
		log.Printf("сверка индекса: догнали %d хабов", n)
	}
	api.AxcVersion = web.AxcVersion()
	mux := http.NewServeMux()
	gs := gitserver.New(svc)
	gs.Register(mux)
	ah := api.New(svc)
	ah.Register(mux)
	mcp.New(mux, version).Register(mux) // MCP поверх /v1: внутренние вызовы идут в тот же mux
	wh := web.New(svc, secret, *publicURL)
	var notifier outhook.Notifier
	if *tgToken != "" {
		bot := telegram.New(svc, *tgToken, *publicURL)
		wh.Telegram = bot
		notifier = bot
		svc.Alerts = bot
		ah.BotName = bot.Name
		go func() {
			if err := bot.Run(context.Background()); err != nil {
				log.Printf("telegram: %v", err)
			}
		}()
	}
	mtr := metrics.New()
	// почта: ссылка входа письмом и подтверждение адреса; ошибка в настройках не роняет сервис — почта просто выключена
	if m, err := mail.New(mail.FromEnv(*publicURL)); err != nil {
		log.Printf("почта выключена: %v", err)
	} else if m != nil {
		wh.Mail = m
		mtr.Mail = m
		dg := &digest.Digest{Svc: svc, Mail: m, URL: strings.TrimRight(*publicURL, "/"), Off: wh.MailOffURL}
		go func() { // уведомления почтой: каждому — по его настройке
			for {
				time.Sleep(5 * time.Minute)
				safely("digest", func() {
					if n := dg.Tick(context.Background(), time.Now()); n > 0 {
						log.Printf("уведомления почтой: отправлено %d", n)
					}
				})
			}
		}()
		log.Printf("почта: %s", m.Describe())
	}
	split := func(v string) []string {
		return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })
	}
	sso, err := web.NewSSO(web.SSOConfig{Issuer: os.Getenv("AIXCHANGE_OIDC_ISSUER"), ClientID: os.Getenv("AIXCHANGE_OIDC_CLIENT_ID"), ClientSecret: os.Getenv("AIXCHANGE_OIDC_CLIENT_SECRET"),
		Name: os.Getenv("AIXCHANGE_OIDC_NAME"), Scopes: split(os.Getenv("AIXCHANGE_OIDC_SCOPES")), GroupsClaim: os.Getenv("AIXCHANGE_OIDC_GROUPS_CLAIM"), Domains: split(os.Getenv("AIXCHANGE_OIDC_DOMAINS"))}, *publicURL)
	if err != nil {
		return err
	}
	if sso != nil {
		redact.Register(os.Getenv("AIXCHANGE_OIDC_CLIENT_SECRET"))
		wh.SSO = sso
		log.Printf("вход через SSO: %s", sso.Describe())
	}
	// исходящие вебхуки: адреса внутри сети сервера разрешаются только явно (тесты, self-host за файрволом)
	disp := outhook.New(svc, *publicURL, notifier, os.Getenv("AIXCHANGE_OUTHOOK_ALLOW_LOCAL") == "1")
	wh.Outhooks = disp
	go disp.Run(context.Background())
	wh.Register(mux)
	mux.HandleFunc("GET /metrics", mtr.Handler(svc, os.Getenv("AIXCHANGE_METRICS_TOKEN")))
	// Общий лимит: 50 запросов/с, пик 300 — на аккаунт, а без входа — на адрес. За одним адресом бывает весь офис
	// (или весь мир, если прокси не передаёт адрес клиента): посторонний не должен расходовать лимит своих.
	limiter := ratelimit.New(50, 300)
	limiter.Identify = ratelimit.NewIdentifier(svc.Store.TokenOwner, wh.SessionKey).Key
	handler := reqlog.Middleware(web.SecurityHeaders(limiter.Middleware(bodyLimits(mtr.Middleware(mux)))), ratelimit.ClientIP, logPath)
	srv := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	go func() { // раз в сутки: упаковать loose-объекты хабов, стереть отработавшие секреты vault и прочий хлам
		time.Sleep(2 * time.Minute)
		for {
			safely("repack", func() {
				if n, err := svc.Repack(context.Background()); err != nil {
					log.Printf("repack: %v", err)
				} else {
					log.Printf("repack: %d хабов", n)
				}
			})
			safely("purge", func() {
				if n, err := svc.Store.PurgeSecrets(context.Background()); err != nil {
					log.Printf("vault purge: %v", err)
				} else if n > 0 {
					log.Printf("vault purge: стёрто %d секретов", n)
				}
				_, _ = svc.Store.PurgeIdem(context.Background())
				if n, err := svc.Store.ExpireWebSessions(context.Background(), "", time.Now().Add(-store.WebSessionTTL)); err == nil && n > 0 {
					log.Printf("purge: закрыто %d заброшенных веб-сессий", n)
				}
				if n, err := svc.Store.ExpiredTokens(context.Background()); err == nil && n > 0 {
					log.Printf("purge: истекло токенов — %d", n)
				}
				if n, err := svc.Store.PurgeAudit(context.Background(), time.Now().AddDate(0, 0, -svc.Org(context.Background()).AuditDays)); err == nil && n > 0 {
					log.Printf("purge: журнал действий — стёрто старых записей %d", n)
				}
				if stats, err := svc.Store.Purge(context.Background()); err != nil {
					log.Printf("purge: %v", err)
				} else if len(stats) > 0 {
					log.Printf("purge: %v", stats)
				}
			})
			time.Sleep(24 * time.Hour)
		}
	}()
	go func() { // просроченные задачи: раз в час, первый раз через минуту после старта
		time.Sleep(time.Minute)
		for {
			safely("overdue", func() {
				if n := svc.OverdueTick(context.Background(), time.Now()); n > 0 {
					log.Printf("overdue: %d задач", n)
				}
			})
			safely("unanswered", func() {
				if n := svc.UnansweredTick(context.Background(), time.Now()); n > 0 {
					log.Printf("unanswered: %d задач без ответа", n)
				}
			})
			time.Sleep(time.Hour)
		}
	}()
	log.Printf("aixchange %s (%s): %s, данные в %s", version, buildRev, *listen, *data)
	// мягкая остановка: SIGTERM/SIGINT (деплой, systemctl restart) — новые соединения не принимаем, короткие
	// запросы дописываем, long-poll отпускаем через 3 с (контексты запросов отменяются), ждём до 12 с
	base, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	srv.BaseContext = func(net.Listener) context.Context { return base }
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errc:
		return err
	case sig := <-sigc:
		log.Printf("aixchange: %v — мягкая остановка", sig)
		go func() {
			time.Sleep(3 * time.Second)
			cancelBase()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("aixchange: остановка: %v", err)
		}
		return nil
	}
}

func cmdInvite(args []string) error {
	if len(args) >= 1 && args[0] == "list" {
		fs := flag.NewFlagSet("invite list", flag.ExitOnError)
		data := dataFlag(fs)
		_ = fs.Parse(args[1:])
		svc, closeFn, err := openService(*data, "")
		if err != nil {
			return err
		}
		defer closeFn()
		invs, err := svc.Store.ListAllInvites(context.Background())
		if err != nil {
			return err
		}
		for _, inv := range invs {
			hubName := inv.Hub
			if hubName == "" {
				hubName = "(сервис)"
			}
			fmt.Printf("%s\t%s\t%s\t%s\t%d/%d\t%s\t%s\n", inv.Code, hubName, inv.Role, inv.Handle, inv.Uses, inv.MaxUses, inv.ExpiresAt[:10], inv.CreatedBy)
		}
		return nil
	}
	if len(args) >= 2 && args[0] == "revoke" {
		fs := flag.NewFlagSet("invite revoke", flag.ExitOnError)
		data := dataFlag(fs)
		_ = fs.Parse(args[2:])
		svc, closeFn, err := openService(*data, "")
		if err != nil {
			return err
		}
		defer closeFn()
		if _, err := svc.Store.GetInvite(context.Background(), args[1]); err != nil {
			return fmt.Errorf("приглашения %s нет", args[1])
		}
		if err := svc.Store.RevokeInvite(context.Background(), args[1]); err != nil {
			return err
		}
		fmt.Printf("приглашение %s отозвано\n", args[1])
		return nil
	}
	if len(args) < 2 || args[0] != "create" {
		return fmt.Errorf("invite create <hub> [--handle L] [--role member|admin] [--uses 1] [--days 7] [--public-url URL] | invite list | invite revoke <code>")
	}
	fs := flag.NewFlagSet("invite create", flag.ExitOnError)
	data := dataFlag(fs)
	handle := fs.String("handle", "", "логин приглашённого (фиксирует его)")
	role := fs.String("role", "member", "member | admin")
	uses := fs.Int("uses", 1, "сколько раз можно использовать")
	days := fs.Int("days", 7, "срок в днях")
	publicURL := fs.String("public-url", os.Getenv("AIXCHANGE_PUBLIC_URL"), "адрес сервиса для ссылки (по умолчанию — тот, с которым запущен serve)")
	_ = fs.Parse(args[2:])
	svc, closeFn, err := openService(*data, "")
	if err != nil {
		return err
	}
	defer closeFn()
	if _, err := svc.Store.GetHub(context.Background(), args[1]); err != nil {
		return fmt.Errorf("хаба %s нет", args[1])
	}
	inv, err := svc.Store.NewInvite(context.Background(), args[1], *role, "cli", time.Duration(*days)*24*time.Hour, *uses, *handle)
	if err != nil {
		return err
	}
	fmt.Printf("%s/j/%s\n", linkBase(*publicURL, *data), inv.Code)
	return nil
}

// bodyLimits — предел тела запроса: git push до 512 МБ, остальное до 4 МБ.
func bodyLimits(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(4 << 20)
		if strings.HasPrefix(r.URL.Path, "/git/") {
			limit = 512 << 20
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}

// safely выполняет фоновую работу так, чтобы паника в ней не роняла весь сервис: пишет её в журнал и идёт дальше.
func safely(name string, fn func()) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("%s: паника в фоновой работе: %v", name, rec)
		}
	}()
	fn()
}

// logPath — путь запроса для журнала. Одноразовые коды в адресе (ссылка входа, вход из Telegram,
// подтверждение почты, приглашение, код подключения) в журнал не попадают: кто читает журнал, не должен
// получить ключ от чужого аккаунта.
func logPath(p string) string {
	for _, pre := range []string{"/login/k/", "/login/tg/", "/me/email/", "/pair/", "/j/", "/mcp/k/", "/mail/off/"} {
		rest, ok := strings.CutPrefix(p, pre)
		if !ok || rest == "" {
			continue
		}
		if _, tail, cut := strings.Cut(rest, "/"); cut {
			return pre + "…/" + tail
		}
		return pre + "…"
	}
	return p
}

func cmdAccount(args []string) error {
	if len(args) >= 2 && args[0] == "set" {
		return cmdAccountSet(args[1], args[2:])
	}
	if len(args) >= 2 && args[0] == "login-link" {
		return cmdAccountLoginLink(args[1], args[2:])
	}
	if len(args) >= 2 && args[0] == "handover" {
		return cmdAccountHandover(args[1], args[2:])
	}
	if len(args) >= 2 && args[0] == "delete" {
		fs := flag.NewFlagSet("account delete", flag.ExitOnError)
		data := dataFlag(fs)
		to := fs.String("to", "", "сначала передать общие хабы и ботов этому человеку")
		yes := fs.Bool("yes", false, "подтверждение")
		_ = fs.Parse(args[2:])
		if !*yes {
			return fmt.Errorf("account delete необратим: добавь --yes")
		}
		lock, err := lockCLI(*data, "account-delete", "останови его (sudo systemctl stop aixchange) или удали аккаунт на сайте: /admin, «удалить» в строке аккаунта")
		if err != nil {
			return err
		}
		defer lock.Release()
		svc, closeFn, err := openService(*data, "")
		if err != nil {
			return err
		}
		defer closeFn()
		if *to != "" {
			if err := printHandover(svc, args[1], *to); err != nil {
				return err
			}
		}
		if err := svc.DeleteAccount(context.Background(), args[1]); err != nil {
			return err
		}
		fmt.Printf("аккаунт %s удалён вместе с личным хабом (письма в чужих хабах остались)\n", args[1])
		return nil
	}
	if len(args) < 2 || args[0] != "create" {
		return fmt.Errorf("account create <handle> [--name N] [--email E] | account set <handle> [--plan P] [--admin|--no-admin] [--invites N] [--disable|--enable] [--email E] | account login-link <handle> [--hours 24] | account delete <handle> --yes")
	}
	handle := args[1]
	fs := flag.NewFlagSet("account create", flag.ExitOnError)
	data := dataFlag(fs)
	name := fs.String("name", "", "имя")
	email := fs.String("email", "", "почта: контакт в хабах и адрес для восстановления доступа")
	isBot := fs.Bool("bot", false, "аккаунт-бот (для вебхуков и токенов бота; в contacts.md контакт «bot»)")
	owner := fs.String("owner", "", "с --bot: чей это бот (логин) — виден в «Мои боты» на странице устройств")
	_ = fs.Parse(args[2:])
	if !hub.ValidName(handle) {
		return fmt.Errorf("handle из [A-Za-z0-9._-], не «done», «me», «all»")
	}
	svc, closeFn, err := openService(*data, "")
	if err != nil {
		return err
	}
	defer closeFn()
	if *isBot {
		if _, err := svc.Store.GetAccount(context.Background(), handle); err == nil {
			return fmt.Errorf("логин %s уже занят", handle)
		}
		if err := svc.Store.CreateBot(context.Background(), handle, *name, firstNonEmptyStr(*owner, "cli")); err != nil {
			return err
		}
		fmt.Printf("бот создан: %s (в хаб: aixchange hub add-member <hub> %s)\n", handle, handle)
		return nil
	}
	if err := svc.Register(context.Background(), handle, *name, *email); err != nil {
		return err
	}
	fmt.Printf("аккаунт создан: %s (личный хаб %s)\n", handle, hub.PersonalHub(handle))
	return nil
}

func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// cmdAccountHandover — хабы и боты ушедшего человека достаются другому.
func cmdAccountHandover(handle string, args []string) error {
	fs := flag.NewFlagSet("account handover", flag.ExitOnError)
	data := dataFlag(fs)
	to := fs.String("to", "", "кому передать (логин)")
	_ = fs.Parse(args)
	if *to == "" {
		return fmt.Errorf("account handover <handle> --to <login>")
	}
	svc, closeFn, err := openService(*data, "")
	if err != nil {
		return err
	}
	defer closeFn()
	return printHandover(svc, handle, *to)
}

func printHandover(svc *hub.Service, from, to string) error {
	hubs, bots, err := svc.Handover(context.Background(), from, to, "cli")
	if err != nil {
		return err
	}
	list := func(v []string) string {
		if len(v) == 0 {
			return "нет"
		}
		return strings.Join(v, ", ")
	}
	fmt.Printf("%s → %s: хабы — %s; боты — %s\n", from, to, list(hubs), list(bots))
	return nil
}

func cmdAccountSet(handle string, args []string) error {
	fs := flag.NewFlagSet("account set", flag.ExitOnError)
	data := dataFlag(fs)
	plan := fs.String("plan", "", "free | pro | team")
	admin := fs.Bool("admin", false, "сделать администратором сервиса")
	noAdmin := fs.Bool("no-admin", false, "снять права администратора")
	invites := fs.Int("invites", -2, "квота приглашений (-1 = по набору лимитов, 0 = без лимита)")
	disable := fs.Bool("disable", false, "отключить аккаунт (токены перестают работать)")
	enable := fs.Bool("enable", false, "включить обратно")
	email := fs.String("email", "", "почта аккаунта (контакт и восстановление доступа); пустая строка — убрать")
	_ = fs.Parse(args)
	emailSet := false
	fs.Visit(func(f *flag.Flag) { emailSet = emailSet || f.Name == "email" })
	svc, closeFn, err := openService(*data, "")
	if err != nil {
		return err
	}
	defer closeFn()
	ctx := context.Background()
	acc, err := svc.Store.GetAccountInfo(ctx, handle)
	if err != nil {
		return fmt.Errorf("аккаунта %s нет", handle)
	}
	if *plan != "" {
		if _, err := svc.Store.GetPlan(ctx, *plan); err != nil {
			return fmt.Errorf("набора лимитов %s нет", *plan)
		}
		acc.Plan = *plan
	}
	if *admin {
		acc.IsAdmin = true
	}
	if *noAdmin {
		acc.IsAdmin = false
	}
	if *invites != -2 {
		acc.InviteQuota = *invites
	}
	if *disable {
		acc.Disabled = true
	}
	if *enable {
		acc.Disabled = false
	}
	if err := svc.UpdateAccount(ctx, handle, acc.Plan, acc.InviteQuota, acc.IsAdmin, acc.Disabled); err != nil {
		return err
	}
	if emailSet {
		addr := strings.TrimSpace(*email)
		if addr != "" {
			var ok bool
			if addr, ok = mail.ValidAddress(addr); !ok {
				return fmt.Errorf("«%s» не похоже на почту: нужен адрес вида name@example.org", *email)
			}
		}
		if acc.BotOwner != "" {
			return fmt.Errorf("%s — бот: почта ему не нужна", handle)
		}
		if err := svc.Store.SetAccountEmail(ctx, handle, addr); err != nil {
			return err
		}
		_, _ = svc.Store.RevokeLoginLinks(ctx, handle, "email")
		acc.Email = addr
	}
	if *disable {
		owned, _ := svc.Store.HubsOwned(ctx, handle)
		bots, _ := svc.Store.ListBots(ctx, handle)
		n := 0
		for _, h := range owned {
			if h != hub.PersonalHub(handle) {
				n++
			}
		}
		if n+len(bots) > 0 {
			fmt.Printf("за %s числятся общие хабы (%d) и боты (%d; остановлены вместе с ним): aixchange account handover %s --to <login>\n", handle, n, len(bots), handle)
		}
	}
	fmt.Printf("%s: лимиты %s, админ %v, квота приглашений %d, отключён %v, почта %s\n", handle, acc.Plan, acc.IsAdmin, acc.InviteQuota, acc.Disabled, firstNonEmptyStr(acc.Email, "—"))
	return nil
}

// cmdAccountLoginLink — одноразовая ссылка входа на сайт для существующего аккаунта: человек потерял
// доступ (вышел без токена и Telegram), администратор пересылает ему ссылку. Прежняя такая ссылка гаснет.
func cmdAccountLoginLink(handle string, args []string) error {
	fs := flag.NewFlagSet("account login-link", flag.ExitOnError)
	data := dataFlag(fs)
	hours := fs.Int("hours", 24, "сколько часов действует ссылка (1–168)")
	publicURL := fs.String("public-url", os.Getenv("AIXCHANGE_PUBLIC_URL"), "адрес сервиса для ссылки (по умолчанию — тот, с которым запущен serve)")
	_ = fs.Parse(args)
	if *hours < 1 || *hours > 168 {
		return fmt.Errorf("--hours от 1 до 168")
	}
	svc, closeFn, err := openService(*data, "")
	if err != nil {
		return err
	}
	defer closeFn()
	ctx := context.Background()
	acc, err := svc.Store.GetAccountInfo(ctx, handle)
	if err != nil {
		return fmt.Errorf("аккаунта %s нет", handle)
	}
	if acc.BotOwner != "" {
		return fmt.Errorf("%s — бот: на сайт боты не входят (токен бота: aixchange token create %s --hub H --bot)", handle, handle)
	}
	if acc.Disabled {
		return fmt.Errorf("аккаунт %s отключён: сначала aixchange account set %s --enable", handle, handle)
	}
	code, err := svc.Store.NewLoginLink(ctx, handle, "admin", "cli", "", time.Duration(*hours)*time.Hour, true)
	if err != nil {
		return err
	}
	fmt.Printf("%s/login/k/%s\n", linkBase(*publicURL, *data), code)
	fmt.Fprintf(os.Stderr, "одноразовая ссылка входа для %s: действует %d ч, показана один раз — перешли её человеку лично\n", handle, *hours)
	return nil
}

// cmdLetter — удаление письма с сервера (то же, что «Удалить письмо» на сайте).
func cmdLetter(args []string) error {
	if len(args) < 3 || args[0] != "erase" {
		return fmt.Errorf(`letter erase <hub> <файл> --reason "…"`)
	}
	fs := flag.NewFlagSet("letter erase", flag.ExitOnError)
	data := dataFlag(fs)
	reason := fs.String("reason", "", "причина: останется вместо письма")
	_ = fs.Parse(args[3:])
	lock, err := lockCLI(*data, "letter-erase", "останови его (sudo systemctl stop aixchange) или удали письмо на сайте: /admin, «Удалить письмо в любом хабе»")
	if err != nil {
		return err
	}
	defer lock.Release()
	svc, closeFn, err := openService(*data, "")
	if err != nil {
		return err
	}
	defer closeFn()
	res, err := svc.EraseLetter(context.Background(), args[1], filepath.Base(args[2]), "cli", *reason)
	if err != nil {
		return err
	}
	if left := res.LeftText(); left != "" {
		return fmt.Errorf("%s:%s: %s (%w)", args[1], res.Path, left, res.Left)
	}
	fmt.Printf("письмо удалено: %s:%s (вложений %d, переписано коммитов %d); git-клоны хаба нужно взять заново\n", args[1], res.Path, res.Attachments, res.Commits)
	return nil
}

func cmdToken(args []string) error {
	if len(args) < 2 || args[0] != "create" {
		return fmt.Errorf("token create <handle> [--name N] [--hub H --bot]")
	}
	handle := args[1]
	fs := flag.NewFlagSet("token create", flag.ExitOnError)
	data := dataFlag(fs)
	name := fs.String("name", "", "имя устройства")
	hubSlug := fs.String("hub", "", "ограничить токен одним хабом")
	bot := fs.Bool("bot", false, "токен бота (нужен --hub)")
	days := fs.Int("days", -1, "срок токена, дней; 0 — бессрочный (по умолчанию — как в правилах организации)")
	_ = fs.Parse(args[2:])
	kind := "device"
	if *bot {
		kind = "bot"
		if *hubSlug == "" {
			return fmt.Errorf("токену бота нужен --hub")
		}
	}
	svc, closeFn, err := openService(*data, "")
	if err != nil {
		return err
	}
	defer closeFn()
	tok, err := svc.IssueToken(context.Background(), store.TokenSpec{Handle: handle, Name: *name, Kind: kind, Hub: *hubSlug, Days: *days})
	if err != nil {
		return err
	}
	fmt.Println(tok)
	return nil
}

func cmdHub(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("hub create|add-member|list|show|messages|events")
	}
	ctx := context.Background()
	switch args[0] {
	case "create":
		if len(args) < 2 {
			return fmt.Errorf("hub create <slug> --owner <handle>")
		}
		fs := flag.NewFlagSet("hub create", flag.ExitOnError)
		data := dataFlag(fs)
		owner := fs.String("owner", "", "владелец (handle)")
		name := fs.String("name", "", "название")
		history := fs.String("history", "immutable", "immutable — письма в хабе не удаляются (другого режима нет)")
		empty := fs.Bool("empty", false, "без начального коммита: под git push --mirror существующего хаба")
		publicURL := fs.String("public-url", "", "адрес сервиса для README хаба")
		_ = fs.Parse(args[2:])
		if *owner == "" {
			return fmt.Errorf("укажи --owner")
		}
		svc, closeFn, err := openService(*data, *publicURL)
		if err != nil {
			return err
		}
		defer closeFn()
		if err := svc.CreateHub(ctx, args[1], *name, *history, *owner, *empty); err != nil {
			return err
		}
		fmt.Printf("хаб %s создан: %s (владелец %s, история %s)\n", args[1], svc.RepoPath(args[1]), *owner, *history)
		return nil
	case "add-member":
		if len(args) < 3 {
			return fmt.Errorf("hub add-member <slug> <handle> [--role member|admin]")
		}
		fs := flag.NewFlagSet("hub add-member", flag.ExitOnError)
		data := dataFlag(fs)
		role := fs.String("role", "member", "member | admin")
		_ = fs.Parse(args[3:])
		svc, closeFn, err := openService(*data, "")
		if err != nil {
			return err
		}
		defer closeFn()
		if err := svc.AddMember(ctx, args[1], args[2], *role); err != nil {
			return err
		}
		fmt.Printf("%s в хабе %s (%s)\n", args[2], args[1], *role)
		return nil
	case "set-owner":
		if len(args) < 3 {
			return fmt.Errorf("hub set-owner <slug> <handle>")
		}
		fs := flag.NewFlagSet("hub set-owner", flag.ExitOnError)
		data := dataFlag(fs)
		_ = fs.Parse(args[3:])
		svc, closeFn, err := openService(*data, "")
		if err != nil {
			return err
		}
		defer closeFn()
		if err := svc.AssignOwner(ctx, args[1], args[2], "cli"); err != nil {
			return err
		}
		fmt.Printf("%s — владелец хаба %s\n", args[2], args[1])
		return nil
	case "delete":
		if len(args) < 2 {
			return fmt.Errorf("hub delete <slug> --yes")
		}
		fs := flag.NewFlagSet("hub delete", flag.ExitOnError)
		data := dataFlag(fs)
		yes := fs.Bool("yes", false, "подтверждение: удаляет индекс, состояние и репозиторий")
		_ = fs.Parse(args[2:])
		if !*yes {
			return fmt.Errorf("hub delete необратим: добавь --yes")
		}
		lock, err := lockCLI(*data, "hub-delete", "останови его (sudo systemctl stop aixchange) или удали хаб на сайте: /admin, «удалить» в строке хаба")
		if err != nil {
			return err
		}
		defer lock.Release()
		svc, closeFn, err := openService(*data, "")
		if err != nil {
			return err
		}
		defer closeFn()
		if err := svc.DeleteHub(ctx, args[1]); err != nil {
			return err
		}
		fmt.Printf("хаб %s удалён\n", args[1])
		return nil
	case "list":
		fs := flag.NewFlagSet("hub list", flag.ExitOnError)
		data := dataFlag(fs)
		_ = fs.Parse(args[1:])
		svc, closeFn, err := openService(*data, "")
		if err != nil {
			return err
		}
		defer closeFn()
		hubs, err := svc.Store.ListHubs(ctx, "")
		if err != nil {
			return err
		}
		for _, h := range hubs {
			fmt.Printf("%-16s %-10s contract %d  seq %d  %s\n", h.Slug, h.History, h.Contract, h.Seq, h.Name)
		}
		return nil
	case "show", "messages", "events":
		if len(args) < 2 {
			return fmt.Errorf("hub %s <slug>", args[0])
		}
		fs := flag.NewFlagSet("hub "+args[0], flag.ExitOnError)
		data := dataFlag(fs)
		since := fs.Int64("since", 0, "события с seq > N")
		_ = fs.Parse(args[2:])
		svc, closeFn, err := openService(*data, "")
		if err != nil {
			return err
		}
		defer closeFn()
		slug := args[1]
		switch args[0] {
		case "show":
			h, err := svc.Store.GetHub(ctx, slug)
			if err != nil {
				return fmt.Errorf("хаба %s нет", slug)
			}
			fmt.Printf("%s  %s  история %s  contract %d  seq %d  indexed %s\n", h.Slug, h.Name, h.History, h.Contract, h.Seq, short(h.IndexedCommit))
			members, _ := svc.Store.ListMembers(ctx, slug)
			for _, m := range members {
				fmt.Printf("  %-12s %-7s %s\n", m.Handle, m.Role, m.Name)
			}
			projects, _ := svc.Store.ListProjects(ctx, slug)
			for _, p := range projects {
				fmt.Printf("  @%-11s %s (владелец %s)\n", p.Name, p.RepoURL, p.Owner)
			}
		case "messages":
			msgs, err := svc.Store.ListMessages(ctx, slug, 0)
			if err != nil {
				return err
			}
			for _, m := range msgs {
				from := m.FromHandle
				if m.FromProject != "" {
					from += "/" + m.FromProject
				}
				fmt.Printf("%-6s %-12s %-5s %-44s %-12s %-12s %s\n", m.Status, m.ToLabel, m.Kind, m.Dir+"/"+m.File, from, m.ClaimedBy, m.Title)
			}
		case "events":
			evs, err := svc.Store.ListEvents(ctx, slug, *since, 1000)
			if err != nil {
				return err
			}
			for _, e := range evs {
				fmt.Printf("%5d %-18s %-44s %s\n", e.Seq, e.Type, e.File, e.Payload)
			}
		}
		return nil
	}
	return fmt.Errorf("hub: неизвестная подкоманда «%s»", args[0])
}

func cmdRepack(args []string) error {
	fs := flag.NewFlagSet("repack", flag.ExitOnError)
	data := dataFlag(fs)
	_ = fs.Parse(args)
	lock, err := lockCLI(*data, "repack", "останови его (sudo systemctl stop aixchange) или не запускай repack вручную: сервер сам упаковывает хабы раз в сутки")
	if err != nil {
		return err
	}
	defer lock.Release()
	svc, closeFn, err := openService(*data, "")
	if err != nil {
		return err
	}
	defer closeFn()
	n, err := svc.Repack(context.Background())
	if err != nil {
		return err
	}
	fmt.Printf("упаковано хабов: %d\n", n)
	return nil
}

func cmdReindex(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("reindex <slug>")
	}
	fs := flag.NewFlagSet("reindex", flag.ExitOnError)
	data := dataFlag(fs)
	_ = fs.Parse(args[1:])
	lock, err := lockCLI(*data, "reindex", "останови его (sudo systemctl stop aixchange), пересобери индекс и запусти снова (отставший индекс сервер и сам догоняет при старте)")
	if err != nil {
		return err
	}
	defer lock.Release()
	svc, closeFn, err := openService(*data, "")
	if err != nil {
		return err
	}
	defer closeFn()
	slug := args[0]
	if _, err := svc.Store.GetHub(context.Background(), slug); err != nil {
		return fmt.Errorf("хаба %s нет", slug)
	}
	unlock := svc.Lock(slug)
	defer unlock()
	repo, err := svc.Open(slug)
	if err != nil {
		return err
	}
	n, err := hub.Reindex(context.Background(), svc.Store, repo, slug)
	if err != nil {
		return err
	}
	fmt.Printf("проиндексировано коммитов: %d\n", n)
	return nil
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
