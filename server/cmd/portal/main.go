package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"morde/server/internal/aio"
	"morde/server/internal/api"
	"morde/server/internal/app"
	"morde/server/internal/config"
	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/dshguardian"
	"morde/server/internal/gateway"
	"morde/server/internal/httpserver"
	"morde/server/internal/mcp"
	"morde/server/internal/model"
	"morde/server/internal/orchestrator"
	"morde/server/internal/storage"
	"morde/server/internal/storage/sitefs"
	"morde/server/internal/storage/workspacecurrent"
	"morde/server/internal/storage/workspacefs"
	"morde/server/internal/store/postgres"
	"morde/server/internal/tracing"
	"morde/server/internal/worker"
	"morde/server/migrations"
)

const defaultConfigPath = "/etc/cloudhost/portal.yaml"
const legacyPCPortalEnabledEnv = "CH_PORTAL_LEGACY_PC_ENABLED"
const taskModelRecoveryAutoEnv = "MORDE_TASK_MODEL_RECOVERY_AUTO"

var _ api.TaskRequirementConfirmationService = (*app.TaskService)(nil)
var _ api.TaskModelRecoveryRetryService = (*app.TaskService)(nil)

func parseLegacyPCPortalEnabled(value string, set bool) (bool, error) {
	if !set {
		return true, nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", legacyPCPortalEnabledEnv, err)
	}
	return enabled, nil
}

func parseTaskModelRecoveryAuto(value string, set bool) (bool, error) {
	if !set {
		return true, nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", taskModelRecoveryAutoEnv, err)
	}
	return enabled, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usageError()
	}
	switch args[0] {
	case "serve":
		path, err := parseConfigFlag("serve", args[1:], stderr)
		if err != nil {
			return err
		}
		return serve(ctx, path)
	case "migrate":
		if len(args) < 2 || (args[1] != "up" && args[1] != "status") {
			return fmt.Errorf("usage: portal migrate up|status [--config path]")
		}
		path, err := parseConfigFlag("migrate", args[2:], stderr)
		if err != nil {
			return err
		}
		return migrate(ctx, path, args[1], stdout)
	case "workspace":
		if len(args) < 2 {
			return fmt.Errorf("usage: portal workspace verify [--config path] | import-legacy --workspace id [--config path] | adopt-agent --owner id --workspace id")
		}
		switch args[1] {
		case "verify":
			path, err := parseConfigFlag("workspace verify", args[2:], stderr)
			if err != nil {
				return err
			}
			return verifyWorkspaceContent(ctx, path, stdout)
		case "import-legacy":
			workspaceID, path, err := parseWorkspaceImportFlags(args[2:], stderr)
			if err != nil {
				return err
			}
			return importLegacyWorkspace(ctx, path, workspaceID, stdout)
		case "adopt-agent":
			return adoptAgentWorkspace(ctx, args[2:], stderr, stdout)
		default:
			return fmt.Errorf("usage: portal workspace verify [--config path] | import-legacy --workspace id [--config path] | adopt-agent --owner id --workspace id")
		}
	default:
		return usageError()
	}
}

func usageError() error {
	return fmt.Errorf("usage: portal serve|migrate up|migrate status|workspace verify|workspace import-legacy|workspace adopt-agent")
}

