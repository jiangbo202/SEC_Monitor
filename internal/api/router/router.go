package router

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sec_monitor/internal/api/handler"
	"sec_monitor/internal/config"
	"sec_monitor/internal/discovery"
	"sec_monitor/internal/scheduler"
	"sec_monitor/internal/sec"
	"sec_monitor/internal/service"
	"sec_monitor/internal/telegram"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type Dependencies struct {
	Config      config.Config
	DB          *gorm.DB
	DiscoveryDB *gorm.DB
	SEC         sec.Client
	Notifier    telegram.Notifier
	WebDistDir  string
}

func New(deps Dependencies) (*gin.Engine, error) {
	r := gin.New()
	// OAuth authorization codes must never enter request logs.
	r.Use(gin.LoggerWithConfig(gin.LoggerConfig{SkipPaths: []string{"/api/providers/futu/oauth/callback"}}), gin.Recovery())
	r.Use(func(c *gin.Context) {
		trigger := "manual"
		if c.Request.Method == http.MethodGet {
			trigger = "page"
		}
		c.Request = c.Request.WithContext(discovery.WithAPITrigger(c.Request.Context(), trigger))
		c.Next()
	})

	audit := service.NewAuditService(deps.DB)
	configs := service.NewConfigService(deps.DB, audit, deps.Config.System)
	if err := configs.EnsureDefaults(context.Background()); err != nil {
		return nil, fmt.Errorf("ensure system config defaults: %w", err)
	}
	if err := configs.MigrateEncryptedValues(context.Background()); err != nil {
		return nil, fmt.Errorf("migrate encrypted configuration values: %w", err)
	}
	runtimeConfig := deps.Config
	if userAgent, ok, err := configs.GetValue(context.Background(), "sec.user_agent"); err != nil {
		return nil, fmt.Errorf("load SEC user agent configuration: %w", err)
	} else if ok && strings.TrimSpace(userAgent) != "" {
		runtimeConfig.SEC.UserAgent = strings.TrimSpace(userAgent)
		runtimeConfig.Discovery.UserAgent = strings.TrimSpace(userAgent)
	}
	tasks := service.NewTaskConfigService(deps.DB, audit)
	if err := tasks.EnsureDefault(context.Background()); err != nil {
		return nil, fmt.Errorf("ensure task defaults: %w", err)
	}
	secClient := deps.SEC
	if secClient == nil {
		secClient = newSECClient(runtimeConfig)
	}
	notifier := deps.Notifier
	if notifier == nil {
		notifier = telegramNotifier{configs: configs}
	}
	notificationBatches := service.NewNotificationBatchService(deps.DB, notifier, configs)
	inAppNotifications := service.NewInAppNotificationService(deps.DB, configs)
	candidateNotifications := service.NewCandidateNotificationService(deps.DB, deps.DiscoveryDB, notifier, configs).WithNotificationCenter(notificationBatches)
	analystRatingNotifications := service.NewAnalystRatingNotificationService(deps.DB, deps.DiscoveryDB, notifier, configs).WithNotificationCenter(notificationBatches)
	tradeSetupNotifications := service.NewTradeSetupNotificationService(deps.DB, deps.DiscoveryDB, notifier, configs).WithNotificationCenter(notificationBatches).WithInAppNotifications(inAppNotifications)
	tradePlanSimulations := service.NewTradePlanSimulationService(deps.DB, deps.DiscoveryDB)
	discoverySync := service.NewDiscoverySyncService(deps.DiscoveryDB, runtimeConfig.Discovery).WithConfigService(configs).WithWatchTargetDB(deps.DB).WithAnalystRatingNotifications(analystRatingNotifications).WithInAppNotifications(inAppNotifications).WithNotificationCenter(notificationBatches)
	backup := service.NewSQLiteBackupService(deps.DB, deps.DiscoveryDB, runtimeConfig.Database.DSN, runtimeConfig.Discovery.Database.DSN, configs)
	lifecycle := service.NewLifecycleService(deps.DB, deps.DiscoveryDB, configs)
	operationalHealth := service.NewOperationalHealthService(deps.DB, deps.DiscoveryDB, notifier, configs).WithBackup(backup).WithNotificationCenter(notificationBatches)
	macroCalendar := service.NewMacroCalendarService(deps.DB).WithLongbridge(configs, runtimeConfig.Discovery)
	marketTrend := service.NewMarketTrendService(deps.DB, configs, runtimeConfig.Discovery)
	usFutures := service.NewUSFuturesService(deps.DB, nil)
	aiAnalysis := service.NewAIAnalysisService(deps.DB, configs, audit).WithInAppNotifications(inAppNotifications).WithNotificationCenter(notificationBatches)
	if fetcher, ok := secClient.(sec.FilingDocumentFetcher); ok {
		aiAnalysis.WithSECFilingFetcher(fetcher)
	}
	institutionalHoldings := service.NewInstitutionalHoldingsService(deps.DB)
	earningsPreview := service.NewEarningsPreviewService(deps.DB, runtimeConfig.Discovery, configs, notifier).WithDiscoveryDB(deps.DiscoveryDB).WithNotificationCenter(notificationBatches).WithInAppNotifications(inAppNotifications)
	if recovered, err := tasks.RecoverInterrupted(context.Background()); err != nil {
		return nil, fmt.Errorf("recover interrupted task states: %w", err)
	} else if recovered > 0 {
		log.Printf("cleared %d interrupted scheduler task state(s)", recovered)
	}
	if recovered, err := tasks.RecoverInterruptedExecutions(context.Background(), time.Now().UTC()); err != nil {
		return nil, fmt.Errorf("recover interrupted task executions: %w", err)
	} else if recovered > 0 {
		log.Printf("closed %d interrupted scheduler execution record(s)", recovered)
	}
	if recovered, err := discoverySync.RecoverOrphanedRunsAtStartup(context.Background()); err != nil {
		return nil, fmt.Errorf("recover interrupted discovery sync runs: %w", err)
	} else if recovered > 0 {
		log.Printf("recovered %d orphaned discovery sync run(s)", recovered)
	}
	filings := service.NewFilingService(deps.DB, secClient, notifier, configs).WithDiscoveryDB(deps.DiscoveryDB).WithNotificationCenter(notificationBatches).WithInAppNotifications(inAppNotifications)
	currentFilingsClient, ok := secClient.(sec.CurrentFilingsClient)
	if !ok {
		currentFilingsClient = newSECClient(runtimeConfig)
	}
	ipoRadar := service.NewIPORadarService(deps.DB, currentFilingsClient, notifier, configs).WithLongbridgeListingRuntime(runtimeConfig.Discovery).WithNotificationCenter(notificationBatches).WithInAppNotifications(inAppNotifications)
	var apiManagement *service.APIManagementService
	if deps.DiscoveryDB != nil {
		if err := discovery.EnsureAPIPolicies(context.Background(), deps.DiscoveryDB); err != nil {
			return nil, fmt.Errorf("ensure API policies: %w", err)
		}
		monitor := discovery.CurrentAPIMonitor()
		if monitor == nil || monitor.DB != deps.DiscoveryDB {
			monitor = discovery.NewAPIMonitor(deps.DiscoveryDB)
		}
		apiManagement = service.NewAPIManagementService(deps.DiscoveryDB, deps.DB, configs, tasks, runtimeConfig.Discovery, monitor)
	}
	if apiManagement != nil {
		usFutures = service.NewUSFuturesService(deps.DB, apiManagement.Futu)
	}
	sched := scheduler.New(tasks, filings, configs, ipoRadar, candidateNotifications, tradeSetupNotifications, discoverySync, notificationBatches, backup, lifecycle, operationalHealth, macroCalendar, marketTrend, usFutures, earningsPreview, institutionalHoldings, apiManagement)
	app := &handler.AppHandler{
		APIManagement:          apiManagement,
		Runtime:                runtimeConfig,
		DB:                     deps.DB,
		DiscoveryDB:            deps.DiscoveryDB,
		Targets:                service.NewWatchTargetService(deps.DB, audit),
		Configs:                configs,
		Tasks:                  tasks,
		Filings:                filings,
		IPO:                    ipoRadar,
		SEC:                    secClient,
		Audit:                  audit,
		Notification:           service.NewNotificationService(deps.DB),
		NotificationBatch:      notificationBatches,
		InAppNotifications:     inAppNotifications,
		CandidateNotification:  candidateNotifications,
		TradeSetupNotification: tradeSetupNotifications,
		TradePlanSimulation:    tradePlanSimulations,
		DiscoverySync:          discoverySync,
		Backup:                 backup,
		Lifecycle:              lifecycle,
		OperationalHealth:      operationalHealth,
		Macro:                  macroCalendar,
		MarketTrend:            marketTrend,
		USFutures:              usFutures,
		AIAnalysis:             aiAnalysis,
		EarningsPreview:        earningsPreview,
		Scheduler:              sched,
	}

	app.InitializeReadCaches()
	if err := sched.Start(context.Background()); err != nil {
		return nil, fmt.Errorf("start scheduler: %w", err)
	}
	r.GET("/healthz", handler.Health)

	api := r.Group("/api")
	{
		providers := api.Group("/providers", func(c *gin.Context) {
			if app.APIManagement == nil {
				c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"message": "研究数据库未启用，数据源管理不可用"})
			}
		})
		providers.GET("/overview", app.GetAPIManagementOverview)
		providers.GET("/futu/credentials", app.GetFutuCredentials)
		providers.PUT("/futu/credentials", app.SaveFutuCredentials)
		providers.PUT("/modules/:key", app.UpdateAPIModule)
		providers.PUT("/price-route", app.UpdateAPIPriceRoute)
		providers.PUT("/:provider/policy", app.UpdateAPIProviderPolicy)
		providers.PUT("/capabilities/:key", app.UpdateAPICapability)
		providers.POST("/:provider/probe", app.ProbeAPIProvider)
		providers.POST("/futu/oauth/start", app.StartFutuAuthorization)
		providers.GET("/futu/oauth/callback", app.CompleteFutuAuthorization)
		providers.POST("/futu/disconnect", app.DisconnectFutu)
		providers.POST("/futu/ownership/:ticker/refresh", app.RefreshFutuOwnership)
		api.GET("/dashboard/summary", app.GetDashboardSummary)
		api.PUT("/dashboard/preferences", app.UpdateDashboardPreferences)
		api.GET("/sec/tickers/:ticker", app.LookupTicker)
		api.GET("/macro/releases", app.ListMacroReleases)
		api.POST("/macro/releases/sync", app.SyncMacroReleases)
		api.GET("/institutional-filings", app.ListInstitutionalFilings)
		api.GET("/institutional-filings/:cik", app.GetInstitutionalFilingDetail)
		api.POST("/institutional-filings/sync", app.SyncInstitutionalFilings)
		api.GET("/market-trend", app.GetMarketTrend)
		api.POST("/market-trend/refresh", app.RefreshMarketTrend)
		api.GET("/us-futures", app.GetUSFutures)
		api.POST("/us-futures/refresh", app.RefreshUSFutures)
		api.GET("/discovery/candidates/notification-preview", app.PreviewDiscoveryCandidateNotification)
		api.POST("/discovery/candidates/notification-send", app.SendDiscoveryCandidateNotification)
		api.GET("/watch-targets/trade-setup-notification-preview", app.PreviewTradeSetupNotification)
		api.POST("/watch-targets/trade-setup-notification-send", app.SendTradeSetupNotification)
		api.GET("/watch-targets/trade-plan-simulations", app.GetTradePlanSimulations)
		api.GET("/price-action-cycle/transitions", app.ListPriceActionCycleTransitions)
		api.GET("/price-action-cycle/tickers/:ticker/timeline", app.GetPriceActionCycleTimeline)
		api.GET("/price-action-cycle/effectiveness", app.GetPriceActionCycleEffectiveness)
		api.POST("/price-action-cycle/replay", app.ReplayPriceActionCycleHistory)
		api.GET("/price-action-cycle/config", app.GetPriceActionCycleConfig)
		api.PUT("/price-action-cycle/config", app.UpdatePriceActionCycleConfig)
		api.POST("/price-action-cycle/config/rollback", app.RollbackPriceActionCycleConfig)
		api.GET("/price-action-cycle/shadow-comparison", app.GetPriceActionCycleShadowComparison)
		api.GET("/price-action-cycle/health", app.GetPriceActionCycleHealth)
		api.POST("/watch-targets/trade-plan-simulations/rebuild", app.RebuildTradePlanSimulations)
		api.POST("/discovery/candidates/refresh", app.RefreshDiscoveryCandidates)
		api.POST("/discovery/candidates/market-refresh-force", app.ForceRefreshDiscoveryMarketPrices)
		api.POST("/discovery/candidates/technical-history-backfill", app.BackfillDiscoveryCandidateTechnicalHistory)
		api.GET("/discovery/candidates/technical-history-recovery-queue", app.ListDiscoveryTechnicalHistoryRecoveryQueue)
		api.POST("/discovery/candidates/:ticker/technical-history-retry", app.RetryDiscoveryTechnicalHistoryTicker)
		api.GET("/discovery/candidates/policy", app.GetDiscoverySmallCapPolicy)
		api.POST("/discovery/candidates/policy/preview", app.PreviewDiscoverySmallCapPolicy)
		api.POST("/discovery/candidates/policy/activate", app.ActivateDiscoverySmallCapPolicy)
		api.POST("/discovery/candidates/rescore", app.RescoreDiscoveryCandidates)
		api.GET("/discovery/candidates/policy/versions", app.ListDiscoverySmallCapPolicyVersions)
		api.POST("/discovery/candidates/policy/versions/:id/rollback", app.RollbackDiscoverySmallCapPolicy)
		api.GET("/discovery/candidates/criteria", app.GetDiscoveryCandidateCriteria)
		api.GET("/discovery/candidates/health", app.GetDiscoveryCandidateHealth)
		api.GET("/discovery/candidates/overview", app.GetDiscoveryCandidateOverview)
		api.GET("/discovery/candidates/report", app.GetDiscoveryCandidateReport)
		api.GET("/discovery/candidates/effectiveness", app.GetDiscoveryCandidateEffectiveness)
		api.POST("/discovery/candidates/effectiveness/refresh", app.RefreshDiscoveryCandidateEffectiveness)
		api.POST("/discovery/candidates/effectiveness/replay", app.ReplayDiscoveryCandidateEffectiveness)
		api.GET("/exports/candidates.csv", app.ExportDiscoveryCandidatesCSV)
		api.GET("/discovery/candidates/summary", app.PreviewDiscoveryCandidateSummary)
		api.POST("/discovery/candidates/eligibility-check", app.CheckDiscoverySmallCapEligibility)
		api.GET("/discovery/candidates/eligibility-checks", app.ListDiscoverySmallCapEligibilityChecks)
		api.GET("/discovery/candidate-watches", app.ListCandidateWatches)
		api.GET("/discovery/candidate-review-queue", app.GetCandidateReviewQueue)
		api.GET("/discovery/candidates/market-price-recovery-queue", app.ListDiscoveryMarketPriceRecoveryQueue)
		api.POST("/discovery/candidates/:ticker/market-history-refresh", app.RefreshDiscoveryCandidateMarketHistory)
		api.POST("/discovery/candidate-watches", app.UpsertCandidateWatch)
		api.DELETE("/discovery/candidate-watches/:id", app.DeleteCandidateWatch)
		api.GET("/discovery/research-positions", app.ListCandidateResearchPositions)
		api.GET("/discovery/research-action-gate", app.GetDiscoveryResearchActionGate)
		api.POST("/discovery/research-positions", app.UpsertCandidateResearchPosition)
		api.DELETE("/discovery/research-positions/:id", app.DeleteCandidateResearchPosition)
		api.GET("/discovery/research-trade-ledger", app.ListResearchTradeLedger)
		api.POST("/discovery/research-trade-decisions", app.CreateResearchTradeDecision)
		api.POST("/discovery/research-trade-executions", app.CreateResearchTradeExecution)
		api.GET("/discovery/profit-history/:ticker", app.GetDiscoveryProfitHistory)
		api.GET("/discovery/company-profiles/recovery-queue", app.ListDiscoveryCompanyProfileRecoveryQueue)
		api.POST("/discovery/company-profiles/recovery-queue/retry", app.RetryDiscoveryCompanyProfileQueue)
		api.GET("/discovery/company-profiles/:ticker", app.GetDiscoveryCompanyProfile)
		api.POST("/discovery/company-profiles/:ticker/refresh", app.RefreshDiscoveryCompanyProfile)
		api.POST("/discovery/company-profiles/:ticker/retry", app.RetryDiscoveryCompanyProfile)
		api.POST("/discovery/providers/longbridge/probe", app.ProbeDiscoveryLongbridgeQuote)
		api.GET("/discovery/analyst-ratings/:ticker", app.GetDiscoveryAnalystRating)
		api.POST("/discovery/analyst-ratings/:ticker/refresh", app.RefreshDiscoveryAnalystRating)
		api.GET("/discovery/fair-values/:ticker", app.GetDiscoveryTickerFairValue)
		api.POST("/discovery/valuation-research/:ticker/refresh", app.RefreshDiscoveryTickerValuationResearch)
		api.GET("/discovery/institutional-holdings/:ticker", app.GetDiscoveryTickerInstitutionalHoldings)
		api.POST("/discovery/institutional-holdings/:ticker/refresh", app.RefreshDiscoveryInstitutionalOwnership)
		api.GET("/discovery/options", app.ListDiscoveryOptionResearch)
		api.GET("/discovery/options/:ticker", app.GetDiscoveryOptionResearch)
		api.POST("/discovery/options/:ticker/refresh", app.RefreshDiscoveryOptionResearch)
		api.GET("/discovery/trade-setup-history/:ticker", app.GetDiscoveryTickerTradeSetupHistory)
		api.POST("/discovery/market-research/:ticker/refresh", app.RefreshDiscoveryTickerMarketResearch)
		api.POST("/discovery/candidates/:ticker/market-research/refresh", app.RefreshDiscoveryCandidateMarketResearch)
		api.POST("/discovery/candidates/:ticker/valuation-research/refresh", app.RefreshDiscoveryCandidateValuationResearch)
		api.POST("/discovery/candidates/:ticker/business-model", app.UpsertDiscoveryCandidateBusinessModel)
		api.GET("/discovery/candidates/:ticker/detail", app.GetDiscoveryCandidateDetail)
		api.GET("/discovery/candidates", app.ListDiscoveryCandidates)
		api.POST("/ticker-evaluations", app.EvaluateTicker)
		api.POST("/ai/ticker-evaluations", app.GenerateTickerAIAnalysis)
		api.POST("/ai/analyses", app.GenerateAIAnalysis)
		api.POST("/ai/sec-filings/:id", app.GenerateSECFilingAIAnalysis)
		api.GET("/ai/analyses", app.ListAIAnalyses)
		api.GET("/ai/analyses/:id", app.GetAIAnalysis)
		api.GET("/ai/providers", app.ListAIProviders)
		api.GET("/ai/providers/config", app.GetAIProviderConfig)
		api.PUT("/ai/providers/config", app.UpdateAIProviderConfig)
		api.GET("/ai/prompt-templates", app.ListAIPromptTemplates)
		api.PUT("/ai/prompt-templates", app.UpdateAIPromptTemplates)
		api.GET("/ticker-evaluations/entry-triggers", app.ListTickerEvaluationEntryTriggers)
		api.GET("/ticker-evaluations", app.ListTickerEvaluations)
		api.GET("/ticker-evaluations/:id", app.GetTickerEvaluation)
		api.GET("/discovery/batches", app.ListDiscoveryBatches)
		api.GET("/discovery/provider-runs", app.ListDiscoveryProviderRuns)
		api.GET("/discovery/sync-status", app.GetDiscoverySyncStatus)
		api.GET("/discovery/sync-runs", app.ListDiscoverySyncRuns)
		api.GET("/discovery/sync-runs/:id", app.GetDiscoverySyncRun)
		api.GET("/discovery/sync-runs/:id/steps", app.ListDiscoverySyncSteps)
		api.GET("/discovery/storage-health", app.GetDiscoveryStorageHealth)
		api.GET("/discovery/storage/cache-cleanup-preview", app.PreviewDiscoveryCacheCleanup)
		api.POST("/discovery/storage/cache-cleanup", app.CleanupDiscoveryCache)
		api.GET("/discovery/provider-health", app.ListDiscoveryProviderHealth)
		api.GET("/discovery/provider-observability", app.GetDiscoveryProviderObservability)

		api.GET("/watch-targets", app.ListWatchTargets)
		api.GET("/watch-targets/earnings-previews", app.ListWatchTargetEarningsPreviews)
		api.POST("/watch-targets", app.CreateWatchTarget)
		api.GET("/watch-targets/:id", app.GetWatchTarget)
		api.GET("/watch-targets/:id/technical-history", app.GetWatchTargetTechnicalHistory)
		api.GET("/watch-targets/:id/earnings-preview", app.GetWatchTargetEarningsPreview)
		api.POST("/watch-targets/:id/earnings-preview/refresh", app.RefreshWatchTargetEarningsPreview)
		api.PUT("/watch-targets/:id", app.UpdateWatchTarget)
		api.DELETE("/watch-targets/:id", app.DeleteWatchTarget)
		api.PATCH("/watch-targets/:id/status", app.SetWatchTargetStatus)
		api.POST("/watch-targets/:id/sync", app.SyncWatchTarget)
		api.POST("/watch-targets/:id/technical-history-backfill", app.BackfillWatchTargetTechnicalHistory)
		api.GET("/watch-targets/:id/sync-details", app.ListWatchTargetSyncDetails)

		api.GET("/filings", app.ListFilings)
		api.GET("/insider-transactions", app.ListInsiderTransactions)
		api.GET("/insider-trading-plans", app.ListInsiderTradingPlans)
		api.GET("/insider-trading-plans/tickers", app.GetInsiderTradingPlanTickers)
		api.POST("/insider-trading-plans/backfill", app.BackfillInsiderTradingPlans)
		api.POST("/filings/refresh", app.RefreshFilings)
		api.GET("/ipo-health", app.GetIPORadarHealth)
		api.GET("/ipo-companies", app.ListIPOCompanies)
		api.GET("/ipo-calendar", app.ListIPOCalendarEvents)
		api.GET("/ipo-companies/:cik/offerings", app.ListIPOOfferingEvents)
		api.PATCH("/ipo-companies/:cik/follow", app.SetIPOCompanyFollow)
		api.PUT("/ipo-companies/:cik/override", app.UpdateIPOCompanyOverride)
		api.GET("/ipo-filings", app.ListIPORadarFilings)
		api.POST("/ipo-filings/refresh", app.RefreshIPORadar)
		api.GET("/filings/cleanup-preview", app.PreviewFilingCleanup)
		api.POST("/filings/cleanup", app.CleanupFilings)
		api.GET("/system/lifecycle-cleanup-preview", app.PreviewLifecycleCleanup)
		api.POST("/system/lifecycle-cleanup", app.CleanupLifecycle)
		api.GET("/filings/:id", app.GetFiling)
		api.GET("/sync-runs", app.ListSyncRuns)
		api.GET("/sync-runs/:id/details", app.ListSyncRunDetails)

		api.GET("/task-configs", app.ListTaskConfigs)
		api.GET("/task-executions", app.ListTaskExecutions)
		api.PUT("/task-configs/:id", app.UpdateTaskConfig)
		api.POST("/task-configs/:id/run", app.RunTask)

		api.GET("/system-configs", app.ListSystemConfigs)
		api.PUT("/system-configs", app.UpdateSystemConfigs)
		api.POST("/system-configs/reload", app.ListSystemConfigs)

		api.GET("/telegram/config", app.GetTelegramConfig)
		api.PUT("/telegram/config", app.UpdateTelegramConfig)
		api.POST("/telegram/test", app.TestTelegram)

		api.GET("/operation-logs", app.ListOperationLogs)
		api.GET("/notification-logs", app.ListNotificationLogs)
		api.GET("/in-app-notifications", app.ListInAppNotifications)
		api.GET("/research-theses", app.ListDueResearchTheses)
		api.GET("/research-theses/:ticker", app.GetResearchThesis)
		api.GET("/research-theses/:ticker/sources", app.ListThesisSources)
		api.PUT("/research-theses/:ticker", app.SaveResearchThesis)
		api.GET("/in-app-notifications/unread-count", app.GetInAppNotificationUnreadCount)
		api.PATCH("/in-app-notifications/read-all", app.MarkAllInAppNotificationsRead)
		api.PATCH("/in-app-notifications/:id/read", app.MarkInAppNotificationRead)
		api.GET("/notification-batches", app.ListNotificationBatches)
		api.GET("/notification-batches/:id/items", app.ListNotificationBatchItems)
		api.POST("/notification-batches/:id/retry", app.RequeueNotificationBatch)
		api.POST("/notification-batches/requeue-failed", app.RequeueFailedNotificationBatches)

		api.GET("/system-health", app.ListHealth)
		api.GET("/system-health/summary", app.ListHealthSummary)
		api.GET("/operational-health", app.GetOperationalHealth)
		api.POST("/operational-health/notify", app.NotifyOperationalHealth)
		api.POST("/system/backups/verify", app.VerifyLatestSQLiteBackup)
		api.POST("/system/backups/recovery-check", app.CheckSQLiteRecoveryReadiness)
		api.POST("/system/databases/compact", app.CompactSQLiteDatabases)
		api.GET("/system/databases/latest-compaction", app.GetLatestSQLiteCompaction)
		api.GET("/exports/filings.csv", app.ExportFilingsCSV)
		api.GET("/exports/ipo-companies.csv", app.ExportIPOCompaniesCSV)
		api.GET("/exports/ipo-filings.csv", app.ExportIPORadarFilingsCSV)
		api.GET("/exports/watch-targets.csv", app.ExportTargetsCSV)
		api.GET("/exports/configs.json", app.ExportConfigsJSON)
		api.GET("/exports/backup.json", app.ExportBackupJSON)
	}

	configureWebApp(r, deps.WebDistDir)
	return r, nil
}

