package goserver

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type Middleware func(http.Handler) http.Handler

type ServerStats struct {
	StartTime         time.Time
	ActiveConnections int64
	TotalRequests     int64
	Errors4xx         int64
	Errors5xx         int64
}

type serverStats struct {
	startTime         time.Time
	activeConnections atomic.Int64
	totalRequests     atomic.Int64
	errors4xx         atomic.Int64
	errors5xx         atomic.Int64
}

type Server struct {
	connPool         sync.Pool
	fileServer       http.Handler
	Cache            CacheStore
	ownedCache       *HybridCache
	srv              *http.Server
	router           *Router
	notFoundHandler  http.HandlerFunc
	errorHandler     http.HandlerFunc
	Logger           *log.Logger
	errorTmpl        *template.Template
	ErrorNotifier    func(statusCode int, r *http.Request, message string)
	wsHub            *WebSocketHub
	wsAuthorize      func(*http.Request) error
	I18n             *I18n
	JWT              *JWTManager
	Cron             *CronManager
	web              *WebApp
	shedderSemaphore chan struct{}
	addr             string
	wsPort           string
	ResponseMode     string
	middlewares      []Middleware
	stats            serverStats
	Config           Config
	backgroundWg     sync.WaitGroup
	cpuQuota         float64
	webMu            sync.RWMutex

	shedderOnce     sync.Once
	workMu          sync.Mutex
	stopping        bool
	cpuQuotaDefined bool
}

func NewServer(addr string) *Server {
	addr = normalizeServerAddr(addr)
	r := NewRouter()
	safeWriter := &SanitizedWriter{
		Target: os.Stdout,
	}
	logWriter := &levelWriter{
		Target:  safeWriter,
		Minimum: ParseLogLevel(GetEnv("LOG_LEVEL", "info")),
	}
	s := &Server{
		addr:        addr,
		router:      r,
		fileServer:  http.FileServer(http.FS(publicAssetsFS("./assets"))),
		middlewares: make([]Middleware, 0),
		Logger:      log.New(logWriter, "[goserver] ", log.LstdFlags),
		stats: serverStats{
			startTime: time.Now(),
		},
		connPool: sync.Pool{
			New: func() interface{} {
				return make([]byte, 4096)
			},
		},
		srv: &http.Server{
			Addr:              addr,
			MaxHeaderBytes:    GetEnvBytesInt("MaxHeaderBytes", 1<<20),
			ReadTimeout:       GetEnvDuration("READ_TIMEOUT", 15*time.Second),
			WriteTimeout:      GetEnvDuration("WRITE_TIMEOUT", 15*time.Second),
			IdleTimeout:       GetEnvDuration("IDLE_TIMEOUT", 90*time.Second),
			ReadHeaderTimeout: GetEnvDuration("READ_HEADER_TIMEOUT", 500*time.Millisecond),
		},
		ResponseMode: GetResponseMode(),
		I18n:         nil,
	}
	s.notFoundHandler = s.defaultNotFound
	s.errorHandler = s.defaultInternalError
	s.router.SetNotFoundHandler(s.notFoundHandler)
	s.srv.SetKeepAlivesEnabled(true)

	s.loadConfig()
	s.cpuQuota, s.cpuQuotaDefined = configureMaxProcs()

	s.Cron = NewCronManager(s.Logger)
	s.JWT = NewJWTManager(s.Config.JWTSecret)

	s.srv.Handler = s.router
	configureHTTPProtocols(s.srv, s.Config)

	return s
}

func configureHTTPProtocols(srv *http.Server, cfg Config) {
	srv.Protocols = new(http.Protocols)
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetHTTP2(true)
	srv.HTTP2 = &http.HTTP2Config{
		MaxConcurrentStreams: 1000,
		MaxReadFrameSize:     1 << 20,
		PingTimeout:          cfg.PingTimeout,
		WriteByteTimeout:     cfg.WriteByteTimeout,
	}
}

func normalizeServerAddr(addr string) string {
	if addr == "" {
		return addr
	}

	portStart := 0
	for portStart < len(addr) && addr[portStart] == ':' {
		portStart++
	}
	if portStart == len(addr) {
		return addr
	}

	for i := portStart; i < len(addr); i++ {
		if addr[i] < '0' || addr[i] > '9' {
			return addr
		}
	}

	return ":" + addr[portStart:]
}

func (s *Server) SetLogger(l *log.Logger) {
	s.Logger = l
}

func (s *Server) SetWebSocketHub(hub *WebSocketHub) {
	s.wsHub = hub
}

