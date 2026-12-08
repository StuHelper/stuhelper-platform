// Package application assembles modules, adapters and the HTTP lifecycle with Fx.
package application

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/StuHelper/stuhelper-platform/internal/composition"
	"github.com/StuHelper/stuhelper-platform/module"
	"github.com/StuHelper/stuhelper-platform/policy"
	policyhttp "github.com/StuHelper/stuhelper-platform/policy/httpapi"
	"github.com/StuHelper/stuhelper-platform/telemetry"
	"github.com/StuHelper/stuhelper-platform/transport"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
)

type Config struct {
	Address string
	Enabled []string
}

func LoadConfig() (Config, error) {
	address := os.Getenv("STUHELPER_LISTEN")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	if _, _, err := net.SplitHostPort(address); err != nil {
		return Config{}, errors.New("STUHELPER_LISTEN must be host:port")
	}
	modules := os.Getenv("STUHELPER_MODULES")
	if modules == "" {
		modules = "platform"
	}
	enabled := strings.Split(modules, ",")
	for i := range enabled {
		enabled[i] = strings.TrimSpace(enabled[i])
	}
	return Config{Address: address, Enabled: enabled}, nil
}

type Modules struct {
	PlatformReady func(context.Context) error
	Definitions   []module.Definition
	Routes        []transport.Route
	Authenticator transport.Authenticator
	Authorizer    transport.Authorizer
	// Telemetry, if supplied, is owned by this application lifecycle.
	Telemetry           *telemetry.Telemetry
	Policies            *policy.Store
	PolicyAuthorization policyhttp.Authorizer
}

func New(config Config, modules Modules) (*fx.App, error) {
	if !slices.Contains(config.Enabled, "platform") {
		return nil, errors.New("platform must be enabled")
	}
	platform, err := composition.Platform()
	if err != nil {
		return nil, err
	}
	// A capability is announced only when the host has mounted its routes.
	hasPolicy := modules.Policies != nil || slices.ContainsFunc(modules.Routes, func(route transport.Route) bool {
		return route.Module == "platform" && route.Capability == policy.Capability
	})
	if !hasPolicy {
		platform.Descriptor.Capabilities = slices.DeleteFunc(platform.Descriptor.Capabilities, func(name string) bool { return name == policy.Capability })
	}
	if modules.PlatformReady != nil {
		platform.Ready = modules.PlatformReady
	}
	definitions := append([]module.Definition{platform}, modules.Definitions...)
	registry, err := module.New(definitions, config.Enabled)
	if err != nil {
		return nil, err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	routes := []transport.Route{
		{Method: "GET", Path: "/api/v1/system/capabilities", Module: "platform", Capability: "platform.status", Access: transport.Public, Handler: transport.CapabilitiesHandler(registry)},
		{Method: "GET", Path: "/api/v1/admin/modules", Module: "platform", Capability: "platform.modules", Access: transport.Protected, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			transport.JSON(w, 200, registry.StatusesContext(r.Context()))
		})},
	}
	if modules.Policies != nil {
		if modules.PolicyAuthorization == nil || modules.Authenticator == nil {
			return nil, errors.New("policies require a live identity adapter and admin authorization")
		}
		routes = append(routes, policyhttp.NewRoutes(modules.Policies, modules.Authenticator, modules.PolicyAuthorization)...)
	}
	routes = append(routes, modules.Routes...)
	handler, err := transport.NewHandler(registry, routes, modules.Authenticator, modules.Authorizer, logger, modules.Telemetry)
	if err != nil {
		return nil, err
	}
	application := fx.New(
		fx.WithLogger(func() fxevent.Logger {
			fxLogger := &fxevent.SlogLogger{Logger: logger}
			fxLogger.UseLogLevel(slog.LevelDebug)
			return fxLogger
		}),
		fx.StartTimeout(15*time.Second), fx.StopTimeout(15*time.Second),
		fx.Invoke(func(lc fx.Lifecycle, shutdown fx.Shutdowner) {
			if modules.Telemetry != nil {
				lc.Append(fx.Hook{OnStop: modules.Telemetry.Shutdown})
			}
			registry.RegisterLifecycle(lc)
			if modules.Policies != nil {
				registerPolicyInvalidation(lc, modules.Policies)
			}
			server := &http.Server{Addr: config.Address, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 16}
			lc.Append(fx.Hook{
				OnStart: func(context.Context) error {
					listener, err := net.Listen("tcp", server.Addr)
					if err != nil {
						logger.Error("HTTP listener bind failed", "address", server.Addr, "reason", "listen_failed")
						return errors.New("HTTP listener unavailable")
					}
					logger.Info("platform listening", "address", listener.Addr().String())
					go func() {
						if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
							logger.Error("HTTP server stopped unexpectedly", "reason", "serve_failed")
							_ = shutdown.Shutdown(fx.ExitCode(1))
						}
					}()
					return nil
				},
				OnStop: func(ctx context.Context) error {
					// Reserve stop budget for downstream module OnStop hooks so a slow HTTP
					// connection cannot exhaust Fx's shared stop context and skip cleanup.
					budget := 8 * time.Second
					if deadline, ok := ctx.Deadline(); ok {
						if remaining := time.Until(deadline); remaining > 0 && remaining/2 < budget {
							budget = remaining / 2
						}
					}
					drainCtx, cancel := context.WithTimeout(ctx, budget)
					defer cancel()
					if err := server.Shutdown(drainCtx); err != nil {
						logger.Warn("HTTP server forced close after drain budget", "reason", "drain_timeout")
						_ = server.Close()
						return err
					}
					return nil
				},
			})
		}),
	)
	return application, application.Err()
}

// Register the listener before opening HTTP traffic and stop it before closing the pool.
func registerPolicyInvalidation(lc fx.Lifecycle, store *policy.Store) {
	var cancel context.CancelFunc
	done := make(chan struct{})
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			var listener context.Context
			listener, cancel = context.WithCancel(context.Background())
			go func() {
				defer close(done)
				_ = store.RunInvalidation(listener)
			}()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			cancel()
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
}