func parseWorkspaceImportFlags(args []string, stderr io.Writer) (string, string, error) {
	flags := flag.NewFlagSet("workspace import-legacy", flag.ContinueOnError)
	flags.SetOutput(stderr)
	workspaceID := flags.String("workspace", "", "workspace ID whose legacy Docker volume should be imported")
	configPath := flags.String("config", defaultConfigPath, "path to portal.yaml")
	if err := flags.Parse(args); err != nil {
		return "", "", err
	}
	if flags.NArg() != 0 {
		return "", "", fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	if !domain.ValidWorkspaceID(*workspaceID) {
		return "", "", fmt.Errorf("--workspace must be a valid workspace ID")
	}
	return *workspaceID, *configPath, nil
}

func parseConfigFlag(name string, args []string, stderr io.Writer) (string, error) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", defaultConfigPath, "path to portal.yaml")
	if err := flags.Parse(args); err != nil {
		return "", err
	}
	if flags.NArg() != 0 {
		return "", fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	return *path, nil
}

func serve(ctx context.Context, configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	legacyPCPortalEnabled, err := parseLegacyPCPortalEnabled(os.LookupEnv(legacyPCPortalEnabledEnv))
	if err != nil {
		return err
	}
	taskModelRecoveryAutoEnabled, err := parseTaskModelRecoveryAuto(os.LookupEnv(taskModelRecoveryAutoEnv))
	if err != nil {
		return err
	}
	if configuredRoot := os.Getenv("CH_WORKSPACE_SYNC_DATA_ROOT_DIR"); configuredRoot != "" && configuredRoot != cfg.WorkspaceSyncNode.DataRoot {
		return fmt.Errorf("config.workspace_sync_node.data_root must match CH_WORKSPACE_SYNC_DATA_ROOT_DIR")
	}
	if configuredRoot := os.Getenv("CH_WORKSPACE_SYNC_CURRENT_FILES_DIR"); configuredRoot != "" && configuredRoot != cfg.WorkspaceSyncNode.WorkspaceRoot {
		return fmt.Errorf("config.workspace_sync_node.workspace_root must match CH_WORKSPACE_SYNC_CURRENT_FILES_DIR")
	}
	if cfg.WorkspaceSyncNode.Enabled {
		if err := storage.CheckWorkspaceSyncStorageIsolation(
			cfg.WorkspaceSyncNode.DataRoot, cfg.WorkspaceStorage.RootDir, cfg.WorkspaceSyncNode.WorkspaceRoot, cfg.Storage.DockerDataDir, cfg.SiteStorage.RootDir,
			cfg.WorkspaceSyncNode.StateRoot, cfg.WorkspaceSyncNode.RelayStateRoot, cfg.WorkspaceSyncNode.ProtectedStorageRoots,
		); err != nil {
			return fmt.Errorf("validate workspace sync filesystem isolation: %w", err)
		}
	} else if err := storage.CheckWorkspaceCurrentStorageIsolation(
		cfg.WorkspaceSyncNode.DataRoot, cfg.WorkspaceStorage.RootDir, cfg.WorkspaceSyncNode.WorkspaceRoot, cfg.Storage.DockerDataDir, cfg.SiteStorage.RootDir,
		cfg.WorkspaceSyncNode.ProtectedStorageRoots,
	); err != nil {
		return fmt.Errorf("validate Workspace current-filesystem isolation: %w", err)
	}
	if err := checkNetworkPolicies(ctx, cfg.Orchestrator.Profiles); err != nil {
		return err
	}
	logger, err := newLogger(cfg.Log)
	if err != nil {
		return err
	}
	defer func() { _ = logger.Sync() }()
	if err := requireLoopbackMetrics(cfg.Listen.Metrics); err != nil {
		return err
	}
	pool, err := openPool(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer pool.Close()
	currentVersion, migrationVersion, err := schemaVersions(ctx, pool)
	if err != nil {
		return err
	}
	if currentVersion != migrationVersion {
		return fmt.Errorf("database schema version %d does not match latest migration version %d; run portal migrate up", currentVersion, migrationVersion)
	}
	if err := postgres.CheckSchema(ctx, pool); err != nil {
		return err
	}
	correlatedLogs, err := tracing.NewPostgresCorrelatedLogStore(pool, logger)
	if err != nil {
		return fmt.Errorf("initialize correlated observability log store: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := correlatedLogs.Shutdown(shutdownCtx); err != nil {
			logger.Warn("shutdown correlated observability log store failed", zap.Error(err))
		}
	}()
	logger = logger.WithOptions(zap.WrapCore(func(core zapcore.Core) zapcore.Core {
		return tracing.NewCorrelatedLogCore(core, correlatedLogs)
	}))
	spanExporter, err := tracing.NewPostgresSpanExporterWithLogger(pool, logger)
	if err != nil {
		return fmt.Errorf("initialize observability span exporter: %w", err)
	}
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithBatcher(spanExporter,
			sdktrace.WithMaxQueueSize(512),
			sdktrace.WithMaxExportBatchSize(128),
			sdktrace.WithBatchTimeout(time.Second),
			sdktrace.WithExportTimeout(4*time.Second)),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "morde-portal"))),
	)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tracerProvider.Shutdown(shutdownCtx); err != nil {
			logger.Error("shutdown observability tracer provider failed", zap.Error(err))
		}
	}()
	retentionStop, retentionDone := startObservabilityRetention(ctx, spanExporter, correlatedLogs, logger)
	defer func() {
		retentionStop()
		<-retentionDone
	}()
	store := postgres.New(pool)
	serviceInstanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		return fmt.Errorf("load service instance identity: %w", err)
	}
	dataKey, err := readKey(cfg.Security.DataKeyFile)
	if err != nil {
		return fmt.Errorf("read security.data_key_file: %w", err)
	}
	sealer, err := app.NewSealer(dataKey)
	if err != nil {
		return err
	}
	turnGateService, err := app.NewConversationTurnGateService(store, sealer)
	if err != nil {
		return fmt.Errorf("initialize conversation Turn requests: %w", err)
	}
	if err := store.SetOperationResultSealer(sealer); err != nil {
		return fmt.Errorf("initialize operation result encryption: %w", err)
	}
	if err := store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		return fmt.Errorf("verify operation result encryption identity: %w", err)
	}
	if err := store.BackfillTaskAssistantOutputs(ctx); err != nil {
		return fmt.Errorf("protect historical Task assistant outputs: %w", err)
	}
	if err := app.EnsureInitialAdmin(ctx, store); err != nil {
		return fmt.Errorf("initialize administrator: %w", err)
	}
	workspaceBlocks, err := workspacefs.Open(cfg.WorkspaceStorage.RootDir)
	if err != nil {
		return fmt.Errorf("open workspace block storage: %w", err)
	}
	defer func() { _ = workspaceBlocks.Close() }()
	if err := reconcileWorkspaceBlockUsage(ctx, store, workspaceBlocks, cfg.WorkspaceStorage.MaxOwnerBytes); err != nil {
		return fmt.Errorf("reconcile workspace physical usage before serving: %w", err)
	}
	pendingImports, err := store.ListPendingWorkspaceLegacyVolumes(ctx)
	if err != nil {
		return fmt.Errorf("check legacy workspace imports: %w", err)
	}
	if len(pendingImports) > 0 {
		items := make([]string, 0, len(pendingImports))
		for _, pending := range pendingImports {
			item := pending.WorkspaceID
			if pending.ImportError != "" {
				item += " (needs cleanup: " + pending.ImportError + ")"
			}
			items = append(items, item)
		}
		return fmt.Errorf("legacy workspace volumes must be imported or cleaned up before serving (pending workspaces: %s); run portal workspace import-legacy --workspace <id>", strings.Join(items, ", "))
	}
	workspaceCurrent, err := workspacecurrent.Open(cfg.WorkspaceSyncNode.WorkspaceRoot)
	if err != nil {
		return fmt.Errorf("open Workspace current-file storage: %w", err)
	}
	defer func() { _ = workspaceCurrent.Close() }()
	workspaceSync, err := app.NewWorkspaceSyncServiceWithOptions(
		store, workspaceBlocks, workspace.MaxSyncManifestBytes, cfg.WorkspaceStorage.MaxOwnerBytes,
		app.WorkspaceSyncOptions{ProjectUploadEnabled: cfg.WorkspaceSyncNode.ProjectUploadEnabled,
			LiveDirectorySourceEnabled: cfg.WorkspaceSyncNode.AgentWorkspaceLiveDirectorySourceEnabled},
	)
	if err != nil {
		return err
	}
	if err := workspaceSync.SetWorkspaceCurrentMaterializer(func(ctx context.Context, ownerID, workspaceID string, revision int64,
		files []workspace.File, emptyDirectories []string, directories []workspace.Directory) error {
		return workspaceCurrent.Materialize(ctx, ownerID, workspaceID, revision, files, emptyDirectories, directories, workspaceBlocks)
	}); err != nil {
		return fmt.Errorf("configure Workspace current-file materializer: %w", err)
	}
	if err := workspaceSync.SetWorkspaceCurrentRevisionReader(workspaceCurrent.CurrentRevision); err != nil {
		return fmt.Errorf("configure Workspace current revision reader: %w", err)
	}
	if err := workspaceSync.SetWorkspaceCurrentManifestVerifier(workspaceCurrent.MatchesManifest); err != nil {
		return fmt.Errorf("configure Workspace current manifest verifier: %w", err)
	}
	if err := workspaceSync.SetWorkspaceCurrentDirectory(workspaceCurrent); err != nil {
		return fmt.Errorf("configure Workspace live directory: %w", err)
	}
	workspaceOwnershipTransfers, err := app.NewWorkspaceTransferService(store, cfg.WorkspaceStorage.MaxOwnerBytes)
	if err != nil {
		return fmt.Errorf("initialize Workspace ownership transfer service: %w", err)
	}
	if err := workspaceOwnershipTransfers.SetWorkspaceOwnershipTransferProjection(app.WorkspaceOwnershipTransferProjection{
		PrepareRecipient: workspaceSync.PrepareWorkspaceOwnershipTransferProjection,
		DiscardRecipient: func(ctx context.Context, transfer workspace.OwnershipTransfer) error {
			return workspaceCurrent.Delete(ctx, transfer.ToOwnerID, transfer.WorkspaceID)
		},
		RetireFormer: func(ctx context.Context, transfer workspace.OwnershipTransfer) error {
			return workspaceCurrent.Delete(ctx, transfer.FromOwnerID, transfer.WorkspaceID)
		},
	}); err != nil {
		return fmt.Errorf("configure Workspace ownership transfer projection: %w", err)
	}
	workspaceCapacity, err := storage.NewWorkspaceCapacity(cfg.WorkspaceStorage.RootDir, cfg.WorkspaceStorage.MinFreeBytes)
	if err != nil {
		return fmt.Errorf("initialize workspace storage capacity: %w", err)
	}
	siteArtifacts, err := sitefs.Open(cfg.SiteStorage.RootDir, cfg.SiteStorage.MaxReleaseBytes, cfg.SiteStorage.MinFreeBytes)
	if err != nil {
		return fmt.Errorf("open site artifact storage: %w", err)
	}
	defer func() { _ = siteArtifacts.Close() }()
	registry := prometheus.NewRegistry()
	clients := make(map[string]app.SandboxClient, len(cfg.Orchestrator.Profiles))
	for name, profile := range cfg.Orchestrator.Profiles {
		profile.Name = name
		clients[name] = orchestrator.NewClient(profile, &http.Client{Timeout: profile.RequestTimeout}, registry)
	}
	router := orchestrator.NewRouter(clients)
	templates, err := config.LoadTemplates(cfg.Templates.Dir, cfg.Orchestrator.Profiles)
	if err != nil {
		return err
	}
	if _, ok := templates[cfg.Templates.Default]; !ok {
		return fmt.Errorf("default template %q is not configured", cfg.Templates.Default)
	}
	modelClient, err := model.NewResponsesClient(cfg.Models.AllowedHosts, cfg.Models.ProxyURL)
	if err != nil {
		return fmt.Errorf("initialize model client: %w", err)
	}
	modelConnections, err := app.NewModelConnectionService(store, sealer, modelClient, cfg.Models.AllowedHosts)
	if err != nil {
		return fmt.Errorf("initialize model connections: %w", err)
	}
	projects, err := app.NewProjectService(store)
	if err != nil {
		return fmt.Errorf("initialize project service: %w", err)
	}
	projectMCPConnectors, err := app.NewProjectMCPConnectorService(store, projects)
	if err != nil {
		return fmt.Errorf("initialize project MCP connectors: %w", err)
	}
	projectRates := make([]project.RateSnapshot, 0, len(cfg.Models.ProjectRates))
	for _, rate := range cfg.Models.ProjectRates {
		projectRates = append(projectRates, rate.Snapshot())
	}
	configuredProjectRates, err := app.NewConfiguredProjectRates(projectRates)
	if err != nil {
		return fmt.Errorf("initialize project model rates: %w", err)
	}
	projectBudgets, err := app.NewProjectBudgetService(store, projects, configuredProjectRates)
	if err != nil {
		return fmt.Errorf("initialize project budget service: %w", err)
	}
	var connectorOAuthRedirect string
	if cfg.Domains.Scheme == "https" {
		connectorOAuthRedirect = "https://" + cfg.Domains.Portal + "/api/mcp/oauth/callback"
	}
	mcpConnectors, err := app.NewMCPConnectorServiceWithGitHubOAuth(store, sealer, connectorOAuthRedirect, app.GitHubMCPOAuthClient{
		ClientID: cfg.MCP.GitHubOAuthClientID, ClientSecret: cfg.MCP.GitHubOAuthClientSecret,
	})
	if err != nil {
		return fmt.Errorf("initialize MCP connectors: %w", err)
	}
	modelGateway, err := app.NewModelGatewayService(store, modelConnections, modelClient, projectBudgets)
	if err != nil {
		return fmt.Errorf("initialize model gateway: %w", err)
	}
	if err := modelGateway.SetInteractiveModelCallReserve(int32(cfg.Models.InteractiveModelCallReserve)); err != nil {
		return fmt.Errorf("configure interactive model call reserve: %w", err)
	}
	modelUsageMetrics, err := newModelUsageMetrics(registry)
	if err != nil {
		return err
	}
	modelGateway.SetModelUsageObserver(modelUsageMetrics.observe)
	if err := configureModelOutputBudgetStrategy(modelGateway, cfg.Models); err != nil {
		return fmt.Errorf("configure model output budget strategy: %w", err)
	}
	if cfg.Models.OutputBudgetShadow.Enabled {
		definition := modelOutputBudgetShadowStrategy(cfg.Models.OutputBudgetShadow)
		if err := modelGateway.SetModelOutputBudgetShadow(definition, cfg.Models.OutputBudgetShadow.SampleRate); err != nil {
			return fmt.Errorf("configure model output budget shadow: %w", err)
		}
		shadowMetrics, err := newModelBudgetShadowMetrics(registry)
		if err != nil {
			return err
		}
		modelGateway.SetModelOutputBudgetShadowObserver(func(value app.ModelOutputBudgetShadowObservation) {
			shadowMetrics.observe(value)
			span := trace.SpanFromContext(value.Context)
			if !span.IsRecording() {
				return
			}
			attributes := []attribute.KeyValue{attribute.String("morde.budget.stage", value.Stage)}
			if value.Phase == "plan" {
				attributes = append(attributes,
					attribute.String("morde.budget.route_fingerprint", value.RouteFingerprint),
					attribute.String("morde.budget.strategy_version", value.StrategyVersion),
					attribute.String("morde.budget.outcome", value.Outcome),
					attribute.String("morde.budget.block_reason", value.BlockReason),
					attribute.StringSlice("morde.budget.limiting_dimensions", value.LimitingDimensions),
					attribute.Int64("morde.budget.goal_tokens", value.GoalTokens),
					attribute.Int64("morde.budget.minimum_tokens", value.MinimumTokens),
					attribute.Int64("morde.budget.safe_tokens", value.SafeTokens),
					attribute.Int64("morde.budget.send_tokens", value.SendTokens),
					attribute.Int64("morde.budget.current_output_cap", value.CurrentOutputCap))
			} else {
				attributes = append(attributes,
					attribute.Bool("morde.budget.usage_known", value.UsageKnown),
					attribute.Int64("morde.budget.actual_output_tokens", value.ActualOutputTokens),
					attribute.String("morde.budget.stop_reason", value.StopReason),
					attribute.String("morde.budget.failure_class", value.FailureClass))
			}
			span.AddEvent("model_budget_shadow_"+value.Phase, trace.WithTimestamp(value.CapturedAt), trace.WithAttributes(attributes...))
		})
	}
	modelGateway.SetGPT6LunaMaxReasoning(cfg.Models.GPT6LunaMaxReasoning)
	if err := modelGateway.SetModelResponseSealer(sealer); err != nil {
		return fmt.Errorf("initialize model response encryption: %w", err)
	}
	modelUsageAdmin, err := app.NewModelUsageAdminService(store)
	if err != nil {
		return fmt.Errorf("initialize model usage admin: %w", err)
	}
	blindEvaluations, err := app.NewBlindEvaluationService(store)
	if err != nil {
		return fmt.Errorf("initialize blind evaluations: %w", err)
	}
	adminConsole, err := app.NewAdminConsoleService(store)
	if err != nil {
		return fmt.Errorf("initialize admin console: %w", err)
	}
	adminControls, err := app.NewAdminControlsService(store)
	if err != nil {
		return fmt.Errorf("initialize admin controls: %w", err)
	}
	adminOperations, err := app.NewAdminOperationsService(store)
	if err != nil {
		return fmt.Errorf("initialize admin operations: %w", err)
	}
	adminModelBudgetDefaults, err := app.NewAdminModelBudgetDefaultService(store)
	if err != nil {
		return fmt.Errorf("initialize admin model budget defaults: %w", err)
	}
	adminModelDefaults, err := app.NewAdminModelDefaultService(store)
	if err != nil {
		return fmt.Errorf("initialize admin model defaults: %w", err)
	}
	recordConsents, err := app.NewRecordConsentService(store)
	if err != nil {
		return fmt.Errorf("initialize record consents: %w", err)
	}
	recordAccess, err := app.NewRecordAccessService(store)
	if err != nil {
		return fmt.Errorf("initialize record access: %w", err)
	}
	recordCapture, err := app.NewRecordCaptureService(store)
	if err != nil {
		return fmt.Errorf("initialize record capture: %w", err)
	}
	adminQualityActivity, err := app.NewAdminQualityActivityService(store)
	if err != nil {
		return fmt.Errorf("initialize admin quality and activity: %w", err)
	}
	aioClient := aio.New(nil)
	volumes, err := newVolumeDeleter(cfg.Storage)
	if err != nil {
		return err
	}
	hostUsageService, err := app.NewHostUsageService(store, store, volumes, projects, cfg.Instance, nil)
	if err != nil {
		return fmt.Errorf("initialize Host usage service: %w", err)
	}
	workspaceVolumes, err := app.NewWorkspaceVolumeService(store, volumes, serviceInstanceID)
	if err != nil {
		return fmt.Errorf("initialize Workspace volume service: %w", err)
	}
	agentWorkspacePaths := agentWorkspaceHostPathResolver{
		store: store, current: workspaceCurrent, hostMountEnabled: cfg.WorkspaceSyncNode.AgentWorkspaceHostMountEnabled,
	}
	if err := workspaceVolumes.SetAgentWorkspaceHostPathResolver(agentWorkspacePaths); err != nil {
		return fmt.Errorf("configure Agent Workspace Host mount: %w", err)
	}
	workspaceCopies, err := app.NewWorkspaceCopyService(store, workspaceSync, workspaceBlocks, volumes, volumes,
		serviceInstanceID, cfg.WorkspaceStorage.MaxOwnerBytes, cfg.WorkspaceStorage.MaxWorkspaceBytes)
	if err != nil {
		return fmt.Errorf("initialize Workspace copy service: %w", err)
	}
	if err := workspaceCopies.SetCurrentMaterializer(func(ctx context.Context, ownerID, workspaceID string, revision int64,
		files []workspace.File, emptyDirectories []string, directories []workspace.Directory) error {
		return workspaceCurrent.Materialize(ctx, ownerID, workspaceID, revision, files, emptyDirectories, directories, workspaceBlocks)
	}); err != nil {
		return fmt.Errorf("configure Workspace copy materializer: %w", err)
	}
	workspaceShares, err := app.NewWorkspaceShareService(store, workspaceCopies)
	if err != nil {
		return fmt.Errorf("initialize Workspace share service: %w", err)
	}
	auditService, err := app.NewAuditService(store)
	if err != nil {
		return err
	}
	auditFailures, err := registerCounter(registry, prometheus.CounterOpts{
		Name: "cloudhost_audit_write_failures_total", Help: "Audit write failures.",
	})
	if err != nil {
		return err
	}
	countedAudit := countedAuditWriter{writer: auditService, failures: auditFailures}
	readyMetric, err := registerHistogram(registry, prometheus.HistogramOpts{
		Name: "cloudhost_host_ready_duration_seconds", Help: "Host readiness duration.",
	}, "result")
	if err != nil {
		return err
	}
	queue := worker.NewCreateQueue()
	runtime, err := app.NewRuntime(store, router, sealer, cfg.Gateway.UpstreamCacheTTL)
	if err != nil {
		return err
	}
	runtimeControl, err := app.NewRuntimeControl(store, router, sealer)
	if err != nil {
		return err
	}
	workspaces, err := app.NewWorkspaceService(
		store, workspaceBlocks, workspaceCurrent, workspaceCapacity, countedAudit,
		cfg.WorkspaceStorage.MaxWorkspaceBytes,
	)
	if err != nil {
		return err
	}
	if err := workspaces.SetWorkspaceCurrentInitializer(workspaceSync.InitializeWorkspaceCurrent); err != nil {
		return fmt.Errorf("configure Workspace current initializer: %w", err)
	}
	if err := workspaces.SetHostWorkspaceVolumes(workspaceVolumes); err != nil {
		return fmt.Errorf("configure Host workspace deletion: %w", err)
	}
	resolveAgentWorkspacePath := func(ctx context.Context, ownerID string) (string, error) {
		value, err := workspaces.EnsureAgentWorkspace(ctx, ownerID)
		if err != nil {
			return "", err
		}
		return workspaceCurrent.WorkspacePath(ownerID, value.ID)
	}
	agentWorkspaceFiles, err := app.NewAgentWorkspaceFilesService(workspaces, workspaceCurrent)
	if err != nil {
		return fmt.Errorf("initialize Agent Workspace file service: %w", err)
	}
	hosts, err := app.NewHostService(app.HostServiceOptions{
		Hosts: store, Users: store, Workspaces: store, DefaultWorkspaces: workspaces,
		HostWorkspaceDeleter: workspaces, WorkspaceVolumes: workspaceVolumes, Tokens: store,
		Sandboxes: router, Probe: aioClient, Runtime: runtimeControl, Audit: auditService, CreateLocks: store, Sealer: sealer, Volumes: volumes, DiskCapacity: volumes,
		Templates: templates, DefaultTemplateID: cfg.Templates.Default, Capacity: app.Capacity{CPUMilli: cfg.Capacity.CPUMilli, MemMiB: cfg.Capacity.MemMiB},
		Instance: cfg.Instance, Scheme: cfg.Domains.Scheme, PortalURL: cfg.Domains.Scheme + "://" + cfg.Domains.Portal,
		RuntimePortalURL: cfg.Hosts.RuntimePortalURL, HostSuffix: cfg.Domains.HostSuffix,
		TicketTTL: cfg.Security.TicketTTL, ReadyTimeout: cfg.Hosts.ReadyTimeout,
		ReadyPollInterval: cfg.Hosts.ReadyPollInterval, NotifyCreate: queue.Notify,
		ObserveHostReady: func(result string, duration time.Duration) {
			readyMetric.WithLabelValues(result).Observe(duration.Seconds())
		},
		CountAuditFailure: auditFailures.Inc, Logger: logger,
	})
	if err != nil {
		return err
	}
	hostCopies := app.NewHostCopyService()
	adminHostResources, err := app.NewAdminHostResourcesService(store, app.Capacity{CPUMilli: cfg.Capacity.CPUMilli, MemMiB: cfg.Capacity.MemMiB}, router)
	if err != nil {
		return err
	}
	hostSharing, err := app.NewHostSharingService(store, store, store, store, auditService,
		cfg.Domains.Scheme, cfg.Domains.HostSuffix, cfg.Security.TicketTTL, logger, auditFailures.Inc)
	if err != nil {
		return fmt.Errorf("initialize Host sharing: %w", err)
	}
	mcpHosts, err := app.NewMCPComputerHostAuthorizer(store, store, hostSharing)
	if err != nil {
		return fmt.Errorf("initialize MCP Host authorization: %w", err)
	}
	var workspaceSyncNodeEnsurer app.WorkspaceSyncNodeEnsurer
	var workspaceSyncNodeOwnerReconciler app.WorkspaceSyncNodeOwnerReconciler
	var workspaceSyncNodeProvisioner *worker.WorkspaceSyncNodeProvisioner
	if cfg.WorkspaceSyncNode.Enabled {
		quotaService, err := app.NewWorkspaceSyncQuotaService(workspaceSync, workspaceCurrent, workspaceCapacity)
		if err != nil {
			return fmt.Errorf("initialize Workspace sync quota service: %w", err)
		}
		quotaSockets, err := worker.NewWorkspaceSyncNodeQuotaSockets(cfg.WorkspaceSyncNode.QuotaSocketRoot, quotaService)
		if err != nil {
			return fmt.Errorf("initialize Workspace sync quota sockets: %w", err)
		}
		defer func() { _ = quotaSockets.Close() }()
		dockerSocket, err := workspaceSyncDockerSocketPath(cfg.Storage.DockerHost)
		if err != nil {
			return err
		}
		nodeSupervisor, err := worker.NewDockerWorkspaceSyncNodeSupervisor(worker.DockerWorkspaceSyncNodeSupervisorOptions{
			ImageDigest: cfg.WorkspaceSyncNode.ImageDigest, RelayImageDigest: cfg.WorkspaceSyncNode.RelayImageDigest,
			RelayPublicAddress: cfg.WorkspaceSyncNode.RelayPublicAddress, RelayBindAddress: cfg.WorkspaceSyncNode.RelayBindAddress,
			RelayToken:   cfg.WorkspaceSyncNode.RelayToken,
			DockerSocket: dockerSocket, RelayStateRoot: cfg.WorkspaceSyncNode.RelayStateRoot, StateRoot: cfg.WorkspaceSyncNode.StateRoot,
			WorkspaceRoot: cfg.WorkspaceSyncNode.WorkspaceRoot, QuotaSocketRoot: cfg.WorkspaceSyncNode.QuotaSocketRoot,
			RelayContainerName: cfg.WorkspaceSyncNode.RelayContainerName,
			Resources:          worker.DockerWorkspaceSyncNodeResourceLimits{MemoryBytes: 256 << 20, NanoCPUs: 250_000_000, PIDsLimit: 64},
		})
		if err != nil {
			return fmt.Errorf("initialize Workspace sync node supervisor: %w", err)
		}
		startGuard := worker.WorkspaceSyncNodeStartGuardFunc(func(ctx context.Context, ownerID string) error {
			owners, err := workspaceSync.ListActiveWorkspaceSyncReceiveOwners(ctx)
			if err != nil {
				return err
			}
			for _, activeOwner := range owners {
				if activeOwner == ownerID {
					return domain.NewError(domain.CodeWorkspaceBusy, "Workspace has an unresolved file receive")
				}
			}
			return nil
		})
		workspaceSyncNodeProvisioner, err = worker.NewWorkspaceSyncNodeProvisioner(worker.WorkspaceSyncNodeProvisionerOptions{
			Supervisor: nodeSupervisor, Store: store, RelayGate: worker.NewCommandWorkspaceSyncRelayGate(),
			QuotaSockets: quotaSockets, StartGuard: startGuard, DataKey: dataKey,
		})
		if err != nil {
			return fmt.Errorf("initialize Workspace sync node provisioner: %w", err)
		}
		if err := workspaceSyncNodeProvisioner.StopAllWorkspaceSyncNodesForStartup(ctx); err != nil {
			return fmt.Errorf("stop Workspace sync nodes before startup recovery: %w", err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = workspaceSyncNodeProvisioner.StopAllWorkspaceSyncNodesForStartup(stopCtx)
		}()
		workspaceSyncNodeEnsurer = workspaceSyncNodeProvisioner
		workspaceSyncNodeOwnerReconciler = workspaceSyncNodeProvisioner
		if err := workspaceSync.SetWorkspaceSyncNodeObserver(workspaceSyncNodeProvisioner); err != nil {
			return fmt.Errorf("configure Workspace sync node observer: %w", err)
		}
	}
	hubService, err := app.NewHubService(store)
	if err != nil {
		return err
	}
	defer hubService.Close()
	codexService, err := app.NewCodexService(store)
	if err != nil {
		return fmt.Errorf("initialize Codex mirror service: %w", err)
	}
	credentials, err := app.NewCredentialServiceWithHub(store, store, store, countedAudit, app.CredentialOptions{
		SessionTTL: cfg.Security.SessionTTL, TicketTTL: cfg.Security.TicketTTL,
		LoginLimit: loginLimit(cfg.Security.LoginRateLimit), LoginWindow: time.Minute,
	}, hosts, hubService, workspaceSyncNodeOwnerReconciler)
	if err != nil {
		return err
	}
	tasks, err := app.NewTaskService(store, credentials, modelConnections, projects)
	if err != nil {
		return fmt.Errorf("initialize task service: %w", err)
	}
	taskCandidateObservations, err := app.NewTaskCandidateObservationService(store)
	if err != nil {
		return fmt.Errorf("initialize Task candidate observation service: %w", err)
	}
	if err := tasks.SetTaskStepDetailSealer(sealer); err != nil {
		return fmt.Errorf("configure task step detail encryption: %w", err)
	}
	if err := tasks.SetTaskAgentActivitySealer(sealer); err != nil {
		return fmt.Errorf("configure task Agent activity checkpoint encryption: %w", err)
	}
	if err := tasks.SetTaskArtifactReader(workspaceSync); err != nil {
		return fmt.Errorf("configure task artifact downloads: %w", err)
	}
	schedules, err := app.NewScheduleService(store, credentials, modelConnections)
	if err != nil {
		return fmt.Errorf("initialize schedule service: %w", err)
	}
	eventTriggers, err := app.NewEventTriggerService(store, sealer)
	if err != nil {
		return fmt.Errorf("initialize event trigger service: %w", err)
	}
	eventTriggerDeliveries, err := app.NewEventTriggerDeliveryService(store, sealer, app.DefaultEventTriggerDeliveryPolicy())
	if err != nil {
		return fmt.Errorf("initialize event trigger delivery service: %w", err)
	}
	taskWaitEventIngress, err := app.NewTaskWaitEventIngress(eventTriggers, store)
	if err != nil {
		return fmt.Errorf("initialize Task wait event ingress: %w", err)
	}
	eventTriggerDeliveryDispatcher, err := app.NewEventTriggerDeliveryDispatcher(store, taskWaitEventIngress)
	if err != nil {
		return fmt.Errorf("initialize event trigger delivery dispatcher: %w", err)
	}
	if err := eventTriggerDeliveryDispatcher.SetTaskSubmitter(tasks); err != nil {
		return fmt.Errorf("configure event trigger Task submission: %w", err)
	}
	if err := eventTriggerDeliveryDispatcher.SetPostOnlyWriter(eventTriggerDeliveries); err != nil {
		return fmt.Errorf("configure event trigger post_only delivery: %w", err)
	}
	conversations, err := app.NewConversationService(store, credentials)
	if err != nil {
		return fmt.Errorf("initialize conversation service: %w", err)
	}
	var builtinSearch *builtinSearchToolClient
	if cfg.CloudDSH.BuiltinSearch.Enabled {
		builtinSearch, err = newBuiltinSearchToolClient(cfg.CloudDSH.BuiltinSearch)
		if err != nil {
			return fmt.Errorf("configure built-in search: %w", err)
		}
	}
	monitorAuthorization, err := app.NewMonitorAuthorizationService(conversations, store, hosts, workspaces)
	if err != nil {
		return fmt.Errorf("initialize monitor authorization: %w", err)
	}
	monitors, err := app.NewMonitorService(store, monitorAuthorization, app.MonitorOptions{})
	if err != nil {
		return fmt.Errorf("initialize monitor service: %w", err)
	}
	monitorResourceProbe, err := app.NewMonitorResourceProbe(app.MonitorResourceProbeOptions{
		Hosts: hosts, Workspaces: workspaces, CurrentDirectory: workspaceCurrent, WebReader: builtinSearch,
	})
	if err != nil {
		return fmt.Errorf("initialize monitor resource probe: %w", err)
	}
	if err := monitors.SetFileBaselineProvider(monitorResourceProbe); err != nil {
		return fmt.Errorf("configure monitor file baseline capture: %w", err)
	}
	taskMonitorProbe, err := app.NewTaskMonitorProbe(store)
	if err != nil {
		return fmt.Errorf("initialize Task monitor probe: %w", err)
	}
	executionAdapters := cloudDSHAdaptersForRuntime(cfg.CloudDSH.Enabled, tasks, schedules, schedules)
	projectConversations, err := app.NewProjectConversationService(store, projects, projectConversationTaskAppender{tasks: executionAdapters.tasks})
	if err != nil {
		return fmt.Errorf("initialize project conversation service: %w", err)
	}
	projectWorkItems, err := app.NewProjectWorkItemService(store, projects, projectWorkItemTaskLinkAuthorizer{tasks: tasks},
		projectWorkItemDeliveryAuthorizer{tasks: tasks, projects: projects, savedProof: store})
	if err != nil {
		return fmt.Errorf("initialize project work item service: %w", err)
	}
	adminWorkspaces, err := app.NewAdminWorkspaceService(store)
	if err != nil {
		return err
	}
	if err := workspaceSync.ReconcilePendingWorkspaceCurrentMaterializations(ctx); err != nil {
		return fmt.Errorf("reconcile Workspace current-file materializations before serving: %w", err)
	}
	users, err := app.NewUserServiceWithHub(store, store, hubService, workspaceSyncNodeOwnerReconciler)
	if err != nil {
		return err
	}
	workspaceSyncDevices, err := app.NewWorkspaceSyncDeviceService(store, workspaceSyncNodeEnsurer)
	if err != nil {
		return err
	}
	siteService, err := app.NewSiteService(store, store, workspaceBlocks, siteArtifacts, cfg.SiteStorage.MaxReleaseBytes, cfg.SiteStorage.MaxOwnerBytes)
	if err != nil {
		return fmt.Errorf("initialize Site service: %w", err)
	}
	hostReplicas, err := app.NewHostReplicaService(store, store, store, sealer)
	if err != nil {
		return err
	}
	tokens, err := app.NewTokenService(store, countedAudit, 30*24*time.Hour, 365*24*time.Hour)
	if err != nil {
		return err
	}
	clientLogin, err := app.NewClientLoginService(store, credentials, workspaceSyncNodeOwnerReconciler, hubService)
	if err != nil {
		return err
	}
	deviceService, err := app.NewDeviceService(clientLogin, store, hubService)
	if err != nil {
		return err
	}
	personalDataService, err := app.NewPersonalMutationService(store)
	if err != nil {
		return err
	}
	taskExperienceShadow := app.NewTaskExperienceShadow(tasks, store, true)
	if err := personalDataService.SetTaskExperienceSkillSourceVerifier(taskExperienceShadow); err != nil {
		return err
	}
	taskExperienceCandidates, err := app.NewTaskExperienceSkillCandidateService(tasks, taskExperienceShadow, personalDataService)
	if err != nil {
		return err
	}
	goalService, err := app.NewGoalService(personalDataService, store)
	if err != nil {
		return fmt.Errorf("initialize goal service: %w", err)
	}
	personalSyncService, err := app.NewPersonalSyncService(store, dataKey)
	if err != nil {
		return err
	}
	personalDataQuotaService, err := app.NewPersonalDataQuotaService(store)
	if err != nil {
		return fmt.Errorf("initialize personal data quota service: %w", err)
	}
	personalDataQuotaUserService, err := app.NewPersonalDataQuotaUserService(store)
	if err != nil {
		return fmt.Errorf("initialize personal data quota user service: %w", err)
	}
	personalAttachmentService, err := app.NewPersonalAttachmentService(store, personalDataQuotaService)
	if err != nil {
		return fmt.Errorf("initialize personal attachment service: %w", err)
	}
	skillImportService, err := app.NewSkillImportService(store, personalAttachmentService, sealer)
	if err != nil {
		return fmt.Errorf("initialize personal skill import service: %w", err)
	}
	vaultService, err := app.NewVaultService(store, sealer, store)
	if err != nil {
		return fmt.Errorf("initialize personal secret vault service: %w", err)
	}
	projectConversationAttachments, err := app.NewProjectConversationAttachmentService(store)
	if err != nil {
		return fmt.Errorf("initialize project conversation attachment service: %w", err)
	}
	personalHistoryImportService, err := app.NewPersonalHistoryImportService(store)
	if err != nil {
		return fmt.Errorf("initialize personal history import service: %w", err)
	}
	notificationService, err := app.NewNotificationService(store)
	if err != nil {
		return err
	}
	var iosPushService *app.IOSPushService
	if cfg.IOSPush.Enabled {
		adapter, err := newIOSPushProvider(cfg.IOSPush, registry)
		if err != nil {
			return err
		}
		iosPushService, err = app.NewIOSPushService(store, sealer, adapter, cfg.IOSPush.Environment, serviceInstanceID)
		if err != nil {
			return fmt.Errorf("initialize iOS push service: %w", err)
		}
	}

	onboardingService, err := app.NewOnboardingService(store, hosts, modelConnections, cfg.Templates.Default)
	if err != nil {
		return fmt.Errorf("initialize onboarding service: %w", err)
	}
	controlService, err := app.NewControlService(store, credentials, store, store, store, runtimeControl, auditService, store)
	if err != nil {
		return err
	}
	workerSuffix, err := domain.NewOperationID()
	if err != nil {
		return fmt.Errorf("generate task worker identity: %w", err)
	}
	monitorWorker, err := worker.NewMonitorWorker(worker.MonitorWorkerOptions{
		Service: monitors, TaskProbe: taskMonitorProbe, ResourceProbe: monitorResourceProbe, WorkerID: workerSuffix + "-monitor",
		PollInterval: time.Second, BatchSize: 50, Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("initialize monitor worker: %w", err)
	}
	monitorWaitIngress, err := app.NewTaskWaitEventIngress(store, store)
	if err != nil {
		return fmt.Errorf("initialize monitor Task wait ingress: %w", err)
	}
	monitorActionDispatcher, err := app.NewMonitorActionDispatcher(app.MonitorActionDispatcherOptions{
		Monitors: monitors, Store: store, Authorizer: monitorAuthorization, WaitIngress: monitorWaitIngress,
	})
	if err != nil {
		return fmt.Errorf("initialize monitor action dispatcher: %w", err)
	}
	monitorActionWorker, err := worker.NewMonitorActionWorker(worker.MonitorActionWorkerOptions{
		Service: monitorActionDispatcher, WorkerID: workerSuffix + "-monitor-action",
		PollInterval: time.Second, BatchSize: 50, Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("initialize monitor action worker: %w", err)
	}
	eventTriggerDeliveryWorker, err := worker.NewEventTriggerDeliveryWorker(worker.EventTriggerDeliveryWorkerOptions{
		Service: eventTriggerDeliveries, Dispatcher: eventTriggerDeliveryDispatcher,
		WorkerID: workerSuffix + "-webhook", PollInterval: time.Second, BatchSize: 50, Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("initialize event trigger delivery worker: %w", err)
	}
	recordWorker, err := worker.NewRecordCaptureWorker(worker.RecordCaptureWorkerOptions{
		Capture: recordCapture, Access: recordAccess, WorkerID: workerSuffix + "-record",
		PollInterval: time.Second, BatchSize: 50, Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("initialize record worker: %w", err)
	}
	resultWorker, err := worker.NewConversationResultReviewWorker(store, 100*time.Millisecond, logger)
	if err != nil {
		return fmt.Errorf("initialize conversation result worker: %w", err)
	}
	conversationChanges := app.NewConversationChanges()
	var executionControlService api.ExecutionControlService
	var taskWorker *worker.TaskWorker
	var routeWorker *worker.ConversationRouteWorker
	var taskValidationReviewWorker *worker.TaskValidationReviewWorker
	var taskTerminalDeliveryWorker *worker.TaskTerminalDeliveryWorker
	var taskAgentStopReconciler worker.TaskAgentStopReconciler
	var checkpoints *app.AgentCheckpointService
	if cfg.CloudDSH.Enabled {
		executionControlService, err = app.NewExecutionControlService(store, countedAudit)
		if err != nil {
			return err
		}
		cloudDSHWorkers, workerErr := newCloudDSHTaskWorker(cfg.CloudDSH, store, tasks, credentials, runtimeControl, workspaceSync, resolveAgentWorkspacePath,
			modelGateway, sealer, mcpConnectors, recordCapture, personalDataService, personalSyncService,
			personalAttachmentService, skillImportService, goalService, schedules, monitors, projects,
			hubService, builtinSearch, workerSuffix, serviceInstanceID, dataKey, tracerProvider, taskModelRecoveryAutoEnabled,
			cfg.Models.OutputBudgetAdmissionEnabled, logger, registry)
		if workerErr != nil {
			return fmt.Errorf("initialize cloud dsh task worker: %w", workerErr)
		}
		taskWorker = cloudDSHWorkers.taskWorker
		taskAgentStopReconciler = cloudDSHWorkers.accountRuntimes
		checkpoints = cloudDSHWorkers.checkpoints
		coordinatorCheckpoints, err := app.NewConversationCoordinatorCheckpointService(store, sealer)
		if err != nil {
			return err
		}
		mainAgentCheckpoints, err := app.NewConversationMainAgentCheckpointService(store, sealer)
		if err != nil {
			return err
		}
		mainAgentReplyStages, err := app.NewMainAgentReplyStageService(store, sealer)
		if err != nil {
			return err
		}
		mainTaskLookup, err := app.NewCloudDSHMainConversationTasks(tasks, store, store, sealer)
		if err != nil {
			return fmt.Errorf("initialize main Agent Task discovery: %w", err)
		}
		mainTaskCreation, err := app.NewMainConversationCreateTask(store)
		if err != nil {
			return fmt.Errorf("initialize main Agent Task handoff: %w", err)
		}
		askUserTool, err := app.NewMainConversationAskUserTool(turnGateService)
		if err != nil {
			return fmt.Errorf("initialize main Agent clarification tool: %w", err)
		}
		mainTools := app.MainConversationBuiltinWebTools(cloudDSHWorkers.tools)
		mainTools = append(mainTools, mainTaskLookup, mainTaskCreation, askUserTool)
		mainToolBroker, err := app.NewMainConversationToolBroker(store, sealer, mainTools...)
		if err != nil {
			return fmt.Errorf("initialize main Agent tool broker: %w", err)
		}
		coordinator, err := worker.NewCloudDSHConversationCoordinator(worker.CloudDSHConversationCoordinatorOptions{
			AccountRuntimes: cloudDSHWorkers.accountRuntimes, Models: modelGateway, Checkpoints: coordinatorCheckpoints,
			MainAgentCheckpoints: mainAgentCheckpoints, MainAgentReplyStages: mainAgentReplyStages,
			MainConversationTools: mainToolBroker, ConversationTurnGates: turnGateService, SummaryStore: store,
		})
		if err != nil {
			return err
		}
		routeWorker, err = worker.NewConversationRouteWorker(worker.ConversationRouteWorkerOptions{
			Queue: store, Actions: store, Models: coordinator, WorkerID: workerSuffix + "-route",
			SummaryStore: store, SummaryInputs: store, SummarySealer: sealer,
			LeaseDuration: 2 * time.Minute, PollInterval: 500 * time.Millisecond,
			MaxConcurrent: cfg.CloudDSH.MaxConcurrentRoutes, Logger: logger, Metrics: registry,
			ObservabilityContext: store, TracerProvider: tracerProvider, Changes: conversationChanges,
		})
		if err != nil {
			return fmt.Errorf("initialize conversation routing worker: %w", err)
		}
		validationWorkspaceReader, err := app.NewRuntimeTaskValidationFinalWorkspaceSnapshotReader(runtimeControl)
		if err != nil {
			return fmt.Errorf("initialize Task validation Workspace snapshot reader: %w", err)
		}
		taskValidationReviewWorker, err = worker.NewTaskValidationReviewWorker(worker.TaskValidationReviewWorkerOptions{
			Queue: store, Snapshots: tasks, FinalWorkspaceSnapshots: validationWorkspaceReader,
			AccountRuntime: cloudDSHWorkers.accountRuntimes, Models: modelGateway,
			WorkerID: workerSuffix + "-review", LeaseDuration: 5 * time.Minute, PollInterval: 500 * time.Millisecond,
			MaxConcurrent: cfg.CloudDSH.MaxConcurrentRoutes, Logger: logger,
		})
		if err != nil {
			return fmt.Errorf("initialize Task validation review worker: %w", err)
		}
		taskTerminalDeliveryWorker, err = worker.NewTaskTerminalDeliveryWorker(worker.TaskTerminalDeliveryWorkerOptions{
			Store: store, ObservabilityContext: store, TracerProvider: tracerProvider,
			Models: modelGateway, ReplySealer: sealer, WorkerID: workerSuffix + "-terminal-delivery",
			LeaseDuration: 30 * time.Second, PollInterval: 500 * time.Millisecond, Logger: logger, Metrics: registry,
		})
		if err != nil {
			return fmt.Errorf("initialize Task terminal delivery worker: %w", err)
		}
	}
	mcpRuntimeTools, err := app.NewMCPRuntimeToolExecutor(store, mcpHosts, credentials, store, runtimeControl)
	if err != nil {
		return err
	}
	taskStopWorker, err := worker.NewTaskStopWorker(worker.TaskStopWorkerOptions{
		Store: store, Executor: runtimeControl, WorkerID: workerSuffix + "-stop",
		LeaseDuration: 30 * time.Second, PollInterval: 500 * time.Millisecond,
		OperationTimeout: 10 * time.Second, RetryAfter: time.Second, MCPRuntimeStopper: mcpRuntimeTools,
		TaskAgentStopper: taskAgentStopReconciler, Logger: logger,
	})
	if err != nil {
		return err
	}
	mcpHandler, err := mcp.New(mcp.Deps{
		Config: cfg.MCP, Domains: cfg.Domains, Hosts: hosts, Applications: mcpRuntimeTools, RuntimeTools: mcpRuntimeTools,
		Auth: credentials, Audit: auditService, Logger: logger, Metrics: registry,
		PreviewPortMin: cfg.Gateway.PreviewPortMin, PreviewPortDeny: cfg.Gateway.PreviewPortDeny,
	})
	if err != nil {
		return err
	}
	embedTicketExchanger, ok := hostSharing.(app.HostEmbedTicketExchanger)
	if !ok {
		return fmt.Errorf("host embed ticket exchange is unavailable")
	}
	gatewayHandler, err := gateway.New(gateway.Deps{
		Config: cfg.Gateway, Domains: cfg.Domains, Security: cfg.Security,
		Hosts: hosts, HostSharing: hostSharing, HostEmbedTickets: embedTicketExchanger, ServiceInstanceID: serviceInstanceID,
		WorkspaceFiles: workspaceSync, TaskObservation: tasks, Control: controlService, Runtime: runtime, ActivityLeases: store, InputPermits: store,
		TerminalSessions: store, TerminalAIO: aioClient, Auth: credentials, Audit: auditService,
		Logger: logger, Metrics: registry, TracerProvider: tracerProvider,
	})
	if err != nil {
		return err
	}
	admin := adminAdapter{users: users, audit: auditService, capacity: hosts, workspaceSyncReconciler: workspaceSyncNodeOwnerReconciler}
	conversationResultReadReceipts, err := app.NewConversationResultReadReceiptService(store)
	if err != nil {
		return fmt.Errorf("initialize conversation result read receipts: %w", err)
	}
	conversationResultConfirmations, err := app.NewConversationResultConfirmationService(store)
	if err != nil {
		return fmt.Errorf("initialize conversation result confirmations: %w", err)
	}
	apiHandler, err := api.New(api.Deps{
		Hosts: hosts, HostSharing: hostSharing, HostReplicas: hostReplicas, HostUsage: hostUsageService, TLSAuthorizer: hosts, Verifier: credentials, Auth: authAdapter{service: credentials, users: users},
		WorkspaceOps: workspaces, AgentWorkspaceFiles: agentWorkspaceFiles,
		WorkspaceSync: workspaceSync, WorkspaceSyncDevices: workspaceSyncDevices, WorkspaceDiff: workspaceSync,
		WorkspaceCopies: workspaceCopies, HostCopies: hostCopies, WorkspaceTransfers: workspaceOwnershipTransfers, WorkspaceShares: workspaceShares,
		Sites: siteService, Templates: templateAdapter{values: templates},
		Tokens: tokenAdapter{service: tokens}, ClientLogin: clientLogin,
		Notifications: notificationService,
		IOSPush:       iosPushDependency(iosPushService),
		Control:       controlService, ExecutionControl: executionControlService, Tasks: executionAdapters.tasks, TaskArtifactContent: tasks, TaskFileFetch: tasks,
		TaskObservationTickets: tasks, TaskPCDeliveryObservations: tasks, TaskCandidateObservations: taskCandidateObservations,
		Conversations: conversations, ConversationChanges: conversationChanges, Codex: codexService,
		ConversationTurnGates:          turnGateService,
		ProjectConversations:           projectConversations,
		ProjectConversationAttachments: projectConversationAttachments,
		ProjectWorkItems:               projectWorkItems,
		ProjectBudget:                  projectBudgets,
		ProjectMCPConnectors:           projectMCPConnectors,
		ProjectBudgetExecutionReady:    len(cfg.Models.ProjectRates) > 0,
		ConversationAutoRoutingReady: routeWorker != nil && taskWorker != nil && executionControlService != nil &&
			executionAdapters.tasks != nil && modelGateway != nil,
		RuntimeOperationLedger: store,
		Projects:               projects, ProjectContent: projects,
		ModelConnections: modelConnections, MCPConnectors: mcpConnectors, ModelGateway: modelGateway, ModelUsageAdmin: modelUsageAdmin,
		BlindEvaluations:         blindEvaluations,
		WorkflowTraces:           store,
		Hub:                      hubService,
		Devices:                  deviceService,
		PersonalData:             personalDataService,
		PersonalSync:             personalSyncService,
		TaskExperienceCandidates: taskExperienceCandidates,
		Goals:                    goalService,
		Schedules:                executionAdapters.schedules,
		PersonalDataQuota:        personalDataQuotaService, PersonalDataQuotaUser: personalDataQuotaUserService,
		PersonalAttachments: personalAttachmentService, PersonalHistoryImport: personalHistoryImportService,
		SkillImports: skillImportService, Vault: vaultService,
		EventTriggers: eventTriggers, EventTriggerDeliveries: eventTriggerDeliveries, Monitors: monitors,
		Onboarding: onboardingService, Admin: admin, AdminConsole: adminConsole, AdminQualityActivity: adminQualityActivity, AdminControls: adminControls,
		AdminOperations:              adminOperations,
		ConversationDeliveryReceipts: store,
		ResultReadReceipts:           conversationResultReadReceipts,
		ResultConfirmations:          conversationResultConfirmations,
		DeliveryReceiptTraceOrigin:   store,
		Observability: api.AdminObservabilityDeps{Reader: store, LinkWriter: store,
			Logs: store, LogHealth: portalCorrelatedLogHealth{store: correlatedLogs},
			ExportHealth: portalSpanExportHealth{exporter: spanExporter}, AgentCheckpoints: checkpoints},
		AdminModelBudgetDefaults: adminModelBudgetDefaults,
		AdminModelDefaults:       adminModelDefaults,
		RecordConsents:           recordConsents, RecordAccess: recordAccess, RecordCaptureStatus: recordCapture,
		AdminHostResources: adminHostResources, AdminHostRecovery: hosts, AdminWorkspaces: adminWorkspaces,
		AdminAudit: auditService,
		Readiness:  readiness{pool: pool, clients: router, profiles: cfg.Orchestrator.Profiles, instance: cfg.Instance}, MCP: mcpHandler,
		MCPDisabled: !cfg.MCP.Enabled,
	}, api.Options{
		Logger: logger, Metrics: registry, TracerProvider: tracerProvider, ServiceInstanceID: serviceInstanceID, APIMaxBodyBytes: cfg.HTTP.APIMaxBodyBytes,
		MCPMaxBodyBytes: cfg.HTTP.MCPMaxBodyBytes, CookieSecure: cfg.Domains.CookieSecure,
		SessionTTL: cfg.Security.SessionTTL,
		HostScheme: cfg.Domains.Scheme, PortalDomain: cfg.Domains.Portal, HostSuffix: cfg.Domains.HostSuffix,
		PreviewPortMin: cfg.Gateway.PreviewPortMin, PreviewPortDeny: cfg.Gateway.PreviewPortDeny,
		PortalFiles: os.DirFS(cfg.PortalWeb.Dir), LegacyPCPortalEnabled: legacyPCPortalEnabled,
	})
	if err != nil {
		return err
	}
	workerApp, err := app.NewWorkerApp(hosts, runtime, store, store, store, cfg.Reconciler.RenewBefore)
	if err != nil {
		return err
	}
	workspaceBlockGC, err := app.NewWorkspaceBlockGarbageCollector(store, workspaceBlocks)
	if err != nil {
		return fmt.Errorf("initialize workspace block garbage collection: %w", err)
	}
	background, err := worker.New(worker.Options{
		Application: workerApplicationAdapter{WorkerApp: workerApp, workspaceBlockGC: workspaceBlockGC,
			workspaceSyncNodeProvisioner: workspaceSyncNodeProvisioner, modelBudgetCapacityWaits: store,
			interactiveModelCallReserve: int32(cfg.Models.InteractiveModelCallReserve),
			hostUsage:                   hostUsageService, logger: logger}, CreateQueue: queue, Interval: cfg.Reconciler.Interval,
		ActivityFlushInterval: cfg.Reconciler.ActivityFlushInterval, HostUsageInterval: worker.HostUsageSampleInterval,
		Logger: logger, Registerer: registry,
	})
	if err != nil {
		return err
	}
	notificationWorker, err := worker.NewNotificationWorker(worker.NotificationWorkerOptions{
		Service: notificationService, PollInterval: time.Second, BatchSize: 100, Logger: logger,
	})
	if err != nil {
		return err
	}
	var scheduleWorker *worker.ScheduleWorker
	if executionAdapters.scheduleProcessor != nil {
		scheduleWorker, err = worker.NewScheduleWorker(worker.ScheduleWorkerOptions{
			Service: executionAdapters.scheduleProcessor, PollInterval: time.Second, BatchSize: 100, Logger: logger,
		})
		if err != nil {
			return err
		}
	}
	goalAgentTriggerService, err := app.NewGoalAgentTriggerService(store, store, schedules, workerSuffix+"-goal-trigger", 2*time.Minute)
	if err != nil {
		return fmt.Errorf("initialize Goal agent trigger service: %w", err)
	}
	goalAgentTriggerWorker, err := worker.NewGoalAgentTriggerWorker(worker.GoalAgentTriggerWorkerOptions{
		Service: goalAgentTriggerService, PollInterval: time.Second, BatchSize: 100, Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("initialize Goal agent trigger worker: %w", err)
	}
	if workspaceSyncNodeProvisioner != nil {
		if err := workspaceSyncNodeProvisioner.ReconcileWorkspaceSyncNodesOnStartup(ctx); err != nil {
			logger.Warn("Workspace sync startup reconciliation incomplete; affected relay gates remain closed", zap.Error(err))
		}
	}
	apiServer := httpserver.NewServer(cfg.Listen.API, apiHandler, cfg.HTTP)
	gatewayServer := httpserver.NewServer(cfg.Listen.Gateway, gatewayHandler, cfg.HTTP)
	metricsServer := httpserver.NewServer(cfg.Listen.Metrics, metricsHandler(registry), cfg.HTTP)
	logger.Info("portal starting", zap.String("instance", cfg.Instance), zap.Int64("migration_version", migrationVersion), zap.String("api", cfg.Listen.API), zap.String("gateway", cfg.Listen.Gateway), zap.String("metrics", cfg.Listen.Metrics))
	personalCleanupCtx, stopPersonalCleanup := context.WithCancel(ctx)
	defer stopPersonalCleanup()
	go runPersonalDataCleanup(personalCleanupCtx, personalAttachmentService, personalDataQuotaService, tasks, store, logger)
	fileFetchCleanupCtx, stopFileFetchCleanup := context.WithCancel(ctx)
	defer stopFileFetchCleanup()
	go runTaskFileFetchCleanup(fileFetchCleanupCtx, tasks, logger)
	outputCaptureCleanupCtx, stopOutputCaptureCleanup := context.WithCancel(ctx)
	defer stopOutputCaptureCleanup()
	go runTaskStepOutputCaptureCleanup(outputCaptureCleanupCtx, tasks, logger)
	stepDetailCleanupCtx, stopStepDetailCleanup := context.WithCancel(ctx)
	defer stopStepDetailCleanup()
	go runTaskStepDetailCleanup(stepDetailCleanupCtx, tasks, logger)
	operationResultCleanupCtx, stopOperationResultCleanup := context.WithCancel(ctx)
	defer stopOperationResultCleanup()
	go runTaskOperationResultMaintenance(operationResultCleanupCtx, store, logger)
	assistantOutputCleanupCtx, stopAssistantOutputCleanup := context.WithCancel(ctx)
	defer stopAssistantOutputCleanup()
	go runTaskAssistantOutputCleanup(assistantOutputCleanupCtx, store, logger)

	if iosPushService != nil {
		pushCtx, stopIOSPush := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker.RunIOSPush(pushCtx, iosPushService, logger)
		}()
		defer func() {
			stopIOSPush()
			<-done
		}()
	}
	return runServers(ctx, logger, cfg.HTTP.ShutdownTimeout, background, taskStopWorker, notificationWorker, monitorWorker, monitorActionWorker, eventTriggerDeliveryWorker, taskWorker, routeWorker,
		taskValidationReviewWorker, taskTerminalDeliveryWorker, resultWorker, recordWorker, scheduleWorker, goalAgentTriggerWorker, runtime,
		gatewayHandler, apiServer, gatewayServer, metricsServer)
}

func runTaskFileFetchCleanup(ctx context.Context, tasks *app.TaskService, logger *zap.Logger) {
	ticker := time.NewTicker(app.TaskFileFetchCleanupInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if count, err := tasks.CleanupExpiredTaskFileFetches(cleanupCtx, time.Now().UTC(), app.TaskFileFetchCleanupBatch); err != nil {
			if logger != nil {
				logger.Warn("Task file fetch cleanup failed", zap.Error(err))
			}
		} else if count > 0 && logger != nil {
			logger.Info("Task file fetch cleanup completed", zap.Int32("records", count))
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runTaskStepOutputCaptureCleanup(ctx context.Context, tasks *app.TaskService, logger *zap.Logger) {
	ticker := time.NewTicker(app.TaskStepOutputCaptureCleanupInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if count, err := tasks.CleanupExpiredTaskStepOutputCaptures(cleanupCtx, app.TaskStepOutputCaptureCleanupBatch); err != nil {
			if logger != nil {
				logger.Warn("Task supplemental output capture cleanup failed", zap.Error(err))
			}
		} else if count > 0 && logger != nil {
			logger.Info("Task supplemental output capture cleanup completed", zap.Int32("records", count))
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runTaskStepDetailCleanup(ctx context.Context, tasks *app.TaskService, logger *zap.Logger) {
	ticker := time.NewTicker(app.TaskStepDetailCleanupInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		result, err := tasks.CleanupExpiredTaskStepDetails(cleanupCtx, app.TaskStepDetailCleanupBatch)
		if err != nil && logger != nil {
			logger.Warn("Task step detail cleanup failed", zap.Error(err))
		} else if result.Expired > 0 && logger != nil {
			logger.Info("Task step detail cleanup completed", zap.Int32("records", result.Expired))
		}
		if result.Skipped > 0 && logger != nil {
			logger.Warn("Task step detail cleanup deferred unreadable records", zap.Int32("records", result.Skipped))
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type taskOperationResultMaintainer interface {
	BackfillLegacyHostOperationResults(context.Context, int32) (int32, error)
	BackfillLegacyMCPOperationResults(context.Context, int32) (int32, error)
	ExpireOperationResults(context.Context, int32) (int32, error)
}

func maintainTaskOperationResults(ctx context.Context, store taskOperationResultMaintainer) (int32, int32, error) {
	const batchSize = 128
	const maxBatches = 8
	var converted int32
	for batch := 0; batch < maxBatches; batch++ {
		host, err := store.BackfillLegacyHostOperationResults(ctx, batchSize)
		if err != nil {
			return converted, 0, err
		}
		converted += host
		mcp, err := store.BackfillLegacyMCPOperationResults(ctx, batchSize)
		if err != nil {
			return converted, 0, err
		}
		converted += mcp
		if host == 0 && mcp == 0 {
			break
		}
	}
	expired, err := store.ExpireOperationResults(ctx, batchSize)
	return converted, expired, err
}

func runTaskOperationResultMaintenance(ctx context.Context, store taskOperationResultMaintainer, logger *zap.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		maintenanceCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		converted, expired, err := maintainTaskOperationResults(maintenanceCtx, store)
		if err != nil && logger != nil {
			logger.Warn("Task operation result maintenance failed", zap.Error(err))
		} else if (converted > 0 || expired > 0) && logger != nil {
			logger.Info("Task operation result maintenance completed", zap.Int32("converted", converted), zap.Int32("expired", expired))
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type taskAssistantOutputCleaner interface {
	ExpireTaskAssistantOutputs(context.Context, int32) (int32, error)
}

const assistantOutputCleanupBatchSize int32 = 128

func runTaskAssistantOutputCleanup(ctx context.Context, cleaner taskAssistantOutputCleaner, logger *zap.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		expired, err := cleaner.ExpireTaskAssistantOutputs(cleanupCtx, assistantOutputCleanupBatchSize)
		if err != nil && logger != nil {
			logger.Warn("Task assistant output cleanup failed", zap.Error(err))
		} else if expired > 0 && logger != nil {
			logger.Info("Task assistant output cleanup completed", zap.Int32("records", expired))
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type expiredTaskModelBudgetPreparationCleaner interface {
	CleanupExpiredTaskModelBudgetPreparations(context.Context, int32) (int32, error)
}

func cleanupExpiredTaskModelBudgetPreparations(ctx context.Context, cleaner expiredTaskModelBudgetPreparationCleaner,
	limit int32) (int32, error) {
	if cleaner == nil {
		return 0, nil
	}
	return cleaner.CleanupExpiredTaskModelBudgetPreparations(ctx, limit)
}

func runPersonalDataCleanup(ctx context.Context, attachments *app.PersonalAttachmentService, quota *app.PersonalDataQuotaService,
	tasks *app.TaskService, budgetPreparations expiredTaskModelBudgetPreparationCleaner, logger *zap.Logger) {
	const (
		batchLimit int32 = 1000
		interval         = time.Minute
		timeout          = 30 * time.Second
	)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, timeout)
		if _, err := attachments.CleanupExpiredPersonalAttachmentUploads(cleanupCtx, time.Now().UTC(), batchLimit); err != nil && logger != nil {
			logger.Warn("personal attachment cleanup failed", zap.Error(err))
		}
		if _, err := quota.CleanupExpiredPersonalDataQuotaReservations(cleanupCtx, time.Now().UTC(), batchLimit); err != nil && logger != nil {
			logger.Warn("orphan personal data quota reservation cleanup failed", zap.Error(err))
		}
		if _, err := tasks.CleanupExpiredConversationMessageUploads(cleanupCtx, time.Now().UTC(), batchLimit); err != nil && logger != nil {
			logger.Warn("expired conversation message upload cleanup failed", zap.Error(err))
		}
		if count, err := cleanupExpiredTaskModelBudgetPreparations(cleanupCtx, budgetPreparations, batchLimit); err != nil && logger != nil {
			logger.Warn("expired adaptive model budget cleanup failed", zap.Error(err))
		} else if count > 0 && logger != nil {
			logger.Info("expired adaptive model budget cleanup completed", zap.Int32("records", count))
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type cloudDSHTaskWorkerBundle struct {
	taskWorker      *worker.TaskWorker
	accountRuntimes *worker.CloudDSHAccountRuntimeManager
	checkpoints     *app.AgentCheckpointService
	tools           *app.CloudDSHToolBroker
}

func newCloudDSHTaskWorker(cfg config.CloudDSH, store *postgres.Store, tasks *app.TaskService, authorizer app.TaskAuthorizer,
	runtimeControl *app.RuntimeControl, workspaceSync *app.WorkspaceSyncService,
	workspacePath func(context.Context, string) (string, error), models *app.ModelGatewayService,
	sealer *app.Sealer, mcpConnectors *app.MCPConnectorService, recordCapture *app.RecordCaptureService,
	personalData *app.PersonalMutationService, personalSync *app.PersonalSyncService,
	personalFiles *app.PersonalAttachmentService, skillImportService *app.SkillImportService, goals *app.GoalService, schedules *app.ScheduleService, monitors *app.MonitorService, projects *app.ProjectService, hubService *app.HubService,
	builtinSearch *builtinSearchToolClient, workerID, serviceInstanceID string, historyCursorKey []byte, tracerProvider *sdktrace.TracerProvider,
	taskModelRecoveryAutoEnabled bool, modelBudgetAdmissionEnabled bool, logger *zap.Logger,
	metrics prometheus.Registerer) (*cloudDSHTaskWorkerBundle, error) {
	supervisorKey, err := readProtectedKey(cfg.SupervisorKeyFile)
	if err != nil {
		return nil, fmt.Errorf("read cloud_dsh.supervisor_key_file: %w", err)
	}
	guardianPublicKey, err := readKey(cfg.GuardianPublicKeyFile)
	if err != nil {
		return nil, fmt.Errorf("read cloud_dsh.guardian_public_key_file: %w", err)
	}
	supervisorAuth, err := app.NewAgentStopAuthenticator(cfg.SupervisorID, supervisorKey)
	if err != nil {
		return nil, err
	}
	guardianKey := ed25519.PublicKey(guardianPublicKey)
	guardianAuth, err := app.NewAgentGuardianStopAuthenticator(cfg.SupervisorID, guardianKey)
	if err != nil {
		return nil, err
	}
	taskGuardianAuth, err := app.NewAccountAgentTaskGuardianStopAuthenticator(guardianKey)
	if err != nil {
		return nil, err
	}
	instances, err := app.NewAgentInstanceServiceWithGuardianStops(store, supervisorAuth, guardianAuth, taskGuardianAuth)
	if err != nil {
		return nil, err
	}
	runtimeControlService, err := app.NewAccountAgentRuntimeService(store)
	if err != nil {
		return nil, err
	}
	runtimeStopAuth, err := app.NewAccountAgentRuntimeGuardianStopAuthenticator(guardianKey)
	if err != nil {
		return nil, err
	}
	checkpoints, err := app.NewAgentCheckpointService(store, sealer)
	if err != nil {
		return nil, err
	}
	toolRuntime, err := app.NewRuntimeToolExecutor(store, authorizer, runtimeControl, runtimeControl, workspaceSync)
	if err != nil {
		return nil, err
	}
	tools, err := app.NewCloudDSHToolBrokerWithPersonalDataAndSchedules(store, toolRuntime, mcpConnectors, newMCPConnectorToolClient(),
		recordCapture, personalData, personalSync, goals, personalFiles, projects, schedules, hubService)
	if err != nil {
		return nil, err
	}
	if err := tools.SetPersonalSkillImportService(skillImportService); err != nil {
		return nil, fmt.Errorf("configure DSH personal skill imports: %w", err)
	}
	if err := tools.SetMonitorService(monitors); err != nil {
		return nil, fmt.Errorf("configure DSH monitor tools: %w", err)
	}
	if err := tools.SetTaskModelRecoveryAutoEnabled(taskModelRecoveryAutoEnabled); err != nil {
		return nil, err
	}
	if err := tools.SetAgentMessageSourceReader(checkpoints); err != nil {
		return nil, err
	}
	if err := tools.SetTaskStepDetailSealer(sealer); err != nil {
		return nil, err
	}
	if err := tools.SetTaskActivityReader(tasks); err != nil {
		return nil, err
	}
	if cfg.OutputCaptureEnabled {
		if err := tools.SetTaskStepOutputCaptureEnabled(true); err != nil {
			return nil, fmt.Errorf("configure supplemental Task output capture: %w", err)
		}
	}
	if err := tools.SetHistorySearchCursorSigning(serviceInstanceID, historyCursorKey); err != nil {
		return nil, err
	}
	if cfg.BuiltinSearch.Enabled {
		if err := tools.SetBuiltinSearch(builtinSearch); err != nil {
			return nil, err
		}
	}
	childSessions, err := app.NewAgentChildSessionService(store)
	if err != nil {
		return nil, err
	}
	guardian, err := worker.NewUnixSocketDockerCloudDSHGuardian(cfg.GuardianSocket)
	if err != nil {
		return nil, err
	}
	if snapshotReader, ok := guardian.(dshguardian.TaskProcessSnapshotReader); ok {
		store.SetWorkflowTraceTaskProcessSnapshotReader(snapshotReader)
	}
	supervisor, err := worker.NewDockerCloudDSHSupervisor(worker.DockerCloudDSHSupervisorOptions{
		DockerHost: cfg.DockerHost, Image: cfg.Image, NodePath: cfg.NodePath, ScriptPath: cfg.ScriptPath,
		Guardian: guardian, WorkspacePath: workspacePath,
	})
	if err != nil {
		return nil, err
	}
	accountRuntimeSupervisor, err := worker.NewDockerCloudDSHAccountRuntimeSupervisor(supervisor)
	if err != nil {
		return nil, err
	}
	accountTaskGuardian, ok := guardian.(worker.CloudDSHAccountRuntimeTaskGuardian)
	if !ok {
		return nil, errors.New("account Agent Runtime Guardian operations are unavailable")
	}
	accountRuntimes, err := worker.NewCloudDSHAccountRuntimeManager(worker.CloudDSHAccountRuntimeManagerOptions{
		Control: runtimeControlService, Supervisor: accountRuntimeSupervisor, Guardian: accountTaskGuardian,
		StopVerifier: runtimeStopAuth, TaskStopper: instances, LeaseOwner: workerID + "-runtime",
		MaxTasks: cfg.MaxConcurrentPerOwner,
	})
	if err != nil {
		return nil, err
	}
	modelBudgetPlanner, err := cloudDSHModelBudgetPlannerFor(modelBudgetAdmissionEnabled, models)
	if err != nil {
		return nil, fmt.Errorf("configure cloud DSH model budget planner: %w", err)
	}
	executor, err := worker.NewCloudDSHExecutor(worker.CloudDSHExecutorOptions{
		SupervisorID: cfg.SupervisorID, Logger: logger, TracerProvider: tracerProvider,
		ObservabilityContext: store, AttemptTraceLinker: store, SummarySealer: sealer, AccountRuntimes: accountRuntimes,
		Instances: instances, Checkpoints: checkpoints, Models: models, ModelBudgetPlanner: modelBudgetPlanner,
		Tools: tools, AgentActivity: store,
		Children: childSessions, Completion: tools, RevisionStops: store, TextStreams: store, ProjectContexts: store,
	})
	if err != nil {
		return nil, err
	}
	internalToolExecutor, err := worker.NewConversationRouteInternalToolExecutor(store, tools)
	if err != nil {
		return nil, err
	}
	taskWorker, err := worker.NewTaskWorker(worker.TaskWorkerOptions{
		Store: store, Executor: executor, InternalToolExecutor: internalToolExecutor,
		Lifecycle: accountRuntimes.Run, WorkerID: workerID + "-task",
		LeaseDuration: 30 * time.Second, PollInterval: 500 * time.Millisecond,
		MaxConcurrentTasks: cfg.MaxConcurrentTasks, MaxConcurrentTasksPerOwner: cfg.MaxConcurrentPerOwner, Logger: logger, Metrics: metrics,
	})
	if err != nil {
		return nil, err
	}
	return &cloudDSHTaskWorkerBundle{taskWorker: taskWorker, accountRuntimes: accountRuntimes, checkpoints: checkpoints, tools: tools}, nil
}

func cloudDSHModelBudgetPlannerFor(enabled bool, service worker.CloudDSHModelBudgetPreparationService) (worker.CloudDSHModelBudgetPlanner, error) {
	if !enabled {
		return nil, nil
	}
	return worker.NewCloudDSHModelBudgetPlanner(service)
}

func migrate(ctx context.Context, configPath, action string, stdout io.Writer) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	pool, err := openPool(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer pool.Close()
	if action == "up" {
		if err := postgres.Migrate(ctx, pool); err != nil {
			return err
		}
	}
	current, latest, err := schemaVersions(ctx, pool)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "database migration version: current=%d latest=%d\n", current, latest); err != nil {
		return fmt.Errorf("write migration status: %w", err)
	}
	if action == "up" && current != latest {
		return fmt.Errorf("database schema version %d does not match latest migration version %d", current, latest)
	}
	return nil
}

func verifyWorkspaceContent(ctx context.Context, configPath string, stdout io.Writer) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	pool, err := openPool(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer pool.Close()
	current, latest, err := schemaVersions(ctx, pool)
	if err != nil {
		return err
	}
	if current != latest {
		return fmt.Errorf("database schema version %d does not match latest migration version %d", current, latest)
	}
	if err := postgres.CheckSchema(ctx, pool); err != nil {
		return err
	}
	store := postgres.New(pool)
	pendingImports, err := store.ListPendingWorkspaceLegacyVolumes(ctx)
	if err != nil {
		return err
	}
	references, err := store.ListWorkspaceBlockReferences(ctx)
	if err != nil {
		return err
	}
	blocks, err := workspacefs.OpenExisting(cfg.WorkspaceStorage.RootDir)
	if err != nil {
		return fmt.Errorf("open workspace block storage: %w", err)
	}
	defer func() { _ = blocks.Close() }()
	var referencedBytes int64
	for _, reference := range references {
		if err := blocks.VerifyBlock(reference.WorkspaceID, reference.SHA256, reference.SizeBytes); err != nil {
			return fmt.Errorf("workspace %s block %s failed verification: %w", reference.WorkspaceID, reference.SHA256, err)
		}
		if reference.SizeBytes > int64(^uint64(0)>>1)-referencedBytes {
			return errors.New("workspace referenced block bytes overflow int64")
		}
		referencedBytes += reference.SizeBytes
	}
	stored, err := blocks.VerifyAll()
	if err != nil {
		return fmt.Errorf("verify workspace block store: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "workspace content verified: references=%d referenced_bytes=%d stored_blocks=%d stored_logical_bytes=%d stored_allocated_bytes=%d pending_legacy_imports=%d\n", len(references), referencedBytes, stored.BlockCount, stored.LogicalBytes, stored.AllocatedBytes, len(pendingImports)); err != nil {
		return fmt.Errorf("write workspace verification result: %w", err)
	}
	if len(pendingImports) > 0 {
		items := make([]string, 0, len(pendingImports))
		for _, pending := range pendingImports {
			item := pending.WorkspaceID
			if pending.ImportError != "" {
				item += " (needs cleanup: " + pending.ImportError + ")"
			}
			items = append(items, item)
		}
		return fmt.Errorf("%d legacy workspace volume(s) are pending import or cleanup (%s); run portal workspace import-legacy --workspace <id>", len(pendingImports), strings.Join(items, ", "))
	}
	return nil
}

func reconcileWorkspaceBlockUsage(ctx context.Context, store *postgres.Store, blocks *workspacefs.Store, maxOwnerBytes int64) (retErr error) {
	lock, acquired, err := store.TryWorkspaceStorageReconciliationLock(ctx)
	if err != nil {
		return fmt.Errorf("lock workspace storage for reconciliation: %w", err)
	}
	if !acquired || lock == nil {
		return errors.New("workspace storage is busy; retry reconciliation when block operations finish")
	}
	defer func() {
		if err := lock.Release(ctx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("release workspace storage reconciliation lock: %w", err))
		}
	}()
	workspaceIDs, err := blocks.ListWorkspaceIDs()
	if err != nil {
		return fmt.Errorf("list workspace block directories: %w", err)
	}
	for _, workspaceID := range workspaceIDs {
		if err := blocks.RemoveStaleTempBlocks(workspaceID); err != nil {
			return fmt.Errorf("remove stale workspace upload files: %w", err)
		}
	}
	fsAllocations, err := blocks.ScanBlockAllocations()
	if err != nil {
		return fmt.Errorf("scan allocated workspace block bytes: %w", err)
	}
	allocations := make([]app.WorkspaceBlockAllocation, 0, len(fsAllocations))
	allocated := make(map[string]struct{}, len(fsAllocations))
	for _, item := range fsAllocations {
		allocations = append(allocations, app.WorkspaceBlockAllocation{
			WorkspaceID: item.WorkspaceID, Digest: item.Digest, AllocatedBytes: item.AllocatedBytes,
		})
		allocated[item.WorkspaceID+":"+item.Digest] = struct{}{}
	}
	targets, err := store.ListWorkspaceBlocksNeedingReservation(ctx)
	if err != nil {
		return fmt.Errorf("list active upload blocks needing reservations: %w", err)
	}
	reservations := make([]app.WorkspaceBlockReservation, 0, len(targets))
	reserved := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		key := target.WorkspaceID + ":" + target.Digest
		if _, exists := allocated[key]; exists {
			continue
		}
		if _, exists := reserved[key]; exists {
			continue
		}
		reservedBytes, err := blocks.ReservationBytes(target.SizeBytes)
		if err != nil {
			return fmt.Errorf("calculate recovered workspace block reservation: %w", err)
		}
		if reservedBytes <= 0 {
			return errors.New("recovered workspace block reservation must be positive")
		}
		reservations = append(reservations, app.WorkspaceBlockReservation{
			WorkspaceID: target.WorkspaceID, Digest: target.Digest, ReservedBytes: reservedBytes,
		})
		reserved[key] = struct{}{}
	}
	if err := store.ReconcileWorkspaceBlockUsage(ctx, allocations, reservations, maxOwnerBytes); err != nil {
		return fmt.Errorf("rebuild workspace physical usage ledger: %w", err)
	}
	return nil
}

func importLegacyWorkspace(ctx context.Context, configPath, workspaceID string, stdout io.Writer) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	pool, err := openPool(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer pool.Close()
	current, latest, err := schemaVersions(ctx, pool)
	if err != nil {
		return err
	}
	if current != latest {
		return fmt.Errorf("database schema version %d does not match latest migration version %d", current, latest)
	}
	if err := postgres.CheckSchema(ctx, pool); err != nil {
		return err
	}
	blocks, err := workspacefs.Open(cfg.WorkspaceStorage.RootDir)
	if err != nil {
		return fmt.Errorf("open workspace block storage: %w", err)
	}
	defer func() { _ = blocks.Close() }()
	store := postgres.New(pool)
	if err := reconcileWorkspaceBlockUsage(ctx, store, blocks, cfg.WorkspaceStorage.MaxOwnerBytes); err != nil {
		return fmt.Errorf("reconcile workspace physical usage before legacy import: %w", err)
	}
	blockGC, err := app.NewWorkspaceBlockGarbageCollector(store, blocks)
	if err != nil {
		return fmt.Errorf("initialize legacy Workspace block recovery: %w", err)
	}
	if _, err := blockGC.CollectPendingLegacyImport(ctx, workspaceID); err != nil {
		return fmt.Errorf("recover blocks from a previous legacy import attempt: %w", err)
	}
	volumeSource, err := newVolumeDeleter(cfg.Storage)
	if err != nil {
		return err
	}
	importer, err := app.NewWorkspaceLegacyImportService(store, volumeSource, blocks, cfg.WorkspaceStorage.MaxOwnerBytes)
	if err != nil {
		return err
	}
	imported, err := importer.Import(ctx, workspaceID)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "legacy workspace imported: workspace=%s revision=%d bytes=%d; source Docker volume retained\n", imported.ID, imported.Revision, imported.UsedBytes); err != nil {
		return fmt.Errorf("write legacy workspace import result: %w", err)
	}
	return nil
}

func schemaVersions(ctx context.Context, pool *pgxpool.Pool) (int64, int64, error) {
	db := stdlib.OpenDBFromPool(pool)
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		_ = db.Close()
		return 0, 0, fmt.Errorf("initialize migration status: %w", err)
	}
	defer func() { _ = provider.Close() }()
	var versionTableExists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('goose_db_version') IS NOT NULL").Scan(&versionTableExists); err != nil {
		return 0, 0, fmt.Errorf("check migration version table: %w", err)
	}
	if !versionTableExists {
		sources := provider.ListSources()
		if len(sources) == 0 {
			return 0, 0, errors.New("no database migrations are embedded")
		}
		return 0, sources[len(sources)-1].Version, nil
	}
	current, latest, err := provider.GetVersions(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("read migration status: %w", err)
	}
	return current, latest, nil
}

func openPool(ctx context.Context, cfg config.Database) (*pgxpool.Pool, error) {
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, errors.New("config.database.dsn is required")
	}
	poolConfig, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse config.database.dsn: %w", err)
	}
	poolConfig.MaxConns = cfg.MaxConns
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return pool, nil
}

func newLogger(cfg config.Log) (*zap.Logger, error) {
	var level zapcore.Level
	switch cfg.Level {
	case "debug":
		level = zapcore.DebugLevel
	case "info":
		level = zapcore.InfoLevel
	case "warn":
		level = zapcore.WarnLevel
	case "error":
		level = zapcore.ErrorLevel
	default:
		return nil, fmt.Errorf("config.log.level is invalid")
	}
	options := zap.NewProductionConfig()
	options.Level = zap.NewAtomicLevelAt(level)
	options.Encoding = cfg.Format
	return options.Build()
}

func startObservabilityRetention(parent context.Context, exporter *tracing.PostgresSpanExporter,
	logs *tracing.PostgresCorrelatedLogStore, logger *zap.Logger) (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		purge := func() {
			for batch := 0; batch < 10; batch++ {
				cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour)
				deleted, err := exporter.PurgeExpiredSpans(ctx, cutoff, 1000)
				if err != nil {
					if ctx.Err() == nil {
						logger.Warn("purge observability spans failed", zap.Error(err))
					}
					break
				}
				if deleted < 1000 {
					break
				}
			}
			for batch := 0; batch < 10; batch++ {
				cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour)
				deleted, err := logs.PurgeExpired(ctx, cutoff, 1000)
				if err != nil {
					if ctx.Err() == nil {
						logger.Warn("purge correlated observability logs failed", zap.Error(err))
					}
					break
				}
				if deleted < 1000 {
					break
				}
			}
		}
		purge()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				purge()
			}
		}
	}()
	return cancel, done
}

type portalSpanExportHealth struct {
	exporter *tracing.PostgresSpanExporter
}

type portalCorrelatedLogHealth struct {
	store *tracing.PostgresCorrelatedLogStore
}

func (h portalCorrelatedLogHealth) Health() app.AdminObservabilityLogHealth {
	if h.store == nil {
		return app.AdminObservabilityLogHealth{Status: "unavailable", ReasonCode: "log_store_unavailable"}
	}
	value := h.store.Health()
	return app.AdminObservabilityLogHealth{Status: value.Status, DroppedRecords: value.DroppedRecords,
		FailedBatches: value.FailedBatches, ReasonCode: value.ReasonCode, LastSuccessAt: value.LastSuccessAt}
}

func (h portalSpanExportHealth) Health() app.AdminObservabilityExportHealth {
	if h.exporter == nil {
		return app.AdminObservabilityExportHealth{Status: "unavailable", ReasonCode: "exporter_unconfigured"}
	}
	value := h.exporter.Health()
	return app.AdminObservabilityExportHealth{Status: value.Status, ReasonCode: value.ReasonCode,
		FailedBatches: value.FailedBatches, LastSuccessAt: value.LastSuccessAt}
}

func readKey(path string) ([]byte, error) {
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("key file must contain exactly 32 bytes")
	}
	return key, nil
}

func readProtectedKey(path string) ([]byte, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !pathInfo.Mode().IsRegular() || pathInfo.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("key file must be a regular file with no group or other permissions")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	fileInfo, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !fileInfo.Mode().IsRegular() || !os.SameFile(pathInfo, fileInfo) {
		return nil, fmt.Errorf("key file changed while opening")
	}
	key, err := io.ReadAll(io.LimitReader(file, 33))
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("key file must contain exactly 32 bytes")
	}
	return key, nil
}

func loginLimit(value string) int {
	count, err := strconv.Atoi(strings.TrimSuffix(value, "/min"))
	if err != nil {
		return 0
	}
	return count
}

func newVolumeDeleter(cfg config.Storage) (*storage.Docker, error) {
	if cfg.Driver != "docker" {
		return nil, fmt.Errorf("storage.driver %q is unsupported", cfg.Driver)
	}
	return storage.NewDocker(cfg.DockerHost, cfg.DockerDataDir, cfg.MinFreeBytes)
}

func requireLoopbackMetrics(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" {
		return errors.New("listen.metrics must bind to 127.0.0.1")
	}
	return nil
}

func metricsHandler(registry *prometheus.Registry) http.Handler {
	metrics := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		metrics.ServeHTTP(w, r)
	})
}

func registerCounter(reg prometheus.Registerer, opts prometheus.CounterOpts) (prometheus.Counter, error) {
	collector := prometheus.NewCounter(opts)
	if err := reg.Register(collector); err != nil {
		var already prometheus.AlreadyRegisteredError
		if !errors.As(err, &already) {
			return nil, err
		}
		counter, ok := already.ExistingCollector.(prometheus.Counter)
		if !ok {
			return nil, fmt.Errorf("metric %s already has an incompatible collector", opts.Name)
		}
		return counter, nil
	}
	return collector, nil
}

type modelUsageMetrics struct {
	calls    *prometheus.CounterVec
	tokens   *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

func newModelUsageMetrics(registerer prometheus.Registerer) (*modelUsageMetrics, error) {
	result := &modelUsageMetrics{
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cloudhost_model_usage_calls_total", Help: "Settled model calls by source, agent role and usage certainty.",
		}, []string{"source", "agent_role", "usage_state"}),
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cloudhost_model_usage_tokens_total", Help: "Known settled model tokens by source, agent role and direction.",
		}, []string{"source", "agent_role", "direction"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "cloudhost_model_usage_call_duration_seconds",
			Help:    "Provider request duration after model admission and dispatch, by source, agent role and usage certainty.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600},
		}, []string{"source", "agent_role", "usage_state"}),
	}
	for _, collector := range []prometheus.Collector{result.calls, result.tokens, result.duration} {
		if err := registerer.Register(collector); err != nil {
			return nil, fmt.Errorf("register model usage metric: %w", err)
		}
	}
	return result, nil
}