func (s *Server) SetWebSocketAuthorizer(authorize func(*http.Request) error) {
	s.wsAuthorize = authorize
}

func (s *Server) SetNotFoundHandler(h http.HandlerFunc) {
	s.notFoundHandler = h
	s.router.SetNotFoundHandler(h)
}

func (s *Server) SetErrorHandler(h http.HandlerFunc) {
	s.errorHandler = h
}

func (s *Server) Use(m Middleware) {
	s.middlewares = append(s.middlewares, m)
}

func (g *RouteGroup) Use(m Middleware) {
	g.middlewares = append(g.middlewares, m)
}

func (s *Server) GetStats() ServerStats {
	return ServerStats{
		ActiveConnections: s.stats.activeConnections.Load(),
		TotalRequests:     s.stats.totalRequests.Load(),
		Errors4xx:         s.stats.errors4xx.Load(),
		Errors5xx:         s.stats.errors5xx.Load(),
		StartTime:         s.stats.startTime,
	}
}

func (s *Server) Start() error {
	if err := s.loadTemplates(); err != nil {
		return err
	}

	s.Logger.Println("goserver is licensed under PolyForm Noncommercial 1.0.0. Copyright (c) 2026 Aliaksandr Ivanou. With ❤️ from @aleksivanou (aleksivanov.me)")

	cpuInfo := ""
	if s.cpuQuotaDefined {
		cpuInfo = ", CPU quota: " + strconv.FormatFloat(s.cpuQuota, 'f', -1, 64)
	}
	s.Logger.Printf("%s server (ver: %s, %d CPU cores%s) starting on %s with config: %s",
		AppEnv, AppVersion, runtime.GOMAXPROCS(0), cpuInfo, s.addr, s.startupConfig())

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(stop)

	var currentHTTP *http.Server

	httpSrv, _, err := s.bootServer(s.Config)
	if err != nil {
		return err
	}
	currentHTTP = httpSrv

	for {
		sig := <-stop
		switch sig {

		case os.Interrupt, syscall.SIGTERM:
			s.Logger.Println("shutting down server gracefully...")

			ctx, cancel := context.WithTimeout(context.Background(), s.Config.ShutdownTimeout)
			defer cancel()
			shutdownErr := s.shutdown(ctx, currentHTTP, applyShutdownHooks)

			stats := s.GetStats()
			uptime := time.Since(stats.StartTime)
			s.Logger.Printf("[stats] server uptime: %v, Total requests: %d, 4xx errors: %d, 5xx errors: %d",
				uptime, stats.TotalRequests, stats.Errors4xx, stats.Errors5xx)

			s.Logger.Println("server stopped")
			return shutdownErr

		case syscall.SIGHUP:
			s.Logger.Println("received SIGHUP — reloading server...")

			newHTTP, _, errHttp := s.bootServer(s.Config)
			if errHttp != nil {
				s.Logger.Printf("reload failed (start error): %v", errHttp)
				continue
			}

			oldHTTP := currentHTTP
			currentHTTP = newHTTP

			go guardPanic(s.Logger, "old server shutdown", func() {
				ctx, cancel := context.WithTimeout(context.Background(), s.Config.ShutdownTimeout)
				defer cancel()

				s.Logger.Println("shutting down old server...")
				if err := oldHTTP.Shutdown(ctx); err != nil {
					s.Logger.Printf("old server shutdown error: %v", err)
				}
				s.Logger.Println("old server stopped gracefully")
			})

			s.Logger.Println("reload completed successfully")
		}
	}
}

func (s *Server) startupConfig() string {
	sections := make([]string, 0, 2)
	if config := s.Config.String(); config != "" {
		sections = append(sections, "Goserver:"+config)
	}

	s.webMu.RLock()
	web := s.web
	s.webMu.RUnlock()
	if web != nil {
		if config := formatConfiguredValues(web.config); config != "" {
			sections = append(sections, "Web:"+config)
		}
	}

	return "{" + strings.Join(sections, " ") + "}"
}

