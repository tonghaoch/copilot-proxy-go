package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/tonghaoch/copilot-proxy-go/internal/api"
	"github.com/tonghaoch/copilot-proxy-go/internal/auth"
	"github.com/tonghaoch/copilot-proxy-go/internal/config"
	"github.com/tonghaoch/copilot-proxy-go/internal/handler"
	"github.com/tonghaoch/copilot-proxy-go/internal/logger"
	"github.com/tonghaoch/copilot-proxy-go/internal/server"
	"github.com/tonghaoch/copilot-proxy-go/internal/service"
	"github.com/tonghaoch/copilot-proxy-go/internal/state"
)

func startCmd() *cobra.Command {
	var (
		host              string
		port              int
		githubToken       string
		accountType       string
		showToken         bool
		verbose           bool
		claudeCode        bool
		codex             bool
		saveSettings      bool
		proxyEnv          bool
		budgetUSD         float64
		budgetSpentUSD    float64
		budgetReservedUSD float64
		anthropicFallback bool
		forceCacheTTL     string
	)

	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the Copilot API proxy server",
		RunE: func(cmd *cobra.Command, args []string) error {
			appCtx, cancelApp := context.WithCancel(cmd.Context())
			defer cancelApp()
			if claudeCode && codex {
				return fmt.Errorf("--claude-code and --codex cannot be used together; run one setup at a time")
			}
			if saveSettings && !claudeCode {
				return fmt.Errorf("--save-settings requires --claude-code")
			}
			if forceCacheTTL != "" && forceCacheTTL != "5m" && forceCacheTTL != "1h" {
				return fmt.Errorf("--force-cache-ttl must be 5m or 1h")
			}
			var budget *state.TokenBudget
			if cmd.Flags().Changed("budget-usd") {
				if cmd.Flags().Changed("budget-reserved-usd") && !cmd.Flags().Changed("budget-spent-usd") {
					return fmt.Errorf("--budget-reserved-usd requires --budget-spent-usd")
				}
				var err error
				budget, err = state.NewTokenBudgetWithRestored(budgetUSD, budgetSpentUSD, budgetReservedUSD)
				if err != nil {
					return fmt.Errorf("invalid token budget: %w", err)
				}
			} else if cmd.Flags().Changed("budget-spent-usd") {
				return fmt.Errorf("--budget-spent-usd requires --budget-usd")
			} else if cmd.Flags().Changed("budget-reserved-usd") {
				return fmt.Errorf("--budget-reserved-usd requires --budget-usd")
			}

			setupLogging(verbose)
			state.Global.SetAccountType(accountType)
			state.Global.SetShowToken(showToken)
			state.Global.SetVerbose(verbose)

			slog.Info("copilot-proxy-go v" + version)

			if err := state.EnsurePaths(); err != nil {
				return fmt.Errorf("failed to create app directories: %w", err)
			}

			if err := config.Load(); err != nil {
				slog.Warn("failed to load config, using defaults: " + err.Error())
			}
			if err := config.Get().ValidateCacheTTL(); err != nil {
				return err
			}
			config.MergeDefaults()

			if proxyEnv {
				setupProxy()
			}

			vsVer := api.FetchVSCodeVersion()
			state.Global.SetVSCodeVersion(vsVer)
			slog.Info("VS Code version: " + vsVer)

			if err := auth.SetupAuthContext(appCtx, githubToken); err != nil {
				return fmt.Errorf("authentication failed: %w", err)
			}

			copilotClient := service.NewClientWithOptions(service.ClientOptions{
				HTTPClient:   api.HTTPClient(),
				RefreshToken: auth.RefreshCopilotTokenNow,
				BuildHeaders: func() http.Header {
					return api.BuildCopilotHeaders(state.Global.GetCopilotToken(), state.Global.GetVSCodeVersion())
				},
				BuildURL: func(path string) string {
					return api.GetBaseURL(state.Global.GetAccountType()) + path
				},
			})

			slog.Info("fetching models...")
			models, err := copilotClient.FetchModels(appCtx)
			if err != nil {
				return fmt.Errorf("failed to fetch models: %w", err)
			}
			state.Global.SetModels(models)
			slog.Info("models loaded", "count", len(models))

			var directAnthropic *service.AnthropicClient
			if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
				directAnthropic, err = service.NewAnthropicClient(api.HTTPClient(), key, os.Getenv("ANTHROPIC_WORKSPACE_ID"))
				if err != nil {
					return fmt.Errorf("configuring direct Anthropic API: %w", err)
				}
				ctx, cancel := context.WithTimeout(appCtx, 30*time.Second)
				err = directAnthropic.RefreshModels(ctx)
				cancel()
				if err != nil {
					return fmt.Errorf("loading direct Anthropic models: %w", err)
				}
				slog.Info("direct Anthropic API enabled", "models", len(directAnthropic.Models()))
			}

			// Admins can change which models are enabled at any time, so keep the
			// cache fresh. A failed refresh keeps the previous list.
			// ponytail: fixed 10m poll, no ETag; add conditional fetch if Copilot rate-limits it.
			go func() {
				ticker := time.NewTicker(10 * time.Minute)
				defer ticker.Stop()
				for {
					select {
					case <-appCtx.Done():
						return
					case <-ticker.C:
						fresh, err := copilotClient.FetchModels(appCtx)
						if err != nil {
							slog.Warn("model refresh failed, keeping cached list", "error", err)
						} else {
							state.Global.SetModels(fresh)
							slog.Debug("models refreshed", "count", len(fresh))
						}
						if directAnthropic != nil {
							ctx, cancel := context.WithTimeout(appCtx, 30*time.Second)
							err := directAnthropic.RefreshModels(ctx)
							cancel()
							if err != nil {
								slog.Warn("Anthropic model refresh failed, keeping cached list", "error", err)
							}
						}
					}
				}
			}()

			setupModels := models
			if directAnthropic != nil {
				setupModels = handler.MergeProviderModels(models, directAnthropic.Models())
			}
			if claudeCode {
				if err := runClaudeCodeSetup(port, setupModels, saveSettings); err != nil {
					if saveSettings {
						return fmt.Errorf("claude-code setup failed: %w", err)
					}
					slog.Warn("claude-code setup failed", "error", err)
				}
			}
			if codex {
				if err := runCodexSetup(port, setupModels); err != nil {
					slog.Warn("codex setup failed", "error", err)
				}
			}

			listenHost := host
			if listenHost == "" {
				listenHost = "127.0.0.1"
			}
			fmt.Println()
			fmt.Printf("  Copilot API proxy is running on http://%s:%d\n", listenHost, port)
			fmt.Printf("  Dashboard: http://%s:%d/dashboard?endpoint=http://%s:%d/usage\n", listenHost, port, listenHost, port)
			if budget != nil {
				fmt.Printf("  Estimated per-process token budget: $%g\n", budgetUSD)
			}
			fmt.Println()

			deps := handler.Dependencies{
				State: state.Global, Metrics: state.Metrics, Budget: budget, Copilot: copilotClient, HTTP: api.HTTPClient(),
				ForceCacheTTL: forceCacheTTL, AnthropicFallback: anthropicFallback,
			}
			if directAnthropic != nil {
				deps.DirectAnthropic = directAnthropic
			}
			endpoints := handler.New(deps)
			srv := server.NewWithHandler(server.Options{
				Host: host,
				Port: port,
			}, endpoints)

			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(sigCh)
			listener, err := net.Listen("tcp", srv.Addr)
			if err != nil {
				return err
			}
			err = serveUntilShutdown(srv, listener, sigCh, cancelApp)
			logFinalTokenBudget(slog.Default(), budget)
			return err
		},
	}

	cmd.Flags().StringVar(&host, "host", "127.0.0.1", "host/IP to bind to (use 0.0.0.0 for all interfaces)")
	cmd.Flags().IntVarP(&port, "port", "p", 4141, "port to listen on")
	cmd.Flags().StringVarP(&githubToken, "github-token", "g", "", "GitHub OAuth token (skips device code flow)")
	cmd.Flags().StringVarP(&accountType, "account-type", "a", "individual", "Copilot account type: individual, business, enterprise")
	cmd.Flags().BoolVar(&showToken, "show-token", false, "print tokens to console")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "enable verbose logging")
	cmd.Flags().BoolVarP(&claudeCode, "claude-code", "c", false, "interactive model selection + env var generation for Claude Code")
	cmd.Flags().BoolVar(&codex, "codex", false, "interactive model selection + command generation for Codex CLI")
	cmd.Flags().BoolVar(&saveSettings, "save-settings", false, "save Claude Code environment in settings.json under $CLAUDE_CONFIG_DIR or ~/.claude (requires --claude-code)")
	cmd.Flags().BoolVar(&proxyEnv, "proxy-env", false, "enable HTTP proxy from environment variables")
	cmd.Flags().Float64Var(&budgetUSD, "budget-usd", 0, "estimated per-process token-spend ceiling in USD")
	cmd.Flags().Float64Var(&budgetSpentUSD, "budget-spent-usd", 0, "restore a prior estimated token spend in USD (requires --budget-usd)")
	cmd.Flags().Float64Var(&budgetReservedUSD, "budget-reserved-usd", 0, "portion of restored spend reserved for unknown usage (requires --budget-spent-usd)")
	cmd.Flags().BoolVar(&anthropicFallback, "anthropic-fallback", true, "retry through Copilot when the direct Anthropic API rejects a request for credit, auth, rate-limit or server errors")
	cmd.Flags().StringVar(&forceCacheTTL, "force-cache-ttl", "", "override all native Messages cache breakpoints with 5m or 1h")

	return cmd
}

