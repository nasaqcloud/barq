// barq-engine: محرك الكاش. يستمع على Unix socket لواجهة edge (SPEC §6.1)،
// وعلى منفذ محلي لواجهة الإدارة والـ purge (§6.2).
// التخزين: redisfs (Redis + قرص) افتراضيًا، أو memory للتطوير.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"barq/engine/internal/api"
	"barq/engine/internal/revalidate"
	"barq/engine/internal/rules"
	"barq/engine/internal/serve"
	"barq/engine/internal/store"
)

func main() {
	// المستوى يُضبط من logging.level بعد قراءة الإعدادات؛ حتى ذلك info
	level := new(slog.LevelVar)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	if err := run(logger, level); err != nil {
		logger.Error("engine stopped", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, level *slog.LevelVar) error {
	configPath := flag.String("config", envOr("BARQ_CONFIG", "/etc/barq/barq.yaml"), "مسار barq.yaml")
	socket := flag.String("socket", os.Getenv("BARQ_SOCKET"), "مسار Unix socket لواجهة edge (يتجاوز engine.socket)")
	mode := flag.String("socket-mode", envOr("BARQ_SOCKET_MODE", "0660"), "صلاحيات ملف الـ socket (ثماني)")
	adminListen := flag.String("admin-listen", os.Getenv("BARQ_ADMIN_LISTEN"), "عنوان واجهة الإدارة (يتجاوز engine.admin_listen)")
	serveListen := flag.String("serve-listen", os.Getenv("BARQ_SERVE_LISTEN"), "عنوان مستمع الزائر (يتجاوز engine.serve_listen؛ فارغ = لا يُفتح)")
	serveOrigin := flag.String("serve-origin", os.Getenv("BARQ_SERVE_ORIGIN"), "عنوان المصدر لمسار serve (يتجاوز engine.serve_origin)")
	serveSecret := flag.String("serve-origin-secret", os.Getenv("BARQ_SERVE_ORIGIN_SECRET"), "السرّ المشترك مع Apache لترجمة BARQ_EDGE/BARQ_INTERNAL (يتجاوز engine.serve_origin_secret؛ فارغ = معطّل)")
	siteToken := flag.String("site-token", "", "يطبع توكن الإدارة المقيَّد بهذا الدومين وwww، ويخرج")
	flag.Parse()

	cfg, err := rules.Load(*configPath)
	if err != nil {
		return err
	}
	if err := level.UnmarshalText([]byte(cfg.Logging.Level)); cfg.Logging.Level != "" && err != nil {
		return fmt.Errorf("logging.level: %w", err)
	}
	if !cfg.Logging.JSON {
		logger = slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	}
	if *socket == "" {
		*socket = cfg.Engine.Socket
	}
	if *adminListen == "" {
		*adminListen = cfg.Engine.AdminListen
	}
	if *serveListen == "" {
		*serveListen = cfg.Engine.ServeListen
	}
	if *serveOrigin == "" {
		*serveOrigin = cfg.Engine.ServeOrigin
	}
	// التوكن والسرّ من البيئة يتجاوزان الملف كي لا يُكتب سرّ في ملف مُتتبَّع بـ git.
	// السرّ يدخل الإعداد نفسه (لا المتغيّر المحلي وحده) كي تراه مقارنة RestartFields في
	// PUT /rules فلا تُبلَّغ إعادة تشغيل وهمية عند كل إعادة تحميل.
	override := func(c *rules.Config) {
		if tok := os.Getenv("BARQ_ADMIN_TOKEN"); tok != "" {
			c.Engine.AdminToken = tok
		}
		if sec := os.Getenv("BARQ_SERVE_ORIGIN_SECRET"); sec != "" {
			c.Engine.ServeOriginSecret = sec
		}
	}
	override(cfg)
	if *serveSecret == "" {
		*serveSecret = cfg.Engine.ServeOriginSecret
	}
	// سرّ غير صالح لا يُتجاهَل بصمت: لولا هذا الفحص لعمل المحرك بسرّ لا يطابقه أي ملف Apache،
	// فيصمت الكشف والوسوم بلا أي أثر ظاهر (وهو بالضبط العطب الذي يصعب تشخيصه على cPanel).
	if err := rules.ValidateOriginSecret(*serveSecret); err != nil {
		return err
	}

	if *siteToken != "" {
		tok, err := api.SiteToken(cfg.Engine.AdminToken, *siteToken)
		if err != nil {
			return fmt.Errorf("site token: %w", err)
		}
		fmt.Println(tok)
		return nil
	}

	edgeLn, err := listenSocket(*socket, *mode)
	if err != nil {
		return err
	}

	st, closeStore, err := openStore(cfg.Store)
	if err != nil {
		edgeLn.Close()
		return err
	}
	defer closeStore()

	srv := api.New(cfg, st, logger)
	srv.EnableRulesFile(*configPath, override) // GET/PUT /rules وSIGHUP (المرحلة 8)
	if path := cfg.Logging.AccessLog; path != "" {
		// سجل الوصول لا يوقف المحرك إن تعذّر فتحه (مجلد غائب في بيئة تطوير): يُعطَّل بتحذير
		if f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640); err != nil {
			logger.Warn("access log disabled", "path", path, "err", err)
		} else {
			defer f.Close()
			srv.SetAccessLog(slog.New(slog.NewJSONHandler(f, nil)))
		}
	}
	if cfg.Engine.EdgeSocket != "" {
		edge := revalidate.NewEdgeFetcher(cfg.Engine.EdgeSocket, time.Duration(cfg.Engine.UpstreamTimeoutMS)*time.Millisecond)
		srv.EnableRevalidation(edge)
		srv.EnableFragments(edge) // الأجزاء الديناميكية تُطلب من نفس القناة (ADR-006)
	}
	servers := []*http.Server{newServer(srv.EdgeHandler())}
	listeners := []net.Listener{edgeLn}

	// مستمع الزائر (ADR-010): إضافي تمامًا. غياب engine.serve_listen ⇒ لا يُفتح ولا يتغيّر شيء
	// في أي تثبيت قائم؛ المستمعان الآخران كما هما.
	if *serveListen != "" {
		sh, err := serve.New(srv.EdgeHandler(), serve.Config{
			Origin:        *serveOrigin,
			Hosts:         cfg.Engine.ServeHosts,
			DisabledFile:  cfg.Engine.ServeDisabledFile,
			OriginSecret:  *serveSecret,
			PerSiteSecret: cfg.Engine.ServeOriginSecretScope == rules.SecretPerSite,
			OriginTimeout: time.Duration(cfg.Engine.UpstreamTimeoutMS) * time.Millisecond,
			MaxBody:       srv.MaxBodyBytes,
		}, logger)
		if err != nil {
			edgeLn.Close()
			return err
		}
		serveLn, err := listenServe(*serveListen, cfg.Engine.ServeSocketMode)
		if err != nil {
			edgeLn.Close()
			return err
		}
		if serveLn.Addr().Network() != "unix" {
			// المستمع يثق في X-Barq-Host لأن Nginx يكتبه، والمنفذ يفتحه أي مستخدم على السيرفر (ADR-011)
			logger.Warn("serve listener is a TCP port: any local user can reach it and write to any site's cache; use engine.serve_listen: unix:/path on servers with untrusted accounts",
				"addr", *serveListen)
		}
		if cfg.Engine.EdgeSocket == "" {
			// لا قناة edge على cPanel: المحرك يجدّد ويجلب الأجزاء من المصدر بنفسه عبر مسار serve،
			// فيعمل stale-while-revalidate وwarm_after_purge وESI بلا OpenResty.
			srv.EnableRevalidation(sh)
			srv.EnableFragments(sh)
		}
		srv.EnableServeMetrics(sh)
		// مستمع الزائر بلا WriteTimeout: رفع ملف كبير أو رد طويل من المصدر يحتاج وقتًا،
		// وحماية slowloris تبقى في ReadHeaderTimeout (SPEC §12).
		servers = append(servers, &http.Server{Handler: sh, ReadHeaderTimeout: 10 * time.Second})
		listeners = append(listeners, serveLn)
		// السرّ نفسه لا يُسجَّل أبدًا — فقط هل هو مُعدّ (لتشخيص «الوسوم لا تعمل على cPanel»).
		logger.Info("serve listener started", "addr", *serveListen, "origin", *serveOrigin,
			"hosts", len(cfg.Engine.ServeHosts), "kill_switch", cfg.Engine.ServeDisabledFile,
			"origin_secret", *serveSecret != "", "origin_secret_scope", cfg.Engine.ServeOriginSecretScope)
	}

	// واجهة الإدارة لا تعمل بتوكن افتراضي أو قصير — المحرك يعمل بدونها بدل أن يفتحها بلا حماية
	if api.AdminTokenUsable(cfg.Engine.AdminToken) {
		adminLn, err := net.Listen("tcp", *adminListen)
		if err != nil {
			edgeLn.Close()
			return fmt.Errorf("listen admin %s: %w", *adminListen, err)
		}
		servers = append(servers, newServer(srv.AdminHandler()))
		listeners = append(listeners, adminLn)
		logger.Info("admin API listening", "addr", *adminListen)
	} else {
		logger.Warn("admin API disabled: engine.admin_token is unset, CHANGE_ME, or shorter than 32 chars")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go runJanitor(ctx, st, cfg.Store, logger)
	go srv.RunRevalidation(ctx)
	go srv.RunStats(ctx) // تاريخ /stats في المخزن كل دقيقة (المرحلة 8)
	go reloadOnHUP(ctx, srv, logger)

	errCh := make(chan error, len(servers))
	for i, s := range servers {
		go func(s *http.Server, ln net.Listener) { errCh <- s.Serve(ln) }(s, listeners[i])
	}
	logger.Info("engine listening", "socket", *socket, "config", *configPath, "store", cfg.Store.Backend, "version", api.Version)

	var serveErr error
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	logger.Info("engine shutting down")
	for _, s := range servers {
		if err := s.Shutdown(shutdownCtx); err != nil && serveErr == nil {
			serveErr = err
		}
	}
	return serveErr
}

func openStore(cfg rules.StoreConfig) (store.Store, func(), error) {
	if cfg.Backend == "memory" {
		return store.NewMemory(), func() {}, nil
	}
	st, err := store.NewRedisFS(cfg.Redis, cfg.BodyDir)
	if err != nil {
		return nil, nil, err
	}
	return st, func() { st.Close() }, nil
}

func newServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second, // SPEC §12: حماية من slowloris
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
	}
}