func (s *Server) bootServer(cfg Config) (*http.Server, net.Listener, error) {
	var handler http.Handler
	if failure := catchPanic(func() { handler = s.buildHandler(cfg) }); failure != nil {
		return nil, nil, fmt.Errorf("build request handler: %w", failure)
	}
	ln, err := newOptimizedListener(s.addr)
	if err != nil {
		return nil, nil, err
	}

	cop := http.NewCrossOriginProtection()
	mainHandler := cop.Handler(handler)

	finalHandler := mainHandler

	if s.wsHub != nil {
		webSocketHandler := s.RecoveryMiddleware(s.errorHandler)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.wsAuthorize != nil {
				if err := s.wsAuthorize(r); err != nil {
					s.rejectRequest(w, r, http.StatusUnauthorized, "WebSocket unauthorized")
					return
				}
			}
			origin := r.Header.Get("Origin")

			if origin != "" {
				if !isValidOrigin(origin, r.Host) {
					s.rejectRequest(w, r, http.StatusForbidden, "Origin not allowed")
					s.Logger.Printf("WS blocked bad origin: %s", origin)
					return
				}
			}

			s.wsHub.HandleWebSocket(w, r)
		}))
		finalHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ws" {
				response := newStatusWriter(w)
				defer func() {
					if response.status >= 500 {
						s.stats.errors5xx.Add(1)
					}
				}()
				webSocketHandler.ServeHTTP(response, r)
				return
			}

			mainHandler.ServeHTTP(w, r)
		})
	}

	srv := &http.Server{
		Addr:              s.addr,
		Handler:           finalHandler,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		ConnState:         s.newConnStateCallback(cfg),
	}

	srv.SetKeepAlivesEnabled(true)
	configureHTTPProtocols(srv, cfg)

	go guardPanic(s.Logger, "HTTP serve", func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.stats.errors5xx.Add(1)
			s.Logger.Printf("server error: %v", err)
		}
	})

	return srv, ln, nil
}

func (s *Server) buildHandler(cfg Config) http.Handler {
	var handler http.Handler = s.router

	if prefix := normalizeAPIPrefix(cfg.APIPrefix); prefix != "" {
		s.Logger.Printf("using API prefix: %s", prefix)
		handler = http.StripPrefix(prefix, handler)
	}

	compiledHandler := s.compileMiddlewareChain(handler)
	maintenance := newMaintenanceMode(cfg)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := newStatusWriter(w)
		tracked := false
		defer func() {
			if !tracked {
				return
			}
			defer s.backgroundWg.Done()
			switch {
			case response.status >= 400 && response.status < 500:
				s.stats.errors4xx.Add(1)
			case response.status >= 500:
				s.stats.errors5xx.Add(1)
			}
		}()
		defer s.recoverRequest(response, r, s.errorHandler)

		if maintenance.enabled() && !maintenance.allows(r) {
			serveMaintenance(response, r)
			return
		}
		if !s.beginWork() {
			http.Error(response, "Server shutting down", http.StatusServiceUnavailable)
			return
		}
		tracked = true
		s.stats.totalRequests.Add(1)

		if len(r.URL.String()) > cfg.MaxURLLength {
			s.rejectRequest(response, r, http.StatusRequestURITooLong, "URL too long")
			return
		}

		if len(r.Header) > cfg.MaxHeaders {
			s.rejectRequest(response, r, http.StatusRequestHeaderFieldsTooLarge, "Too many headers")
			return
		}

		if !isRequestMethod(r.Method) {
			s.rejectRequest(response, r, http.StatusMethodNotAllowed, http.StatusText(http.StatusMethodNotAllowed))
			return
		}

		if cfg.MaxBodySize > 0 && r.ContentLength > cfg.MaxBodySize {
			s.rejectRequest(response, r, http.StatusRequestEntityTooLarge, "Request body too large")
			return
		}

		applyBeforeHooks(response, r)
		compiledHandler.ServeHTTP(response, r)
		applyAfterHooks(response, r)
	})
}

func (s *Server) compileMiddlewareChain(final http.Handler) http.Handler {
	handler := final
	for i := len(s.middlewares) - 1; i >= 0; i-- {
		handler = s.middlewares[i](handler)
	}
	return handler
}

func (s *Server) newConnStateCallback(cfg Config) func(net.Conn, http.ConnState) {
	var activeConns atomic.Int64

	return func(c net.Conn, cs http.ConnState) {
		defer func() {
			if value := recover(); value != nil {
				reportPanic(s.Logger, "HTTP connection state", capturePanic(value))
				guardPanic(s.Logger, "HTTP connection close", func() { _ = c.Close() })
			}
		}()
		switch cs {
		case http.StateNew:
			current := activeConns.Add(1)
			s.stats.activeConnections.Add(1)

			if current > cfg.MaxConnections {
				if current%100 == 0 {
					s.Logger.Printf("connection limit reached: %d/%d", current, cfg.MaxConnections)
				}

				if err := c.Close(); err != nil {
					if !isIgnorableCloseError(err) {
						s.Logger.Printf("failed to close connection: %v", err)
					}
				}
				return
			}

			if cfg.ReadHeaderTimeout > 0 {
				_ = c.SetReadDeadline(time.Now().Add(cfg.ReadHeaderTimeout))
			}

		case http.StateActive:
			_ = c.SetReadDeadline(time.Time{})

		case http.StateIdle:
			if cfg.IdleTimeout > 0 {
				_ = c.SetReadDeadline(time.Now().Add(cfg.IdleTimeout))
			}

		case http.StateHijacked, http.StateClosed:
			activeConns.Add(-1)
			s.stats.activeConnections.Add(-1)
		}
	}
}