func newSECClient(runtimeConfig config.Config) *sec.HTTPClient {
	return sec.NewHTTPClientWithPolicy(
		runtimeConfig.SEC.BaseURL,
		runtimeConfig.SEC.UserAgent,
		time.Duration(runtimeConfig.SEC.TimeoutMS)*time.Millisecond,
		sec.RequestPolicy{
			RequestsPerSecond: runtimeConfig.SEC.RequestsPerSecond,
			MaxRetries:        runtimeConfig.SEC.MaxRetries,
		},
	)
}

func configureWebApp(r *gin.Engine, webDistDir string) {
	if strings.TrimSpace(webDistDir) == "" {
		webDistDir = strings.TrimSpace(os.Getenv("WEB_DIST_DIR"))
	}
	if strings.TrimSpace(webDistDir) == "" {
		webDistDir = "web/dist"
	}
	indexPath := filepath.Join(webDistDir, "index.html")
	if _, err := os.Stat(indexPath); err != nil {
		log.Printf("web app disabled: index file not found at %s: %v", indexPath, err)
		return
	}
	log.Printf("web app enabled: serving %s", webDistDir)

	serveIndex := func(c *gin.Context) {
		c.File(indexPath)
	}
	r.GET("/", serveIndex)
	r.HEAD("/", serveIndex)
	r.GET("/index.html", serveIndex)
	r.HEAD("/index.html", serveIndex)
	if _, err := os.Stat(filepath.Join(webDistDir, "assets")); err == nil {
		r.StaticFS("/assets", http.Dir(filepath.Join(webDistDir, "assets")))
	}

	r.NoRoute(func(c *gin.Context) {
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			c.Status(http.StatusNotFound)
			return
		}
		if c.Request.URL.Path == "/api" || strings.HasPrefix(c.Request.URL.Path, "/api/") || c.Request.URL.Path == "/healthz" {
			c.Status(http.StatusNotFound)
			return
		}
		requestPath := strings.TrimPrefix(filepath.Clean(c.Request.URL.Path), string(filepath.Separator))
		if requestPath != "." && requestPath != "" {
			filePath := filepath.Join(webDistDir, requestPath)
			if strings.HasPrefix(filePath, filepath.Clean(webDistDir)+string(filepath.Separator)) {
				if info, err := os.Stat(filePath); err == nil && !info.IsDir() {
					c.File(filePath)
					return
				}
			}
		}
		serveIndex(c)
	})
}

type telegramNotifier struct {
	configs *service.ConfigService
}

func (n telegramNotifier) Send(ctx context.Context, message telegram.Message) error {
	cfg, err := n.configs.Telegram(ctx)
	if err != nil {
		return err
	}
	notifier := telegram.NewHTTPNotifier(cfg.BotToken, cfg.ChatID, 10*time.Second)
	notifier.BaseURL = cfg.APIBaseURL
	return notifier.Send(ctx, message)
}