// listenServe مستمع الزائر: unix:/path (بصلاحيات mode) أو عنوان TCP.
func listenServe(addr, mode string) (net.Listener, error) {
	if path, ok := strings.CutPrefix(addr, rules.UnixPrefix); ok {
		return listenSocket(path, mode)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen serve %s: %w", addr, err)
	}
	return ln, nil
}

func listenSocket(path, mode string) (net.Listener, error) {
	perm, err := strconv.ParseUint(mode, 8, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid socket mode %q: %w", mode, err)
	}
	// socket متبقٍ من تشغيل سابق انتهى فجأة يمنع Listen — نحذفه فقط إن كان socket فعلًا
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale socket: %w", err)
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", path, err)
	}
	if err := os.Chmod(path, os.FileMode(perm)); err != nil {
		ln.Close()
		return nil, fmt.Errorf("chmod socket: %w", err)
	}
	return ln, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// reloadOnHUP يعيد تحميل barq.yaml عند SIGHUP (SPEC §8). ملف تالف يُرفض والقواعد الجارية تبقى.
func reloadOnHUP(ctx context.Context, srv *api.Server, logger *slog.Logger) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			restart, err := srv.ReloadRules()
			if err != nil {
				logger.Error("reload rules failed; keeping current rules", "err", err)
				continue
			}
			if len(restart) > 0 {
				logger.Warn("rules reloaded; these fields need a restart", "fields", restart)
			} else {
				logger.Info("rules reloaded")
			}
		}
	}
}