func modelOutputBudgetShadowStrategy(value config.OutputBudgetShadow) app.ModelOutputBudgetStrategyDefinition {
	definition := app.ModelOutputBudgetStrategyDefinition{Version: value.StrategyVersion, Models: make([]app.ModelOutputBudgetModelDefinition, 0, len(value.Routes))}
	for _, route := range value.Routes {
		model := app.ModelOutputBudgetModelDefinition{BaseURL: route.BaseURL, Model: route.Model,
			Stages: make([]app.ModelOutputBudgetStageDefinition, 0, len(route.Stages))}
		for _, stage := range route.Stages {
			model.Stages = append(model.Stages, app.ModelOutputBudgetStageDefinition{
				Stage: stage.Stage, GoalTokens: stage.GoalTokens, MinimumTokens: stage.MinimumTokens,
			})
		}
		definition.Models = append(definition.Models, model)
	}
	return definition
}

type modelOutputBudgetStrategyInstaller interface {
	SetModelOutputBudgetStrategy(app.ModelOutputBudgetStrategyDefinition) error
}

// configureModelOutputBudgetStrategy loads a reviewed route strategy when it
// is present. Merely loading the immutable strategy does not enable DSH Task
// admission or shadow sampling; those remain controlled by their own flags.
func configureModelOutputBudgetStrategy(installer modelOutputBudgetStrategyInstaller, models config.Models) error {
	if !models.OutputBudgetAdmissionEnabled && len(models.OutputBudgetShadow.Routes) == 0 {
		return nil
	}
	if installer == nil {
		return errors.New("model output budget strategy installer is unavailable")
	}
	return installer.SetModelOutputBudgetStrategy(modelOutputBudgetShadowStrategy(models.OutputBudgetShadow))
}

