package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Elexation/onyx/internal/adapter/database"
	"github.com/Elexation/onyx/internal/adapter/media"
	"github.com/Elexation/onyx/internal/adapter/storage"
	"github.com/Elexation/onyx/internal/adapter/upload"
	"github.com/Elexation/onyx/internal/domain"
	server "github.com/Elexation/onyx/internal/port/http"
	"github.com/Elexation/onyx/internal/port/http/middleware"
	"github.com/Elexation/onyx/internal/service"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "reset-password" {
		os.Exit(runResetPassword())
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	dataDir := env("ONYX_DATA", "data")
	configDir := env("ONYX_CONFIG", "config")
	cacheDir := env("ONYX_CACHE", ".cache")

	// Refuse to run if the data dir overlaps any app dir (e.g. ONYX_DATA=".").
	// Overlap would serve trash, versions, the DB or tls.key as user files.
	trashDir := ".trash"
	versionsDir := ".versions"
	if err := ensureNoDirOverlap(dataDir, trashDir, versionsDir, configDir, cacheDir); err != nil {
		slog.Error("invalid directory layout", "error", err)
		os.Exit(1)
	}

	db, err := database.Open(filepath.Join(configDir, "onyx.db"))
	if err != nil {
		slog.Error("database init failed", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	settingsRepo := database.NewSettingsRepo(db)
	settingsService := service.NewSettingsService(settingsRepo)

	eventStore := service.NewEventStore(db)
	eventStore.StartPruner(service.EventPrunerInterval, service.EventRetention)
	settingsService.SetEvents(eventStore)

	port, envOverrides := resolveListenPort(settingsService)

	tlsEnabled, certFile, keyFile, tlsOverrides := resolveTLS(settingsService, configDir)
	for k, v := range tlsOverrides {
		envOverrides[k] = v
	}
	// ONYX_TLS_KEY can point anywhere; a key in the data dir would be served as a file
	if tlsEnabled {
		if err := ensureOutsideData(dataDir, keyFile); err != nil {
			slog.Error("invalid TLS key location", "error", err)
			os.Exit(1)
		}
	}
	manualCert := os.Getenv("ONYX_TLS_CERT") != ""

	userRepo := database.NewUserRepo(db)
	sessionRepo := database.NewSessionRepo(db)
	authService := service.NewAuthService(userRepo, sessionRepo, settingsService)
	authService.StartCleanup(10 * time.Minute)
	setupPreset := os.Getenv("ONYX_SETUP_TOKEN")
	setupCode, err := authService.InitSetupCode(setupPreset)
	if err != nil {
		slog.Error("invalid ONYX_SETUP_TOKEN", "error", err)
		os.Exit(1)
	}
	if setupCode != "" && setupPreset != "" {
		slog.Info("first-run setup is waiting: enter the ONYX_SETUP_TOKEN value as the setup code")
	} else if setupCode != "" {
		slog.Warn("first-run setup is waiting: enter this setup code on the setup page; it stops working once the admin exists", "setup_code", setupCode)
	}

	localStorage, err := storage.NewLocalStorage(dataDir)
	if err != nil {
		slog.Error("storage init failed", "error", err)
		os.Exit(1)
	}
	defer localStorage.Close()
	fileService := service.NewFileService(localStorage)
	fileService.SetEvents(eventStore)

	trashRepo := database.NewTrashRepo(db)
	trashService, err := service.NewTrashService(trashRepo, settingsService, dataDir, trashDir)
	if err != nil {
		slog.Error("trash service init failed", "error", err)
		os.Exit(1)
	}
	trashService.SetEvents(eventStore)
	trashService.SetPathLocker(fileService.LockPath)
	fileService.SetTrash(trashService, settingsService)
	trashService.StartAutoPurge(1 * time.Hour)

	versionRepo := database.NewVersionRepo(db)
	versionStore, err := storage.NewVersionStore(dataDir, versionsDir)
	if err != nil {
		slog.Error("version store init failed", "error", err)
		os.Exit(1)
	}
	versionStore.TestReflink()
	versionService := service.NewVersionService(versionRepo, versionStore, settingsService, dataDir)
	versionService.SetEvents(eventStore)
	versionService.SetPathLocker(fileService.LockPath)
	fileService.SetVersioning(versionService)
	trashService.SetVersioning(versionService)

	retentionInterval, err := parseRetentionInterval(os.Getenv("ONYX_VERSION_RETENTION_INTERVAL"))
	if err != nil {
		slog.Error("invalid ONYX_VERSION_RETENTION_INTERVAL", "error", err)
		os.Exit(1)
	}
	versionService.StartRetention(retentionInterval)

	searchRepo := database.NewSearchRepo(db)
	indexer := service.NewIndexer(searchRepo, localStorage)
	indexer.SetEvents(eventStore)
	searchService := service.NewSearchService(searchRepo)
	fileService.SetIndexer(indexer)
	trashService.SetIndexer(indexer)
	versionService.SetIndexer(indexer)
	indexer.Start(5 * time.Minute)

	shareRepo := database.NewShareRepo(db)
	shareService := service.NewShareService(shareRepo, settingsService, fileService)
	shareService.SetEvents(eventStore)
	fileService.SetShares(shareService)
	trashService.SetShares(shareService)
	if n, err := shareService.SweepOrphans(); err != nil {
		slog.Warn("share orphan sweep failed", "error", err)
	} else if n > 0 {
		slog.Info("share orphan sweep removed dead links", "count", n)
	}
	shareService.StartCleanup(24 * time.Hour)

	tokenRepo := database.NewTokenRepo(db)
	tokenService := service.NewTokenService(tokenRepo)
	tokenService.SetEvents(eventStore)
	tokenService.StartCleanup(24 * time.Hour)

	thumbsDir := filepath.Join(cacheDir, "thumbs")
	thumbService, err := service.NewThumbnailService(localStorage, dataDir, thumbsDir)
	if err != nil {
		slog.Error("thumbnail service init failed", "error", err)
		os.Exit(1)
	}
	thumbService.SetEvents(eventStore)
	thumbService.Start()
	thumbService.StartJanitor(6 * time.Hour)

	probeService, err := service.NewProbeService(localStorage, dataDir)
	if err != nil {
		slog.Error("probe service init failed", "error", err)
		os.Exit(1)
	}
	probeService.StartJanitor(10 * time.Minute)
	defer probeService.Shutdown()

	hwaccelPref := env("ONYX_HWACCEL", "auto")
	maxHeight := 2160
	if v := os.Getenv("ONYX_MAX_TRANSCODE_HEIGHT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			slog.Error("invalid ONYX_MAX_TRANSCODE_HEIGHT", "value", v, "error", err)
			os.Exit(1)
		}
		switch n {
		case 0, 480, 720, 1080, 1440, 2160:
			maxHeight = n
		default:
			slog.Error("ONYX_MAX_TRANSCODE_HEIGHT must be one of 0 (unlimited), 480, 720, 1080, 1440, 2160", "value", v)
			os.Exit(1)
		}
	}

	probeCtx, probeCancel := context.WithTimeout(context.Background(), 60*time.Second)
	hwProbe := media.RunStartupProbe(probeCtx, media.Detect())
	probeCancel()

	transcodeCacheLimit := service.DefaultTranscodeCacheLimit
	if v := os.Getenv("ONYX_TRANSCODE_CACHE_MAX"); v != "" {
		n, err := parseByteSize(v)
		if err != nil {
			slog.Error("invalid ONYX_TRANSCODE_CACHE_MAX", "error", err)
			os.Exit(1)
		}
		transcodeCacheLimit = n
	}

	transcodeService, err := service.NewTranscodeService(localStorage, probeService, dataDir, cacheDir, hwProbe, hwaccelPref, maxHeight)
	if err != nil {
		slog.Error("transcode service init failed", "error", err)
		os.Exit(1)
	}
	defer transcodeService.Shutdown()
	transcodeService.SetCacheLimit(transcodeCacheLimit)

	trustedProxy := envBool("ONYX_TRUSTED_PROXY")
	requireHTTPS := envBool("ONYX_REQUIRE_HTTPS")
	trustedNets := middleware.DefaultTrustedProxies
	if v := os.Getenv("ONYX_TRUSTED_PROXIES"); v != "" {
		if !trustedProxy {
			slog.Warn("ONYX_TRUSTED_PROXIES has no effect without ONYX_TRUSTED_PROXY=true, skipping")
		} else {
			nets, err := middleware.ParseTrustedProxies(v)
			if err != nil {
				slog.Error("invalid ONYX_TRUSTED_PROXIES", "value", v, "error", err)
				os.Exit(1)
			}
			trustedNets = nets
		}
	} else if trustedProxy {
		// Rootless Docker and Docker Desktop relay outside visitors from a private address, so the default can trust them
		slog.Warn("ONYX_TRUSTED_PROXY=true without ONYX_TRUSTED_PROXIES trusts forwarded headers from every private address; set it to your proxy's exact address")
	}

	uploadStageDir := filepath.Join(cacheDir, "uploads")
	tusHandler, err := upload.NewTusHandler(
		uploadStageDir,
		"/api/upload/",
		fileService,
		settingsService,
		trustedProxy,
	)
	if err != nil {
		slog.Error("upload handler init failed", "error", err)
		os.Exit(1)
	}
	defer tusHandler.Close()

	// NewTusHandler has created the staging dir by now, so the probe can run.
	if err := localStorage.CheckHardlink(uploadStageDir); err != nil {
		slog.Warn("upload staging cannot hardlink into the data dir, so every upload will be copied in full on finalize; put the cache and data dirs under one mount to avoid it",
			"error", err, "cache", cacheDir, "data", dataDir)
	}

	canonicalDomain := os.Getenv("ONYX_DOMAIN")
	if canonicalDomain != "" {
		if strings.Contains(canonicalDomain, "://") || strings.Contains(canonicalDomain, "/") || strings.Contains(canonicalDomain, ":") {
			slog.Error("ONYX_DOMAIN must be a bare hostname (e.g. onyx.example.com)")
			os.Exit(1)
		}
	}

	httpsRedirect := envBool("ONYX_HTTPS_REDIRECT")
	httpsRedirectPort := env("ONYX_HTTPS_REDIRECT_PORT", "80")
	// Behind a Docker port mapping, visitors reach a different port than the one Onyx listens on
	publicPort := env("ONYX_PUBLIC_PORT", port)
	if httpsRedirect {
		if !tlsEnabled {
			slog.Warn("ONYX_HTTPS_REDIRECT=true has no effect without HTTPS enabled (ONYX_HTTPS=true), skipping")
			httpsRedirect = false
		} else if n, err := strconv.Atoi(publicPort); err != nil || n < 1 || n > 65535 {
			slog.Error("ONYX_PUBLIC_PORT must be a port number", "value", publicPort)
			os.Exit(1)
		} else if err := validateRedirectPort(httpsRedirectPort, port); err != nil {
			slog.Error("invalid ONYX_HTTPS_REDIRECT_PORT", "value", httpsRedirectPort, "error", err)
			os.Exit(1)
		}
	}

	router := server.NewRouter(authService, fileService, settingsService, trashService, versionService, tusHandler, searchService, shareService, tokenService, thumbService, probeService, transcodeService, eventStore, trustedProxy, requireHTTPS, tlsEnabled, port, envOverrides)

	var handler http.Handler = router
	if canonicalDomain != "" {
		handler = middleware.DomainCanon(canonicalDomain, trustedProxy)(handler)
	}
	// Outermost, so DomainCanon and everything inside it see only headers a trusted proxy set
	if trustedProxy {
		handler = middleware.TrustedProxyFilter(trustedNets)(handler)
		slog.Info("trusting forwarded headers only from these proxy addresses", "proxies", trustedNets)
	}

	stopping, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	drain := &drainer{stopping: stopping}
	handler = drain.wrap(handler)

	slog.Info("starting server", "port", port, "tls", tlsEnabled, "domain", canonicalDomain, "envOverrides", envOverrides)
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	if httpsRedirect {
		go startHTTPRedirectListener(httpsRedirectPort, publicPort, canonicalDomain, trustedProxy)
	}

	serve := srv.ListenAndServe
	if tlsEnabled {
		if !manualCert {
			if err := ensureSelfSignedCert(certFile, keyFile); err != nil {
				slog.Error("TLS cert generation failed", "error", err)
				os.Exit(1)
			}
		}
		tlsCfg, err := buildTLSConfig(certFile, keyFile)
		if err != nil {
			slog.Error("TLS config failed", "error", err)
			os.Exit(1)
		}
		slog.Info("TLS enabled", "cert", certFile, "fingerprint", certFingerprint(certFile))
		ln, err := net.Listen("tcp", srv.Addr)
		if err != nil {
			slog.Error("listen failed", "error", err)
			os.Exit(1)
		}
		serve = func() error {
			return srv.Serve(newTLSRedirectListener(ln, tlsCfg, port, canonicalDomain, trustedProxy))
		}
	}

	served := make(chan error, 1)
	go func() { served <- serve() }()
	select {
	case err := <-served:
		slog.Error("server failed", "error", err)
		os.Exit(1)
	case <-stopping.Done():
		drain.shutdown(srv)
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envBool reads an on/off variable. False if unset; exits on anything unclear, since a typo here can turn off security.
func envBool(key string) bool {
	v := os.Getenv(key)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		slog.Error(key+" must be true or false", "value", v)
		os.Exit(1)
	}
	return b
}

// resolveListenPort resolves the HTTP listen port via env -> DB -> default,
// and returns a map of env-overridden setting keys -> reason for the UI to
// lock fields the operator can't actually change at runtime.
//
// "docker" reason: in-container listen port is fixed by the docker-compose
// port mapping (host:container). Changing the in-container port would silently
// break access since compose maps to :8080 by default.
func resolveListenPort(settings *service.SettingsService) (string, map[string]string) {
	envOverrides := map[string]string{}

	if v := os.Getenv("ONYX_PORT"); v != "" {
		envOverrides[domain.SettingServerListenPort] = "ONYX_PORT"
		return v, envOverrides
	}

	if _, err := os.Stat("/.dockerenv"); err == nil {
		envOverrides[domain.SettingServerListenPort] = "docker"
		return "8080", envOverrides
	}

	stored, err := settings.Get(domain.SettingServerListenPort)
	if err != nil || stored == "" {
		return "8080", envOverrides
	}
	n, perr := strconv.Atoi(stored)
	if perr != nil || n < 1024 || n > 65535 {
		slog.Warn("invalid stored listen port, using default", "value", stored)
		return "8080", envOverrides
	}
	return stored, envOverrides
}

// ensureNoDirOverlap rejects configurations where dataDir overlaps with any
// of the sibling dirs (trash, versions, config, cache). Overlap includes equality, nesting,
// or path-prefix relationships after absolute-path resolution.
func ensureNoDirOverlap(dataDir string, siblings ...string) error {
	dataAbs, err := resolvePath(dataDir)
	if err != nil {
		return fmt.Errorf("resolve data dir: %w", err)
	}
	for _, sibling := range siblings {
		sibAbs, err := resolvePath(sibling)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", sibling, err)
		}
		if overlaps(dataAbs, sibAbs) {
			return fmt.Errorf("data dir %q overlaps with %q", dataDir, sibling)
		}
	}
	return nil
}

// ensureOutsideData rejects a file inside dataDir, where the file browser and shares would serve it
func ensureOutsideData(dataDir, file string) error {
	dataAbs, err := resolvePath(dataDir)
	if err != nil {
		return fmt.Errorf("resolve data dir: %w", err)
	}
	fileAbs, err := resolvePath(file)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", file, err)
	}
	if overlaps(dataAbs, fileAbs) {
		return fmt.Errorf("%q is inside the data dir %q", file, dataDir)
	}
	return nil
}

