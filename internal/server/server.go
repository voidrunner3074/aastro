package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/pprof"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/voidrunner3074/aastro"
	"github.com/voidrunner3074/aastro/internal/otelcommon"
)

type Server struct {
	bundle aastro.RouterBundle

	dataServer  *http.Server
	adminServer *http.Server
	router      *aastro.Router
	providers   []otelcommon.Provider
	log         *zap.Logger

	shuttingDown *atomic.Bool
}

func New(ctx context.Context, cfg aastro.GatewayConfig, version string, log *zap.Logger) (*Server, error) {
	shuttingDown := &atomic.Bool{}

	bundle, err := bootstrapRouter(ctx, cfg, version, log)
	if err != nil {
		return nil, fmt.Errorf("bootstrap router: %w", err)
	}

	tlsConfig, err := buildTLSConfig(cfg.Server.TLS, cfg.Server.HTTP2, bundle.TLSRegistry)
	if err != nil {
		return nil, fmt.Errorf("build server TLS config: %w", err)
	}

	stdLog := zap.NewStdLog(log)

	return &Server{
		bundle: bundle,
		dataServer: &http.Server{
			Addr:              fmt.Sprintf(":%d", cfg.Server.Port),
			Handler:           buildHandler(bundle),
			ReadTimeout:       cfg.Server.Timeout,
			WriteTimeout:      cfg.Server.Timeout,
			ReadHeaderTimeout: cfg.Server.HeaderTimeout,
			TLSConfig:         tlsConfig,
			Protocols:         buildProtocols(cfg.Server.HTTP2),
			ErrorLog:          stdLog,
		},
		adminServer: &http.Server{
			Addr:              fmt.Sprintf("%s:%d", cfg.Admin.BindAddr, cfg.Admin.Port),
			Handler:           buildAdminHandler(bundle, shuttingDown, cfg.Admin.EnablePprof),
			ReadTimeout:       cfg.Admin.Timeout,
			WriteTimeout:      cfg.Admin.Timeout,
			ReadHeaderTimeout: cfg.Admin.HeaderTimeout,
			ErrorLog:          stdLog,
		},
		router:       bundle.Router,
		providers:    []otelcommon.Provider{bundle.MeterProvider, bundle.TracerProvider},
		log:          log,
		shuttingDown: shuttingDown,
	}, nil
}

func (s *Server) GetBundle() aastro.RouterBundle {
	return s.bundle
}

func (s *Server) Start() error {
	g := new(errgroup.Group)

	g.Go(func() error {
		err := s.startDataServer()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return fmt.Errorf("data server: %w", err)
	})

	g.Go(func() error {
		err := s.adminServer.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return fmt.Errorf("admin server: %w", err)
	})

	return g.Wait()
}

func (s *Server) startDataServer() error {
	if s.dataServer.TLSConfig != nil {
		return s.dataServer.ListenAndServeTLS("", "")
	}

	return s.dataServer.ListenAndServe()
}

// Stop drains the HTTP server, closes the router (middleware Closers), then
// flushes observability providers. Order matters: HTTP first so no in-flight
// request writes to a provider that is already shutting down.
func (s *Server) Stop(ctx context.Context) error {
	s.shuttingDown.Store(true)

	var errs []error

	if err := s.dataServer.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("data server shutdown: %w", err))
	}

	if err := s.adminServer.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("admin server shutdown: %w", err))
	}

	if err := s.router.Close(); err != nil {
		errs = append(errs, fmt.Errorf("router close: %w", err))
	}

	for _, p := range s.providers {
		if err := p.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("provider shutdown: %w", err))
		}
	}

	return errors.Join(errs...)
}

func bootstrapRouter(ctx context.Context, cfg aastro.GatewayConfig, version string, log *zap.Logger) (aastro.RouterBundle, error) {
	bundle, err := aastro.NewRouter(ctx, aastro.RoutingConfigSet{
		Routing:        cfg.Routing,
		Service:        cfg.Service,
		ServiceVersion: version,
		Metrics:        cfg.Observability.Metrics,
		Tracing:        cfg.Observability.Tracing,
		TempDir:        cfg.Server.TempDir,
	}, log.Named("router"))
	if err != nil {
		return aastro.RouterBundle{}, err
	}

	return bundle, nil
}

func buildProtocols(http2 string) *http.Protocols {
	switch http2 {
	case "off":
		p := new(http.Protocols)
		p.SetHTTP1(true)

		return p
	case "on":
		p := new(http.Protocols)
		p.SetHTTP1(true)
		p.SetHTTP2(true)

		return p
	default:
		return nil
	}
}

func buildHandler(bundle aastro.RouterBundle) http.Handler {
	mux := http.NewServeMux()

	mux.Handle("/", bundle.Router)

	return mux
}

func buildAdminHandler(bundle aastro.RouterBundle, shuttingDown *atomic.Bool, pprofEnabled bool) http.Handler {
	mux := http.NewServeMux()

	mux.Handle("GET /__health", livenessHandler())
	mux.Handle("GET /__ready", readinessHandler(shuttingDown))

	if bundle.PromRegistry != nil {
		mux.Handle("/metrics", promhttp.HandlerFor(bundle.PromRegistry, promhttp.HandlerOpts{}))
	}

	if pprofEnabled {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}

	return mux
}

func livenessHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status": "ok"}`))
	})
}

func readinessHandler(shuttingDown *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if shuttingDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"shutting_down"}`))
			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})
}