type modelBudgetShadowMetrics struct {
	observations *prometheus.CounterVec
	failures     *prometheus.CounterVec
	tokens       *prometheus.HistogramVec
}

func newModelBudgetShadowMetrics(registerer prometheus.Registerer) (*modelBudgetShadowMetrics, error) {
	result := &modelBudgetShadowMetrics{
		observations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cloudhost_model_budget_shadow_observations_total",
			Help: "Sampled model output budget shadow planning and result observations.",
		}, []string{"phase", "stage", "outcome", "reason"}),
		failures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cloudhost_model_budget_shadow_failures_total",
			Help: "Sampled model call failures associated with shadow output budget plans.",
		}, []string{"stage", "failure_class"}),
		tokens: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "cloudhost_model_budget_shadow_output_tokens",
			Help: "Output token limits and usage observed by the model budget shadow path.",
			Buckets: []float64{0, 512, 1024, 2048, 4096, 8192, 16_384, 25_000, 32_768, 65_536,
				128_000, 256_000, 393_216, 524_288, 1_000_000, 2_000_000},
		}, []string{"stage", "field"}),
	}
	for _, collector := range []prometheus.Collector{result.observations, result.failures, result.tokens} {
		if err := registerer.Register(collector); err != nil {
			return nil, fmt.Errorf("register model budget shadow metric: %w", err)
		}
	}
	return result, nil
}