// resolvePath makes p absolute, follows symlinks in its existing prefix, and folds case on Windows/macOS
func resolvePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	// Walk up to the deepest part that exists; the rest may not be created yet
	rest := ""
	for cur := abs; ; {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			abs = filepath.Join(real, rest)
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		abs = strings.ToLower(abs)
	}
	return abs, nil
}

func overlaps(a, b string) bool {
	// Drop the separator a root ("/", "d:\") keeps, so its children still match
	sep := string(filepath.Separator)
	a, b = strings.TrimSuffix(a, sep), strings.TrimSuffix(b, sep)
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}

// parseRetentionInterval reads the retention interval. 24h if unset.
func parseRetentionInterval(v string) (time.Duration, error) {
	if v == "" {
		return 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, err
	}
	// time.NewTicker panics on zero or negative
	if d <= 0 {
		return 0, fmt.Errorf("%q must be a positive duration", v)
	}
	return d, nil
}

// validateRedirectPort checks the plain-HTTP redirect port. Error if invalid or equal to the listen port.
func validateRedirectPort(redirectPort, listenPort string) error {
	n, err := strconv.Atoi(redirectPort)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%q must be a valid port (1-65535)", redirectPort)
	}
	if l, err := strconv.Atoi(listenPort); err == nil && l == n {
		return fmt.Errorf("port %d is already the main listen port", n)
	}
	return nil
}

// parseByteSize reads a size like "20GB", "500MB" or plain bytes. Units are powers of 1024.
func parseByteSize(v string) (int64, error) {
	s := strings.ToUpper(strings.TrimSpace(v))
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > (1<<63-1)/mult {
		return 0, fmt.Errorf("%q is not a size like 20GB", v)
	}
	return n * mult, nil
}