// Graceful shutdown waits shutdownTimeout for in-flight requests, then cancels
// the rest and waits shutdownCancelGrace for them to record their usage.
var (
	shutdownTimeout     = 30 * time.Second
	shutdownCancelGrace = 5 * time.Second
)

func serveUntilShutdown(srv *http.Server, listener net.Listener, signals <-chan os.Signal, cancelApp context.CancelFunc) error {
	requests, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	srv.BaseContext = func(net.Listener) context.Context { return requests }
	done := make(chan error, 1)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-signals:
			cancelApp()
			slog.Info("shutting down", "timeout", shutdownTimeout)
			ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
			err := srv.Shutdown(ctx)
			if errors.Is(err, context.DeadlineExceeded) {
				// Shutdown leaves running handlers alone; cancel them so they
				// finish and record their usage before the final budget is read.
				slog.Warn("shutdown timed out; cancelling remaining requests", "grace", shutdownCancelGrace)
				cancelRequests()
				graceCtx, cancelGrace := context.WithTimeout(context.Background(), shutdownCancelGrace)
				err = srv.Shutdown(graceCtx)
				cancelGrace()
			}
			logger.CloseAll()
			done <- err
		case <-stop:
		}
	}()
	err := srv.Serve(listener)
	if err != http.ErrServerClosed {
		return err
	}
	if err := <-done; err != nil {
		return fmt.Errorf("shutting down server: %w", err)
	}
	return nil
}

func logFinalTokenBudget(log *slog.Logger, budget *state.TokenBudget) {
	if budget == nil {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	snapshot := budget.Snapshot()
	attrs := []any{
		"estimated_spent_usd", snapshot.EstimatedSpentUSD,
		"reserved_usd", snapshot.ReservedUSD,
		"in_flight", snapshot.InFlight,
	}
	if snapshot.InFlight > 0 || snapshot.AccountingPaused {
		if snapshot.AccountingPaused {
			attrs = append(attrs, "accounting_paused", true, "reason", snapshot.Reason)
		}
		var detail string
		switch {
		case snapshot.InFlight > 0 && snapshot.AccountingPaused:
			detail = "in-flight requests and paused budget accounting left request cost unaccounted"
		case snapshot.InFlight > 0:
			detail = "in-flight requests did not record their cost"
		default:
			detail = "budget accounting paused with unaccounted request cost"
		}
		log.Warn("final token budget is INCOMPLETE: "+detail+"; "+
			"do not restore these values with --budget-spent-usd without adding a reserve for them", attrs...)
		return
	}
	log.Info("final token budget", attrs...)
}