func (m *modelBudgetShadowMetrics) observe(value app.ModelOutputBudgetShadowObservation) {
	if m == nil {
		return
	}
	phase := allowedModelBudgetShadowValue(value.Phase, "plan", "result")
	stage := allowedModelBudgetShadowValue(value.Stage, "short_answer", "tool_step", "subtask", "summary", "long_form", "text_continuation", "stage_unknown")
	outcome := allowedModelBudgetShadowValue(value.Outcome, "calculated", "blocked")
	reason := allowedModelBudgetShadowValue(value.BlockReason, "", "none", "stage_unknown", "strategy_unavailable", "reasoning_minimum_exceeds_goal",
		"model_capability_unknown", "context_input_bound_unknown", "token_budget_unknown", "budget_limit_unknown", "below_stage_minimum",
		"budget_snapshot_unavailable", "budget_snapshot_partial", "project_rate_unknown", "calculation_invalid")
	if reason == "" {
		reason = "none"
	}
	m.observations.WithLabelValues(phase, stage, outcome, reason).Inc()
	if phase == "plan" {
		for name, tokens := range map[string]int64{"current_cap": value.CurrentOutputCap, "goal": value.GoalTokens,
			"minimum": value.MinimumTokens, "safe": value.SafeTokens, "send": value.SendTokens} {
			if tokens >= 0 {
				m.tokens.WithLabelValues(stage, name).Observe(float64(tokens))
			}
		}
	} else {
		failure := allowedModelBudgetShadowValue(value.FailureClass, "none", "access_rejected", "quota_exhausted", "invalid_request", "rate_limited", "content_filtered",
			"unavailable", "timeout", "transport", "invalid_response", "empty_response", "truncated", "cancelled", "provider_error")
		if failure != "none" {
			m.failures.WithLabelValues(stage, failure).Inc()
		}
		if value.UsageKnown && value.ActualOutputTokens >= 0 {
			m.tokens.WithLabelValues(stage, "actual").Observe(float64(value.ActualOutputTokens))
		}
	}
}