func (s *Server) Run() {
	s.GET("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.isStopping() {
			s.RenderErrorJSON(w, r, http.StatusServiceUnavailable, "Server shutting down")
			return
		}
		s.RespondJSON(w, r, map[string]string{"status": "ready"})
	})
	s.GET("/healthz", func(w http.ResponseWriter, r *http.Request) {
		stats := s.GetStats()
		uptime := time.Since(stats.StartTime).Seconds()

		response := map[string]any{"status": "ok"}

		if s.metricsAuthorized(r) {
			response["env"] = AppEnv
			response["version"] = AppVersion
			response["uptime_seconds"] = uptime
			var m runtime.MemStats
			runtime.ReadMemStats(&m)

			response["active_connections"] = stats.ActiveConnections
			response["total_requests"] = stats.TotalRequests
			response["errors_4xx"] = stats.Errors4xx
			response["errors_5xx"] = stats.Errors5xx
			response["goroutines"] = runtime.NumGoroutine()
			response["memory_alloc_mb"] = float64(m.Alloc) / 1024 / 1024
			response["memory_sys_mb"] = float64(m.Sys) / 1024 / 1024
			response["num_gc"] = m.NumGC
		}

		s.RespondJSON(w, r, response)
	})

	s.GET("/metricz", func(w http.ResponseWriter, r *http.Request) {
		if s.Config.metricsEnabled {
			if !s.metricsAuthorized(r) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}

			stats := s.GetStats()
			uptime := time.Since(stats.StartTime).Seconds()

			var m runtime.MemStats
			runtime.ReadMemStats(&m)

			metricsText := "# HELP goserver_active_connections Current active connections\n" +
				"# TYPE goserver_active_connections gauge\n" +
				"goserver_active_connections " + strconv.FormatInt(stats.ActiveConnections, 10) + "\n\n" +

				"# HELP goserver_total_requests Total requests served\n" +
				"# TYPE goserver_total_requests counter\n" +
				"goserver_total_requests " + strconv.FormatInt(stats.TotalRequests, 10) + "\n\n" +

				"# HELP goserver_uptime_seconds Server uptime in seconds\n" +
				"# TYPE goserver_uptime_seconds gauge\n" +
				"goserver_uptime_seconds " + strconv.FormatFloat(uptime, 'f', 2, 64) + "\n\n" +

				"# HELP goserver_errors_4xx Total 4xx errors\n" +
				"# TYPE goserver_errors_4xx counter\n" +
				"goserver_errors_4xx " + strconv.FormatInt(stats.Errors4xx, 10) + "\n\n" +

				"# HELP goserver_errors_5xx Total 5xx errors\n" +
				"# TYPE goserver_errors_5xx counter\n" +
				"goserver_errors_5xx " + strconv.FormatInt(stats.Errors5xx, 10) + "\n\n" +

				"# HELP goserver_memory_alloc_bytes Memory allocated in bytes\n" +
				"# TYPE goserver_memory_alloc_bytes gauge\n" +
				"goserver_memory_alloc_bytes " + strconv.FormatUint(m.Alloc, 10) + "\n\n" +

				"# HELP goserver_goroutines Current number of goroutines\n" +
				"# TYPE goserver_goroutines gauge\n" +
				"goserver_goroutines " + strconv.Itoa(runtime.NumGoroutine()) + "\n"

			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			s.RespondText(w, metricsText)
		} else {
			http.Error(w, "Metrics disabled", http.StatusNotFound)
		}
	})

	s.Use(s.ServerContextMiddleware)

	if s.Config.EnableGzip {
		s.Use(s.GzipMiddleware)
	}

	if s.Config.RateLimiteSize > 0 {
		s.Use(s.RateLimitMiddleware)
	}

	if err := s.Start(); err != nil {
		log.Fatalf("[goserver] server start failed: %v", err)
	}
}

func (s *Server) metricsAuthorized(r *http.Request) bool {
	if r == nil || s.Config.metricsToken == "" {
		return false
	}
	token := r.Header.Get("X-Metrics-Token")
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.Config.metricsToken)) == 1
}