func allowedModelBudgetShadowValue(value string, allowed ...string) string {
	for _, candidate := range allowed {
		if value == candidate {
			return candidate
		}
	}
	return "unknown"
}

func (m *modelUsageMetrics) observe(value app.ModelUsageObservation) {
	source := ""
	switch value.Source {
	case app.ModelCallClient:
		source = "client"
	case app.ModelCallChat:
		source = "chat"
	case app.ModelCallTask:
		source = "task"
	case app.ModelCallProbe:
		source = "probe"
	case app.ModelCallRoute:
		source = "route"
	case app.ModelCallCompaction:
		source = "compaction"
	case app.ModelCallReview:
		source = "review"
	case app.ModelCallTerminalDelivery:
		source = "terminal_delivery"
	default:
		return
	}
	var role string
	switch value.AgentRole {
	case app.ModelUsageAgentRoleMain:
		role = "main"
	case app.ModelUsageAgentRoleSubagent:
		role = "subagent"
	case app.ModelUsageAgentRoleUnknown:
		role = "unknown"
	case app.ModelUsageAgentRoleNotApplicable, "":
		role = "not_applicable"
	default:
		role = "unknown"
	}
	state := "unknown"
	if value.Known {
		state = "known"
		if value.InputTokens > 0 {
			m.tokens.WithLabelValues(source, role, "input").Add(float64(value.InputTokens))
		}
		if value.OutputTokens > 0 {
			m.tokens.WithLabelValues(source, role, "output").Add(float64(value.OutputTokens))
		}
	}
	m.calls.WithLabelValues(source, role, state).Inc()
	if value.Duration >= 0 {
		m.duration.WithLabelValues(source, role, state).Observe(value.Duration.Seconds())
	}
}

func registerHistogram(reg prometheus.Registerer, opts prometheus.HistogramOpts, labels ...string) (*prometheus.HistogramVec, error) {
	collector := prometheus.NewHistogramVec(opts, labels)
	if err := reg.Register(collector); err != nil {
		var already prometheus.AlreadyRegisteredError
		if !errors.As(err, &already) {
			return nil, err
		}
		histogram, ok := already.ExistingCollector.(*prometheus.HistogramVec)
		if !ok {
			return nil, fmt.Errorf("metric %s already has an incompatible collector", opts.Name)
		}
		return histogram, nil
	}
	return collector, nil
}

func runServers(ctx context.Context, logger *zap.Logger, shutdownTimeout time.Duration, background *worker.Worker, taskStopWorker *worker.TaskStopWorker, notificationWorker *worker.NotificationWorker, monitorWorker *worker.MonitorWorker, monitorActionWorker *worker.MonitorActionWorker, eventTriggerDeliveryWorker *worker.EventTriggerDeliveryWorker, taskWorker *worker.TaskWorker, routeWorker *worker.ConversationRouteWorker, taskValidationReviewWorker *worker.TaskValidationReviewWorker, taskTerminalDeliveryWorker *worker.TaskTerminalDeliveryWorker, resultWorker *worker.ConversationResultReviewWorker, recordWorker *worker.RecordCaptureWorker, scheduleWorker *worker.ScheduleWorker, goalAgentTriggerWorker *worker.GoalAgentTriggerWorker, runtime *app.Runtime, gatewayHandler http.Handler, servers ...*http.Server) error {
	listeners := make([]net.Listener, 0, len(servers))
	for _, server := range servers {
		listener, err := net.Listen("tcp", server.Addr)
		if err != nil {
			for _, active := range listeners {
				_ = active.Close()
			}
			return fmt.Errorf("listen on %s: %w", server.Addr, err)
		}
		listeners = append(listeners, listener)
	}
	if err := ctx.Err(); err != nil {
		for _, listener := range listeners {
			_ = listener.Close()
		}
		return err
	}
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	workerDone := make(chan error, 1)
	go func() { workerDone <- background.Run(workerCtx) }()
	taskStopWorkerDone := make(chan error, 1)
	go func() { taskStopWorkerDone <- taskStopWorker.Run(workerCtx) }()
	notificationWorkerDone := make(chan error, 1)
	go func() { notificationWorkerDone <- notificationWorker.Run(workerCtx) }()
	monitorWorkerDone := make(chan error, 1)
	go func() { monitorWorkerDone <- monitorWorker.Run(workerCtx) }()
	monitorActionWorkerDone := make(chan error, 1)
	go func() { monitorActionWorkerDone <- monitorActionWorker.Run(workerCtx) }()
	var eventTriggerDeliveryWorkerDone chan error
	if eventTriggerDeliveryWorker != nil {
		eventTriggerDeliveryWorkerDone = make(chan error, 1)
		go func() { eventTriggerDeliveryWorkerDone <- eventTriggerDeliveryWorker.Run(workerCtx) }()
	}
	recordWorkerDone := make(chan error, 1)
	go func() { recordWorkerDone <- recordWorker.Run(workerCtx) }()
	resultWorkerDone := make(chan error, 1)
	go func() { resultWorkerDone <- resultWorker.Run(workerCtx) }()
	var scheduleWorkerDone chan error
	if scheduleWorker != nil {
		scheduleWorkerDone = make(chan error, 1)
		go func() { scheduleWorkerDone <- scheduleWorker.Run(workerCtx) }()
	}
	goalAgentTriggerWorkerDone := make(chan error, 1)
	go func() { goalAgentTriggerWorkerDone <- goalAgentTriggerWorker.Run(workerCtx) }()
	var taskWorkerDone chan error
	var cancelTaskWorker context.CancelFunc
	if taskWorker != nil {
		taskWorkerCtx, cancel := context.WithCancel(context.Background())
		cancelTaskWorker = cancel
		taskWorkerDone = make(chan error, 1)
		go func() { taskWorkerDone <- taskWorker.Run(taskWorkerCtx) }()
	}
	var routeWorkerDone chan error
	var cancelRouteWorker context.CancelFunc
	if routeWorker != nil {
		routeWorkerCtx, cancel := context.WithCancel(context.Background())
		cancelRouteWorker = cancel
		routeWorkerDone = make(chan error, 1)
		go func() { routeWorkerDone <- routeWorker.Run(routeWorkerCtx) }()
	}
	var taskValidationReviewWorkerDone chan error
	var cancelTaskValidationReviewWorker context.CancelFunc
	if taskValidationReviewWorker != nil {
		reviewWorkerCtx, cancel := context.WithCancel(context.Background())
		cancelTaskValidationReviewWorker = cancel
		taskValidationReviewWorkerDone = make(chan error, 1)
		go func() { taskValidationReviewWorkerDone <- taskValidationReviewWorker.Run(reviewWorkerCtx) }()
	}
	var taskTerminalDeliveryWorkerDone chan error
	var cancelTaskTerminalDeliveryWorker context.CancelFunc
	if taskTerminalDeliveryWorker != nil {
		deliveryWorkerCtx, cancel := context.WithCancel(context.Background())
		cancelTaskTerminalDeliveryWorker = cancel
		taskTerminalDeliveryWorkerDone = make(chan error, 1)
		go func() { taskTerminalDeliveryWorkerDone <- taskTerminalDeliveryWorker.Run(deliveryWorkerCtx) }()
	}
	serverErrors := make(chan error, len(servers))
	var serverWG sync.WaitGroup
	for index, server := range servers {
		server := server
		listener := listeners[index]
		serverWG.Add(1)
		go func() {
			defer serverWG.Done()
			err := server.Serve(listener)
			if !errors.Is(err, http.ErrServerClosed) {
				serverErrors <- fmt.Errorf("listen on %s: %w", server.Addr, err)
			}
		}()
	}
	var runErr error
	taskWorkerExited := false
	routeWorkerExited := false
	taskValidationReviewWorkerExited := false
	taskTerminalDeliveryWorkerExited := false
	resultWorkerExited := false
	monitorWorkerExited := false
	monitorActionWorkerExited := false
	eventTriggerDeliveryWorkerExited := false
	select {
	case <-ctx.Done():
	case runErr = <-serverErrors:
	case err := <-taskWorkerDone:
		taskWorkerExited = true
		if err == nil {
			runErr = errors.New("cloud task worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("cloud task worker stopped unexpectedly: %w", err)
		}
	case err := <-routeWorkerDone:
		routeWorkerExited = true
		if err == nil {
			runErr = errors.New("conversation routing worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("conversation routing worker stopped unexpectedly: %w", err)
		}
	case err := <-taskValidationReviewWorkerDone:
		taskValidationReviewWorkerExited = true
		if err == nil {
			runErr = errors.New("task validation review worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("task validation review worker stopped unexpectedly: %w", err)
		}
	case err := <-taskTerminalDeliveryWorkerDone:
		taskTerminalDeliveryWorkerExited = true
		if err == nil {
			runErr = errors.New("task terminal delivery worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("task terminal delivery worker stopped unexpectedly: %w", err)
		}
	case err := <-resultWorkerDone:
		resultWorkerExited = true
		if err == nil {
			runErr = errors.New("conversation result worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("conversation result worker stopped unexpectedly: %w", err)
		}
	case err := <-scheduleWorkerDone:
		if err == nil {
			runErr = errors.New("schedule worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("schedule worker stopped unexpectedly: %w", err)
		}
	case err := <-goalAgentTriggerWorkerDone:
		if err == nil {
			runErr = errors.New("goal agent trigger worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("goal agent trigger worker stopped unexpectedly: %w", err)
		}
	case err := <-monitorWorkerDone:
		monitorWorkerExited = true
		if err == nil {
			runErr = errors.New("monitor worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("monitor worker stopped unexpectedly: %w", err)
		}
	case err := <-monitorActionWorkerDone:
		monitorActionWorkerExited = true
		if err == nil {
			runErr = errors.New("monitor action worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("monitor action worker stopped unexpectedly: %w", err)
		}
	case err := <-eventTriggerDeliveryWorkerDone:
		eventTriggerDeliveryWorkerExited = true
		if err == nil {
			runErr = errors.New("event trigger delivery worker stopped unexpectedly")
		} else {
			runErr = fmt.Errorf("event trigger delivery worker stopped unexpectedly: %w", err)
		}
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelShutdown()
	for _, server := range servers {
		if err := server.Shutdown(shutdownCtx); err != nil {
			if runErr == nil {
				runErr = fmt.Errorf("shutdown server %s: %w", server.Addr, err)
			}
			_ = server.Close()
		}
	}
	if closer, ok := gatewayHandler.(interface{ CloseConnections() }); ok {
		closer.CloseConnections()
	}
	serverWG.Wait()
	if cancelRouteWorker != nil {
		cancelRouteWorker()
		if !routeWorkerExited {
			select {
			case err := <-routeWorkerDone:
				if err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
					runErr = fmt.Errorf("stop conversation routing worker: %w", err)
				}
			case <-shutdownCtx.Done():
				if runErr == nil {
					runErr = errors.New("conversation routing worker did not stop before shutdown timeout")
				}
			}
		}
	}
	if cancelTaskValidationReviewWorker != nil {
		cancelTaskValidationReviewWorker()
		if !taskValidationReviewWorkerExited {
			select {
			case err := <-taskValidationReviewWorkerDone:
				if err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
					runErr = fmt.Errorf("stop Task validation review worker: %w", err)
				}
			case <-shutdownCtx.Done():
				if runErr == nil {
					runErr = errors.New("task validation review worker did not stop before shutdown timeout")
				}
			}
		}
	}
	if cancelTaskTerminalDeliveryWorker != nil {
		cancelTaskTerminalDeliveryWorker()
		if !taskTerminalDeliveryWorkerExited {
			select {
			case err := <-taskTerminalDeliveryWorkerDone:
				if err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
					runErr = fmt.Errorf("stop Task terminal delivery worker: %w", err)
				}
			case <-shutdownCtx.Done():
				if runErr == nil {
					runErr = errors.New("task terminal delivery worker did not stop before shutdown timeout")
				}
			}
		}
	}
	if cancelTaskWorker != nil {
		cancelTaskWorker()
		if !taskWorkerExited {
			drainCtx, cancelDrain := context.WithTimeout(context.Background(), shutdownTimeout)
			select {
			case err := <-taskWorkerDone:
				if err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
					runErr = fmt.Errorf("stop cloud task worker: %w", err)
				}
			case <-drainCtx.Done():
				if runErr == nil {
					runErr = fmt.Errorf("cloud task worker did not stop before shutdown timeout; Guardian lease expiry remains the final stop boundary")
				}
			}
			cancelDrain()
		}
	}
	cancelWorker()
	if !resultWorkerExited {
		if err := <-resultWorkerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
			runErr = fmt.Errorf("stop conversation result worker: %w", err)
		}
	}
	if err := <-workerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
		runErr = fmt.Errorf("stop worker: %w", err)
	}
	if err := <-taskStopWorkerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
		runErr = fmt.Errorf("stop task action worker: %w", err)
	}
	if err := <-notificationWorkerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
		runErr = fmt.Errorf("stop notification worker: %w", err)
	}
	if !monitorWorkerExited {
		if err := <-monitorWorkerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
			runErr = fmt.Errorf("stop monitor worker: %w", err)
		}
	}
	if !monitorActionWorkerExited {
		if err := <-monitorActionWorkerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
			runErr = fmt.Errorf("stop monitor action worker: %w", err)
		}
	}
	if eventTriggerDeliveryWorkerDone != nil && !eventTriggerDeliveryWorkerExited {
		if err := <-eventTriggerDeliveryWorkerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
			runErr = fmt.Errorf("stop event trigger delivery worker: %w", err)
		}
	}
	if err := <-recordWorkerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
		runErr = fmt.Errorf("stop record worker: %w", err)
	}
	if scheduleWorkerDone != nil {
		if err := <-scheduleWorkerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
			runErr = fmt.Errorf("stop schedule worker: %w", err)
		}
	}
	if err := <-goalAgentTriggerWorkerDone; err != nil && !errors.Is(err, context.Canceled) && runErr == nil {
		runErr = fmt.Errorf("stop Goal agent trigger worker: %w", err)
	}
	flushCtx, cancelFlush := context.WithTimeout(context.Background(), 10*time.Second)
	if err := runtime.FlushActivity(flushCtx); err != nil {
		logger.Error("flush activity during shutdown failed", zap.Error(err))
		if runErr == nil {
			runErr = fmt.Errorf("flush activity during shutdown: %w", err)
		}
	}
	cancelFlush()
	logger.Info("portal stopped")
	return runErr
}

func workspaceSyncDockerSocketPath(endpoint string) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "unix" || parsed.Host != "" || parsed.User != nil || parsed.Opaque != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || !filepath.IsAbs(parsed.Path) || filepath.Clean(parsed.Path) != parsed.Path || parsed.Path == string(filepath.Separator) {
		return "", errors.New("workspace sync node requires a local Unix Docker socket")
	}
	return parsed.Path, nil
}
