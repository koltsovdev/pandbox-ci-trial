package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/environmentprobe"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/httpapi"
	"github.com/koltsovdev/pandbox/internal/httpserver"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/integrationicons"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/observability/feedopen"
	"github.com/koltsovdev/pandbox/internal/openai"
	"github.com/koltsovdev/pandbox/internal/provisioning"
	"github.com/koltsovdev/pandbox/internal/publicrelease"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/resources"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/sessionrecap"
	"github.com/koltsovdev/pandbox/internal/storage"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

// conversationEngine is the conversation engine of a store that keeps
// conversations (the Mongo store does), nil for one that does not.
func conversationEngine(store any, sessions *session.Service, executions *execution.Service, logger *slog.Logger) *conversation.Service {
	conversationStore, ok := store.(conversation.Repository)
	if !ok {
		return nil
	}
	return conversation.NewService(conversationStore, sessions, executions, logger)
}

// terminalCloseOptions binds what a close needs at construction, before
// close recovery can start: the policy and, with an engine, the
// conversations a sandbox close stops first. Without an engine a sandbox
// close stays stopping; it never goes on as if no conversation ran.
func terminalCloseOptions(policy terminal.ClosePreferences, conversations *conversation.Service) []terminal.Option {
	options := []terminal.Option{terminal.WithClosePolicy(policy)}
	if conversations != nil {
		options = append(options, terminal.WithCloseConversations(conversations))
	}
	return options
}

// historyKeeperOf is the history keeper of a store that keeps
// conversations (the Mongo store), nil for another one.
func historyKeeperOf(store any, logger *slog.Logger) *mongodb.HistoryKeeper {
	mongoStore, ok := store.(*mongodb.Store)
	if !ok {
		return nil
	}
	return mongodb.NewHistoryKeeper(mongoStore, logger)
}

// conversationHistoryOf serves the history settings of a store with a
// history keeper; nil (no route) without one.
func conversationHistoryOf(store any, keeper *mongodb.HistoryKeeper) httpapi.ConversationHistory {
	mongoStore, ok := store.(*mongodb.Store)
	if !ok || keeper == nil {
		return nil
	}
	return conversationHistory{store: mongoStore, keeper: keeper}
}

// transferConversationStorage carries the stored conversations of an
// earlier release over to the current names, in its own time budget
// before the schema is initialized (a store that keeps no conversations
// has nothing to carry). V1 does not serve until it ends; an interrupted
// transfer is finished by the next start.
func transferConversationStorage(mutationCtx context.Context, store any, budget time.Duration) error {
	transferer, ok := store.(interface {
		TransferConversationStorage(context.Context) error
	})
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(mutationCtx, budget)
	defer cancel()
	if err := transferer.TransferConversationStorage(ctx); err != nil {
		return fmt.Errorf("transfer the conversation storage: %w", err)
	}
	return nil
}

func run(ctx context.Context, getenv config.Getenv, logger *slog.Logger) error {
	return runWithDependencies(ctx, getenv, logger, net.Listen, openMongoStore, openDockerRuntime)
}

type listenFunc func(network, address string) (net.Listener, error)
type persistenceStore interface {
	Check(context.Context) error
	Initialize(context.Context) error
	SetMutationContext(context.Context) error
	Close(context.Context) error
	auth.Repository
	credentials.Repository
	execution.Repository
	terminal.Repository
	resources.Repository
	observability.PIDSampleRepository
	session.Repository
	installation.Repository
}
type openStoreFunc func(context.Context, string) (persistenceStore, error)
type sandboxRuntime interface {
	appRuntime.SandboxRuntime
	appRuntime.AgentRuntime
	SetManagerAuthorityProvider(func() appRuntime.ManagerAuthority)
	resources.Runtime
	Close() error
}
type openRuntimeFunc func(context.Context, string, *slog.Logger) (sandboxRuntime, error)
type dependencyGroup []interface{ Check(context.Context) error }

func (group dependencyGroup) Check(ctx context.Context) error {
	for _, dependency := range group {
		if err := dependency.Check(ctx); err != nil {
			return err
		}
	}
	return nil
}

func openMongoStore(ctx context.Context, uri string) (persistenceStore, error) {
	return mongodb.Connect(ctx, uri)
}

func openDockerRuntime(mutationCtx context.Context, installationID string, logger *slog.Logger) (sandboxRuntime, error) {
	return dockerRuntime.OpenWithMutationContext(mutationCtx, installationID, logger)
}

func runWithDependencies(ctx context.Context, getenv config.Getenv, logger *slog.Logger, listen listenFunc, openStore openStoreFunc, openRuntime openRuntimeFunc) (runErr error) {
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if logger == nil {
		return errors.New("logger is required")
	}
	if listen == nil {
		return errors.New("listen is required")
	}
	if openStore == nil {
		return errors.New("open store is required")
	}
	if openRuntime == nil {
		return errors.New("open runtime is required")
	}
	connectCtx, connectCancel := context.WithTimeout(ctx, cfg.MongoConnectTimeout)
	store, err := openStore(connectCtx, cfg.MongoURI)
	connectCancel()
	if err != nil {
		return fmt.Errorf("open MongoDB store: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := store.Close(closeCtx); err != nil {
			logger.Error("close MongoDB store", "error", err)
		}
	}()
	manager, err := installation.Acquire(ctx, store, logger)
	if err != nil {
		return fmt.Errorf("acquire exclusive installation manager: %w", err)
	}
	logger = logger.With("installation_id", manager.InstallationID(), "manager_generation", manager.Generation())
	slog.SetDefault(logger)
	observability.DiagnosticsReady(logger, observability.LoggingConfigFromEnv(getenv, "manager"), "installation_id", manager.InstallationID(), "manager_generation", manager.Generation())
	audit := observability.NewRecorder(logger, manager.InstallationID())
	audit.Record(observability.Event{Action: "manager_claimed", ResourceType: "manager", ResourceID: fmt.Sprintf("%d", manager.Generation()), Outcome: "accepted"})
	defer func() {
		managerErr := manager.Err()
		closeErr := manager.Close()
		if managerErr != nil {
			audit.Record(observability.Event{Action: "manager_lost", ResourceType: "manager", ResourceID: fmt.Sprintf("%d", manager.Generation()), Reason: "lease_lost", Outcome: "fenced"})
		} else if closeErr != nil {
			audit.Record(observability.Event{Action: "manager_released", ResourceType: "manager", ResourceID: fmt.Sprintf("%d", manager.Generation()), Reason: "release_failed", Outcome: "failed"})
		} else {
			audit.Record(observability.Event{Action: "manager_released", ResourceType: "manager", ResourceID: fmt.Sprintf("%d", manager.Generation()), Reason: "shutdown", Outcome: "completed"})
		}
		runErr = errors.Join(runErr, managerErr, closeErr)
	}()
	workCtx := manager.Context()
	mutationCtx := manager.MutationContext()
	if err := store.SetMutationContext(mutationCtx); err != nil {
		return fmt.Errorf("configure MongoDB mutation fence: %w", err)
	}
	if err := transferConversationStorage(mutationCtx, store, cfg.StorageTransferTimeout); err != nil {
		return err
	}
	initializeCtx, initializeCancel := context.WithTimeout(mutationCtx, cfg.MongoConnectTimeout)
	if err := store.Initialize(initializeCtx); err != nil {
		initializeCancel()
		return fmt.Errorf("initialize MongoDB store: %w", err)
	}
	initializeCancel()

	readiness := httpapi.NewReadiness()
	vault, err := cryptoutil.NewAEAD(cfg.EncryptionKey)
	if err != nil {
		return fmt.Errorf("initialize credential encryption: %w", err)
	}
	authService, err := auth.NewServiceWithCipher(store, vault)
	if err != nil {
		return fmt.Errorf("initialize authentication: %w", err)
	}
	authService.SetAuditRecorder(func(event auth.AuditEvent) {
		audit.Record(observability.Event{Action: event.Action, ResourceType: "authentication", ResourceID: auth.OwnerID, ActorID: event.ActorID, Reason: event.Reason, Outcome: event.Outcome})
	})
	setupState, err := authService.SetupStatus(mutationCtx)
	if err != nil {
		return fmt.Errorf("verify initialized owner: %w", err)
	}
	if setupState == "" {
		return errors.New("owner is not initialized; run `pandbox auth bootstrap --username <name> --output json` before starting the server")
	}
	apiRepository, ok := store.(apiconnections.Repository)
	if !ok {
		return errors.New("durable API connection repository is unavailable")
	}
	apiConnections := apiconnections.NewService(apiRepository, vault, logger)
	credentialService, err := credentials.NewServiceWithMutationContext(mutationCtx, store, vault)
	if err != nil {
		return fmt.Errorf("initialize credentials: %w", err)
	}
	gitLabClient, err := gitlab.NewClient(cfg.GitLabURL, gitlab.CredentialTokenSource{Credentials: credentialService})
	if err != nil {
		return fmt.Errorf("initialize GitLab: %w", err)
	}
	gitHubClient, err := github.NewClient(github.CredentialTokenSource{Credentials: credentialService})
	if err != nil {
		return fmt.Errorf("initialize GitHub: %w", err)
	}
	runtime, err := openRuntime(mutationCtx, manager.InstallationID(), logger)
	if err != nil {
		return fmt.Errorf("open Docker runtime: %w", err)
	}
	runtime.SetManagerAuthorityProvider(manager.Authority)
	if shared, ok := runtime.(interface{ EnableSharedChannels() }); ok {
		shared.EnableSharedChannels()
	}
	if configurable, ok := runtime.(appRuntime.ConfigurableAgentRuntime); ok {
		if err := configurable.ConfigureAgentRuntime(appRuntime.AgentRuntimeConfig{
			MaxExecutions: cfg.MaxExecutions, MaxTerminals: cfg.MaxTerminals, ScrollbackLines: cfg.RuntimeScrollbackLines,
			ClientQueueBytes: cfg.RuntimeClientQueueBytes,
			WorkQueueBytes:   cfg.RuntimeWorkQueueBytes,
			WorkQueueItems:   cfg.RuntimeWorkQueueItems, LiveBacklogBytes: cfg.RuntimeLiveBacklogBytes,
			ParserReplayBytes: cfg.RuntimeParserReplayBytes,
		}); err != nil {
			return fmt.Errorf("configure sandbox runtime limits: %w", err)
		}
	}
	defer func() {
		if err := runtime.Close(); err != nil {
			logger.Error("close Docker runtime", "error", err)
		}
	}()
	catalogRepository, ok := store.(tools.Repository)
	if !ok {
		return errors.New("durable tool catalog repository is unavailable")
	}
	imageCtx, imageCancel := context.WithTimeout(mutationCtx, 15*time.Second)
	immutableBaseImage, err := runtime.ResolveImage(imageCtx, cfg.SandboxBaseImage)
	imageCancel()
	if err != nil {
		return fmt.Errorf("resolve immutable sandbox base image: %w", err)
	}
	// The shared sandbox pool is confirmed at startup. Its state never fails
	// startup: a blocked pool only closes new sandbox starts.
	if pool, ok := runtime.(interface {
		ConfigureResourcePool(appRuntime.ResourcePoolRepository, string, string)
		PrepareResourcePool(context.Context) appRuntime.ResourcePoolStatus
	}); ok {
		poolStore, ok := store.(appRuntime.ResourcePoolRepository)
		if !ok {
			return errors.New("sandbox pool store is unavailable")
		}
		pool.ConfigureResourcePool(poolStore, immutableBaseImage, getenv(appRuntime.MacPhysicalCPUsEnv))
		status := pool.PrepareResourcePool(mutationCtx)
		logger.Info("Sandbox resource pool checked", status.LogFields()...)
	}
	if verifier, ok := runtime.(interface {
		VerifyCapabilities(context.Context, string) error
	}); ok {
		if err := verifier.VerifyCapabilities(mutationCtx, immutableBaseImage); err != nil {
			return fmt.Errorf("verify Docker capabilities: %w", err)
		}
	}
	profileCatalog := tools.ServiceConfig{Platform: cfg.ToolPlatform, CatalogSources: tools.CatalogSourcesForEndpoints(getenv("PANDBOX_CODEX_CATALOG_URL"), getenv("PANDBOX_GITLAB_CLI_CATALOG_URL"))}
	toolCatalog, err := tools.NewCatalogService(catalogRepository, tools.ServiceConfig{CatalogSources: profileCatalog.CatalogSources, BaseImage: immutableBaseImage, Platform: cfg.ToolPlatform, RecipeRevision: tools.CurrentRecipeRevision, MaxQueued: cfg.ToolArtifactQueue})
	if err != nil {
		return fmt.Errorf("initialize tool catalog: %w", err)
	}
	integrationService, err := integrations.NewServiceWithCatalog(workCtx, mutationCtx, credentialService, gitLabClient, authService, runtime, toolCatalog, logger)
	if err != nil {
		return fmt.Errorf("initialize integrations: %w", err)
	}
	integrationService.SetGitHub(gitHubClient)
	// Sessions confirm their frozen artifact through the tool catalog.
	var _ session.ArtifactUseConfirmer = toolCatalog
	if consumers, ok := store.(retentionConsumerStore); ok {
		go announceRetentionConsumers(workCtx, integrationService, consumers, int64(manager.Generation()), logger)
	}
	if err := integrationService.SetManagerGeneration(int64(manager.Generation())); err != nil {
		return fmt.Errorf("configure integration lifecycle authority: %w", err)
	}
	gitIdentities, _ := store.(provisioning.GitIdentitySource)
	workspaceProvisioner := provisioning.Workspace{GitLab: gitLabClient, GitHub: gitHubClient, Credentials: credentialService, GitIdentity: gitIdentities, Runtime: runtime}
	sessionService, err := session.NewServiceWithMutationContext(mutationCtx, store, runtime, workspaceProvisioner, toolCatalog, logger)
	if err != nil {
		return fmt.Errorf("initialize sessions: %w", err)
	}
	sessionService.SetAPIConnections(apiConnections)
	sessionService.SetAgentLaunchReadiness(integrationService)
	profilesSource, _ := store.(workspace.ProfileRepository)
	if profiles, ok := store.(session.EnvironmentProfileRepository); ok {
		var project session.EnvironmentProfileProjector
		if profilesSource != nil {
			project = func(ctx context.Context, profiles []environment.Profile, now time.Time) ([]environment.Profile, error) {
				return profilesSource.ProjectEnvironmentProfiles(ctx, profiles, profileCatalog, now)
			}
		}
		sessionService.SetEnvironmentProfiles(profiles, project)
	}
	executionService, err := execution.NewServiceWithMutationContext(mutationCtx, store, sessionService, runtime, cfg.MaxExecutions, logger)
	if err != nil {
		return fmt.Errorf("initialize executions: %w", err)
	}
	var outputBudget *installation.OutputBudget
	var outputStorage httpapi.OutputStoragePolicy
	if quotaRepository, ok := store.(installation.OutputPolicyRepository); ok {
		outputBudget, err = manager.OutputBudget(quotaRepository, sessionService, runtime, cfg.ExecutionOutputStorageLimit)
		if err != nil {
			return fmt.Errorf("initialize execution output budget: %w", err)
		}
		executionService.SetOutputBudget(outputBudget)
		outputStorage = outputBudget
	}
	executionService.SetAuditRecorder(audit)
	// The conversation engine is built before the terminal service: a
	// sandbox close stops its conversation first, so close
	// recovery never runs without it. It is recovered further below.
	conversationService := conversationEngine(store, sessionService, executionService, logger)
	terminalService, err := terminal.NewService(mutationCtx, store, sessionService, runtime, logger, terminalCloseOptions(authService, conversationService)...)
	if err != nil {
		return fmt.Errorf("initialize terminals: %w", err)
	}
	if conversationService != nil {
		// No new conversation claims a sandbox whose close is under way.
		conversationService.SetSessionFence(terminalService)
	}
	// The history keeper keeps the stored conversation history within the
	// owner's limit; it starts before recovery adopts any conversation.
	historyKeeper := historyKeeperOf(store, logger)
	if conversationService != nil && historyKeeper != nil {
		conversationService.SetHistoryKeeper(historyKeeper)
		go historyKeeper.Run(workCtx)
	}
	terminalService.SetAgentLaunchReadiness(integrationService)
	terminalService.SetLoginTargetResolver(integrationService)
	if err := integrationService.SetLoginTerminalService(terminalService); err != nil {
		return fmt.Errorf("attach Codex login terminal service: %w", err)
	}
	integrationService.ConfigureClaude(immutableBaseImage, store)
	if limitStore, ok := store.(integrations.SubscriptionLimitStore); ok {
		integrationService.ConfigureSubscriptionLimits(limitStore, executionService)
	}
	executionService.SetAgentFailureNotifier(integrationService.NotifyAgentFailure)
	terminalService.SetAgentFailureNotifier(integrationService.NotifyAgentFailure)
	if checkStore, ok := store.(interface {
		session.EnvironmentAdmissionRepository
		session.CreationLookup
	}); ok {
		integrationService.ConfigureClaudeChecks(sessionService, checkStore)
	}
	terminalService.SetTerminalLimit(cfg.MaxTerminals)
	terminalService.SetAuditRecorder(audit)
	defer terminalService.Shutdown()
	// Registered after terminal shutdown so LIFO teardown stops the lifecycle
	// owner before removing the terminal engine it may still be observing.
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(mutationCtx, 90*time.Second)
		defer cancel()
		if err := integrationService.Shutdown(shutdownCtx); err != nil {
			logger.Error("stop integration flows", "error", err)
		}
	}()
	pidHistory, err := observability.NewPIDHistory(workCtx, store, manager.InstallationID(), logger)
	if err != nil {
		return fmt.Errorf("initialize sandbox PID history: %w", err)
	}
	defer pidHistory.Close()
	preparationSource, _ := store.(workspace.PreparationSource)
	conversationsSource, _ := store.(workspace.SessionConversationRepository)
	var mattermostService *mattermost.Service
	var telegramService *telegram.Service
	// The services use workspace change callbacks and are wired before the
	// HTTP server accepts the subscriptions that can read their links.
	conversationLinks := func(ctx context.Context, ownerID string) chatintegrations.ConversationLinks {
		var mattermostLinks, telegramLinks chatintegrations.ConversationLinkReader
		if mattermostService != nil {
			mattermostLinks = mattermostService.LinkedConversations
		}
		if telegramService != nil {
			telegramLinks = telegramService.LinkedConversations
		}
		return chatintegrations.ReadConversationLinks(ctx, ownerID, mattermostLinks, telegramLinks)
	}
	workspaceSource := workspace.ServiceSource{
		Conversations: conversationsSource, ConversationLinks: conversationLinks,
		Sessions: sessionService, Terminals: terminalService, PIDHistory: pidHistory, Integrations: integrationService,
		Profiles: profilesSource, Preparation: preparationSource,
		ProfileCatalog: profileCatalog,
	}
	workspaceManager, err := workspace.NewManager(workCtx, workspaceSource, workspace.DefaultConfig())
	if err != nil {
		return fmt.Errorf("initialize workspace projection: %w", err)
	}
	defer workspaceManager.Close()
	terminalService.SetChangeNotifier(workspaceManager.InvalidateFrom(workspace.CauseTerminal))
	terminalService.SetSessionChangeNotifier(workspaceManager.InvalidateSession)
	integrationService.SetChangeNotifier(workspaceManager.InvalidateIntegrations)
	credentialService.SetChangeNotifier(workspaceManager.InvalidateIntegrations)
	credentialService.SetKindNotifier(func(owner, kind string) {
		if kind == credentials.MattermostKind || kind == credentials.TelegramKind {
			workspaceManager.NotifySettings(owner, workspace.SettingsMessengers)
		}
	})
	resourcesChanged := func() { workspaceManager.NotifySettingsLater(auth.OwnerID, workspace.SettingsResources) }
	if outputBudget != nil {
		outputBudget.OnApplied(func(string) { resourcesChanged() })
	}
	if historyKeeper != nil {
		historyKeeper.OnMeasured(resourcesChanged)
	}
	messengersChanged := func() { workspaceManager.NotifySettingsLater(auth.OwnerID, workspace.SettingsMessengers) }
	authService.SetAccountNotifier(func(owner string) { workspaceManager.NotifySettings(owner, workspace.SettingsAccount) })
	authService.SetServiceTokenNotifier(func() { workspaceManager.NotifySettings(auth.OwnerID, workspace.SettingsServiceTokens) })
	apiConnections.SetNotifiers(
		func() { workspaceManager.NotifySettings(auth.OwnerID, workspace.SettingsAPIConnections) },
		func() { workspaceManager.NotifySettingsLater(auth.OwnerID, workspace.SettingsAPIConnections) })
	lifecycleStore, ok := store.(session.LifecycleRepository)
	if !ok {
		return errors.New("typed session lifecycle repository is unavailable")
	}
	provisioningRuntime, ok := runtime.(appRuntime.ProvisioningRuntime)
	if !ok {
		return errors.New("idempotent provisioning runtime is unavailable")
	}
	lifecycleController, err := session.NewController(mutationCtx, int64(manager.Generation()), lifecycleStore, provisioningRuntime, runtime, workspaceProvisioner, toolCatalog, session.ControllerConfig{Workers: cfg.LifecycleWorkers, QueueItems: cfg.LifecycleQueueItems, ScanPage: 128, ScanEvery: time.Second}, logger)
	if err != nil {
		return fmt.Errorf("initialize session lifecycle controller: %w", err)
	}
	if err := sessionService.SetController(lifecycleController); err != nil {
		return fmt.Errorf("attach session lifecycle controller: %w", err)
	}
	lifecycleController.SetAPIConnections(apiConnections, &apiconnections.HTTP{Connections: apiConnections, Logger: logger, Policy: apiconnections.InstallationPolicy(cfg.PublicOrigin, cfg.MongoURI, cfg.ListenAddr, getenv("DOCKER_HOST")), Authority: func() bool {
		authority := manager.Authority()
		return mutationCtx.Err() == nil && authority.Generation == manager.Generation() && authority.NotAfter.After(time.Now())
	}})
	lifecycleController.SetObserver(audit)
	if conversationService != nil {
		sessionService.SetDeletionGuard(conversationService)
		lifecycleController.SetDeletionPreparation(conversationService.PrepareSandboxDeletion)
	}
	lifecycleController.SetResourceRecovery(sessionResourceRecovery{terminal: terminalService, executions: executionService})
	if outputBudget != nil {
		lifecycleController.SetOutputGrantRecovery(outputBudget)
	}
	invalidateLifecycle := workspaceManager.InvalidateFrom(workspace.CauseLifecycle)
	lifecycleController.SetChangeNotifier(func(owner string) {
		invalidateLifecycle(owner)
		integrationService.NotifySessionChange(owner)
	})
	resourceService, err := resources.NewService(store, runtime, logger)
	if err != nil {
		return fmt.Errorf("initialize resource monitoring: %w", err)
	}
	var workspaceLimits httpapi.WorkspaceLimitsService
	if limitsRuntime, ok := runtime.(interface {
		httpapi.WorkspaceLimitsService
		ConfigureWorkspaceLimits(appRuntime.WorkspaceLimitsRepository, func() *appRuntime.EngineCapacity)
	}); ok {
		limitsStore, ok := store.(appRuntime.WorkspaceLimitsRepository)
		if !ok {
			return errors.New("sandbox limits store is unavailable")
		}
		limitsRuntime.ConfigureWorkspaceLimits(limitsStore, resourceService.EngineCapacity)
		workspaceLimits = limitsRuntime
	}
	if pool, ok := runtime.(interface{ RunPoolCPUReconciliation(context.Context) }); ok {
		cpuCtx, stopCPU := context.WithCancel(mutationCtx)
		cpuDone := make(chan struct{})
		go func() { defer close(cpuDone); pool.RunPoolCPUReconciliation(cpuCtx) }()
		defer func() { stopCPU(); <-cpuDone }()
	}
	stopCollector := startResourceCollector(ctx, manager, resourceService)
	defer stopCollector()
	closeRecoveryCtx, stopCloseRecovery := context.WithCancel(mutationCtx)
	closeRecoveryDone := make(chan struct{})
	go func() { defer close(closeRecoveryDone); terminalService.RunCloseRecovery(closeRecoveryCtx) }()
	defer func() { stopCloseRecovery(); <-closeRecoveryDone }()
	if retained, ok := runtime.(interface {
		RunDeletedFilesCollector(context.Context)
	}); ok {
		retainedCtx, stopRetained := context.WithCancel(mutationCtx)
		retainedDone := make(chan struct{})
		go func() { defer close(retainedDone); retained.RunDeletedFilesCollector(retainedCtx) }()
		defer func() { stopRetained(); <-retainedDone }()
	}
	terminalReconcileCtx, terminalReconcileCancel := context.WithTimeout(mutationCtx, 30*time.Second)
	if err := terminalService.Reconcile(terminalReconcileCtx); err != nil {
		audit.Record(observability.Event{Action: "reconciliation", ResourceType: "terminals", Reason: "startup", Outcome: "failed"})
		terminalReconcileCancel()
		return fmt.Errorf("reconcile terminals: %w", err)
	}
	audit.Record(observability.Event{Action: "reconciliation", ResourceType: "terminals", Reason: "startup", Outcome: "completed"})
	terminalReconcileCancel()
	executionReconcileCtx, executionReconcileCancel := context.WithTimeout(mutationCtx, 30*time.Second)
	if err := executionService.Reconcile(executionReconcileCtx); err != nil {
		audit.Record(observability.Event{Action: "reconciliation", ResourceType: "executions", Reason: "startup", Outcome: "failed"})
		executionReconcileCancel()
		return fmt.Errorf("reconcile executions: %w", err)
	}
	audit.Record(observability.Event{Action: "reconciliation", ResourceType: "executions", Reason: "startup", Outcome: "completed"})
	executionReconcileCancel()
	probeScope := session.EnvironmentProbeScope{InstallationID: manager.InstallationID(), Generation: int64(manager.Generation())}
	lifecycleController.SetEnvironmentProbeScope(probeScope)
	integrationService.StartCoordinator()
	lifecycleReconcileCtx, lifecycleReconcileCancel := context.WithTimeout(mutationCtx, 30*time.Second)
	reconcileErr := sessionService.Reconcile(lifecycleReconcileCtx)
	lifecycleReconcileCancel()
	if reconcileErr != nil {
		return fmt.Errorf("wake session lifecycles: %w", reconcileErr)
	}
	// Restore input pauses before workers can finish a deletion and lift its pause.
	lifecycleController.Start()
	defer lifecycleController.Close()
	if socket := getenv("PANDBOX_ENVIRONMENT_PROBE_SOCKET"); socket != "" {
		closeProbe, err := environmentprobe.Listen(mutationCtx, socket, logger)
		if err != nil {
			logger.Error("Environment readiness endpoint is unavailable", "reason_code", "sandbox_confirmation_unavailable", "error", err)
		} else {
			defer closeProbe()
		}
	}
	// The conversation engine supports one or two participants. A recovery
	// failure must not keep ordinary sessions from serving: the service
	// retries it in the background and answers 503 for conversations it has
	// not adopted yet.
	var conversations httpapi.ConversationService
	if conversationService != nil {
		conversationService.SetAuditRecorder(audit)
		conversationService.SetConversationChangeNotifier(workspaceManager.InvalidateConversations)
		conversationService.SetConversationActivityNotifier(workspaceManager.InvalidateConversationActivity)
		conversationService.SetReadNotifier(workspaceManager.RefreshSession)
		if historyKeeper != nil {
			historyKeeper.OnEventsRemoved(workspaceManager.InvalidateConversationActivity)
		}
		conversationService.SetSubscriptionReporter(integrationService.ReportSubscriptionLimits)
		// Recovery can start agent processes, and their tools are fixed at the
		// start. The chat resolver follows when the integrations exist.
		conversationService.SetChatFileExports(sessionService, nil)
		if questions, ok := store.(conversation.QuestionStore); ok {
			conversationService.SetQuestionStore(questions)
			conversationService.SetAnswerCheck(authService.CheckDeferredAccess)
			conversationService.SetMergeRequests(gitLabClient, gitHubClient)
		}
		stopUnread, err := startUnread(workCtx, store, logger, mongodb.DefaultIndexBuild, func() { workspaceManager.Invalidate(auth.OwnerID) })
		if err != nil {
			return err
		}
		defer stopUnread()
		recoveryCtx, recoveryCancel := context.WithTimeout(mutationCtx, 30*time.Second)
		if err := conversationService.Recover(recoveryCtx); err != nil {
			logger.Warn("conversation recovery failed; retrying in the background", "error", err)
		}
		recoveryCancel()
		conversations = conversationService
		defer conversationService.Close()
	}
	diagnosticCollector, err := observability.NewCollector(runtime, audit, logger)
	if err != nil {
		return fmt.Errorf("initialize runtime diagnostics: %w", err)
	}
	diagnosticCollector.SetCursorFile("/var/lib/pandbox/diagnostics/manager-cursors")
	diagnosticCollector.SetPIDHistory(pidHistory)
	diagnosticCollector.SetSessions(store)
	diagnosticsCtx, cancelDiagnostics := context.WithCancel(workCtx)
	diagnosticsDone := make(chan struct{})
	go func() {
		defer close(diagnosticsDone)
		diagnosticCollector.Run(diagnosticsCtx, observability.DiagnosticCollectionInterval)
	}()
	defer func() { cancelDiagnostics(); <-diagnosticsDone }()
	if recapStore, ok := store.(sessionrecap.Repository); ok {
		sessionService.SetRecapChangeNotifier(workspaceManager.InvalidateFrom(workspace.CauseRecap))
		recapCtx, cancelRecap := context.WithCancel(mutationCtx)
		recapDone := make(chan struct{})
		recapWorker := &sessionrecap.Worker{Executions: executionService, Repository: recapStore, Runtime: runtime, Logger: logger, Changed: workspaceManager.InvalidateFrom(workspace.CauseRecap)}
		go func() { defer close(recapDone); recapWorker.Run(recapCtx, auth.OwnerID) }()
		defer func() { cancelRecap(); <-recapDone }()
	}
	recoveryWake := make(chan struct{}, 1)
	notifyRecovery := func() {
		select {
		case recoveryWake <- struct{}{}:
		default:
		}
	}
	executionService.SetRecoveryNotifier(notifyRecovery)
	defer executionService.SetRecoveryNotifier(nil)
	if shared, ok := runtime.(interface{ SetRecoveryNotifier(func(string)) }); ok {
		shared.SetRecoveryNotifier(func(string) { notifyRecovery() })
		defer shared.SetRecoveryNotifier(nil)
	}
	recoveryCtx, cancelRecovery := context.WithCancel(workCtx)
	// Due provider retries are scheduled on their own: a wait that stays due
	// while it cannot start must not rerun the global reconciliation, which
	// lists every incomplete execution and takes each provider's owner lock.
	providerSchedulerDone := make(chan struct{})
	go func() { defer close(providerSchedulerDone); executionService.RunProviderScheduler(recoveryCtx) }()
	recoveryDone := make(chan struct{})
	go func() {
		defer close(recoveryDone)
		insurance := time.NewTicker(3 * time.Minute)
		defer insurance.Stop()
		retry := time.NewTimer(time.Hour)
		retry.Stop()
		defer retry.Stop()
		var retryC <-chan time.Time
		delay := time.Second
		for {
			periodic := false
			select {
			case <-recoveryCtx.Done():
				return
			case <-insurance.C:
				periodic = true
			case <-recoveryWake:
				if retryC != nil {
					continue
				}
			case <-retryC:
				retryC = nil
			}
			attemptCtx, cancel := context.WithTimeout(recoveryCtx, 3*time.Minute)
			var failure error
			if periodic && outputBudget != nil {
				failure = errors.Join(failure, outputBudget.Reconcile(attemptCtx, auth.OwnerID))
			}
			failure = errors.Join(failure, terminalService.Reconcile(attemptCtx), executionService.Reconcile(attemptCtx))
			cancel()
			if failure != nil {
				logger.Warn("resource reconciliation pending", "error", failure)
				audit.Record(observability.Event{Action: "reconciliation", ResourceType: "resources", Reason: "recovery", Outcome: "failed"})
				retry.Reset(time.Duration(float64(delay) * (0.8 + rand.Float64()*0.2)))
				retryC = retry.C
				delay = min(delay*2, time.Minute)
			} else {
				delay = time.Second
			}
		}
	}()
	defer func() { cancelRecovery(); <-recoveryDone; <-providerSchedulerDone }()
	var toolDiagnostics interface {
		WorkerState(context.Context) (tools.WorkerState, error)
	}
	if diagnosticStore, ok := store.(interface {
		WorkerState(context.Context) (tools.WorkerState, error)
	}); ok {
		toolDiagnostics = diagnosticStore
	}
	var profileRepository httpapi.ProfileRepository
	if repository, ok := store.(httpapi.ProfileRepository); ok {
		profileRepository = repository
	}
	repositoryCatalog := repositories.NewService(gitLabClient, gitHubClient)
	iconStore, _ := store.(integrationicons.Store)
	icons := integrationicons.New(iconStore, os.DirFS(cfg.WebDir), auth.OwnerID)
	icons.RefreshAgentImages(workCtx)
	go icons.RunAgentImageRefresh(workCtx)
	chatPresentation, _ := store.(installation.ChatPresentationStore)
	openAIClient := openai.NewClient(openai.BaseURL)
	// The web composer and the Telegram bot spend an owner's key under one limit.
	voiceAdmission := openai.NewAdmission(openai.MaxConcurrentTranscriptions)
	var roomConnections *chatintegrations.RoomConnections
	if chatStore, ok := store.(chatintegrations.RoomConnectionStore); ok && conversationService != nil {
		roomConnections = &chatintegrations.RoomConnections{
			Store: chatStore, Sandboxes: sessionService, Fence: terminalService,
			RetireOrigin: conversationService.RetireMattermostOrigin, Logger: logger,
		}
	}
	if chatStore, ok := store.(interface {
		mattermost.Links
		mattermost.CloseOperations
	}); ok && conversationService != nil && profilesSource != nil {
		mattermostService = mattermost.New(mattermost.Dependencies{
			Connections: roomConnections,
			Credentials: credentialService, Presentation: chatPresentation, Links: chatStore, Conversations: conversationService, Attachments: sessionService, Exports: conversationService, Sandboxes: sessionService,
			Closer: terminalService, CloseOps: chatStore, Profiles: workspaceSource, Repositories: repositoryCatalog,
			RepositoryHistory: sessionService,
			Integrations:      integrationService.Status, Logger: logger, PublicOrigin: cfg.PublicOrigin,
			Changed: workspaceManager.Invalidate, IconVersion: icons.AgentVersion,
			ConversationChanged: workspaceManager.InvalidateConversations,
			SettingsChanged:     messengersChanged,
		})
	}
	if chatStore, ok := store.(interface {
		telegram.Links
		telegram.CloseOperations
	}); ok && conversationService != nil && profilesSource != nil {
		telegramService = telegram.New(telegram.Dependencies{
			Connections: roomConnections,
			Credentials: credentialService, Presentation: chatPresentation, Links: chatStore, Conversations: conversationService,
			Attachments: sessionService, Exports: conversationService,
			Closer: terminalService, CloseOps: chatStore, Profiles: workspaceSource,
			Sandboxes:    sessionService,
			Repositories: repositoryCatalog, RepositoryHistory: sessionService,
			Integrations: integrationService.Status, Logger: logger, Changed: workspaceManager.Invalidate,
			Voice:               openai.OwnerTranscriber{Client: openAIClient, Keys: credentialService, Admission: voiceAdmission},
			ConversationChanged: workspaceManager.InvalidateConversations,
			SettingsChanged:     messengersChanged,
		})
	}
	if roomConnections != nil {
		if mattermostService != nil {
			roomConnections.Mattermost = mattermostService
		}
		if telegramService != nil {
			roomConnections.Telegram = telegramService
		}
	}
	var fileTargets []conversation.ChatFileTarget
	if mattermostService != nil {
		fileTargets = append(fileTargets, mattermostService.ResolveChatFileTarget)
	}
	if telegramService != nil {
		fileTargets = append(fileTargets, telegramService.ResolveChatFileTarget)
	}
	if conversationService != nil {
		conversationService.SetChatFileExports(sessionService, chatintegrations.ChatFileTargets(fileTargets...))
	}
	if mattermostService != nil || telegramService != nil {
		chatCtx, stopChats := delivery.WithShutdownDrain(mutationCtx)
		stopOnShutdown := context.AfterFunc(workCtx, stopChats)
		var chats sync.WaitGroup
		defer func() {
			stopOnShutdown()
			stopChats()
			chats.Wait()
		}()
		if mattermostService != nil {
			chats.Go(func() { mattermostService.Run(chatCtx, auth.OwnerID) })
		}
		if telegramService != nil {
			chats.Go(func() { telegramService.Run(chatCtx, auth.OwnerID) })
		}
	}
	timeZoneSettings, _ := store.(httpapi.TimeZoneSettingsStore)
	gitIdentitySettings, _ := store.(httpapi.GitIdentitySettingsStore)
	recapDefaults, _ := store.(httpapi.RecapDefaultsStore)
	sandboxCount, _ := store.(httpapi.SandboxCountStore)
	sandboxNames, _ := store.(httpapi.SandboxNamesStore)
	themeSettings, _ := store.(httpapi.ThemeSettingsStore)
	ownerView, _ := store.(httpapi.OwnerViewSettingsStore)
	sessionGroups, _ := store.(httpapi.SessionGroupsStore)
	var releaseChecker *publicrelease.Checker
	var releaseUpdates httpapi.ReleaseUpdates
	if preferences, ok := store.(publicrelease.PreferenceStore); ok {
		releaseChecker = publicrelease.NewChecker(auth.OwnerID, preferences, manager.InstallationID(), cfg.ToolPlatform)
		releaseUpdates = releaseChecker
	}
	// Web performance metrics stay off unless the operator configured InfluxDB.
	var feedOpens feedopen.Sink
	if influx := feedopen.OpenInflux(feedopen.InfluxConfigPath, logger); influx != nil {
		feedOpens = influx
		metricsCtx, stopMetrics := context.WithCancel(workCtx)
		metricsDone := make(chan struct{})
		// Give the last partial minute only the time already spent shutting
		// down the server. Cancel the write as soon as shutdown returns.
		finalCtx, stopFinal := context.WithCancel(context.WithoutCancel(workCtx))
		go func() {
			defer close(metricsDone)
			influx.Run(metricsCtx)
			influx.FlushHTTP(finalCtx)
		}()
		defer func() { stopFinal(); stopMetrics(); <-metricsDone }()
	}
	mobileFeed, stopMobileFeed := startMobileFeed(workCtx, store, conversationService, logger)
	defer stopMobileFeed()
	handler, err := httpapi.NewHandler(httpapi.HandlerConfig{
		Readiness:              readiness,
		Dependencies:           dependencyGroup{store, runtime},
		DependencyCheckTimeout: cfg.ReadinessTimeout,
		WebDir:                 cfg.WebDir,
		Auth:                   authService,
		Integrations:           integrationService,
		APIConnections:         apiConnections,
		Credentials:            credentialService,
		OpenAI:                 openAIClient,
		VoiceAdmission:         voiceAdmission,
		Tools:                  toolCatalog,
		Profiles:               profileRepository,
		ProfileCatalog:         profileCatalog,
		Sessions:               sessionService,
		Executions:             executionService,
		Terminals:              terminalService,
		Workspace:              workspaceManager,
		Repositories:           repositoryCatalog,
		Resources:              resourceService,
		OutputStorage:          outputStorage,
		ConversationHistory:    conversationHistoryOf(store, historyKeeper),
		MobileFeed:             mobileFeed,
		TimeZoneSettings:       timeZoneSettings,
		GitIdentitySettings:    gitIdentitySettings,
		WorkspaceLimits:        workspaceLimits,
		RecapDefaults:          recapDefaults,
		SandboxCount:           sandboxCount,
		SandboxNames:           sandboxNames,
		ThemeSettings:          themeSettings,
		OwnerViewSettings:      ownerView,
		SessionGroups:          sessionGroups,
		ReleaseUpdates:         releaseUpdates,
		IntegrationIcons:       icons,
		Storage:                storageService(store, getenv("PANDBOX_ENGINE_ID")),
		Conversations:          conversations,
		Mattermost:             mattermostService,
		Telegram:               telegramService,
		Diagnostics:            audit,
		PIDHistory:             pidHistory,
		ToolDiagnostics:        toolDiagnostics,
		CookieSecure:           cfg.CookieSecure,
		PublicOrigin:           cfg.PublicOrigin,
		Logger:                 logger,
		LifecycleContext:       workCtx,
		FeedOpens:              feedOpens,
	})
	if err != nil {
		return fmt.Errorf("build HTTP handler: %w", err)
	}

	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
	}
	listener, err := listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddr, err)
	}
	if releaseChecker != nil {
		checkCtx, stopChecks := context.WithCancel(workCtx)
		checksDone := make(chan struct{})
		go func() { defer close(checksDone); releaseChecker.Run(checkCtx) }()
		defer func() { stopChecks(); <-checksDone }()
	}
	logger.Info("pandbox listening", "address", listener.Addr().String())
	if err := serveAndShutdownExecutions(workCtx, mutationCtx, server, listener, readiness, cfg.ShutdownTimeout, executionService); err != nil {
		return err
	}
	logger.Info("pandbox stopped")
	return nil
}

type resourceCollector interface {
	RunCollector(context.Context, time.Duration, uint64)
	CollectFinal(context.Context, uint64)
}

func startResourceCollector(processCtx context.Context, manager *installation.Manager, collector resourceCollector) func() {
	collectorCtx, cancelCollector := context.WithCancel(manager.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		collector.RunCollector(collectorCtx, time.Minute, manager.Generation())
		if processCtx.Err() != nil && manager.MutationContext().Err() == nil {
			collector.CollectFinal(manager.MutationContext(), manager.Generation())
		}
	}()
	return func() { cancelCollector(); <-done }
}

type executionShutdowner interface {
	Shutdown(context.Context) error
}

type scopedTerminalRecovery interface {
	RecoverSession(context.Context, session.Record) error
}

type scopedExecutionRecovery interface {
	RecoverSession(context.Context, session.Record) error
}

type sessionResourceRecovery struct {
	terminal   scopedTerminalRecovery
	executions scopedExecutionRecovery
}

func (r sessionResourceRecovery) EnsureRecovered(ctx context.Context, record session.Record, _ int64) error {
	if r.terminal == nil || r.executions == nil {
		return errors.New("session resource recovery is unavailable")
	}
	if err := r.terminal.RecoverSession(ctx, record); err != nil {
		return fmt.Errorf("recover session terminal: %w", err)
	}
	if err := r.executions.RecoverSession(ctx, record); err != nil {
		return fmt.Errorf("recover session executions: %w", err)
	}
	return nil
}

func serveAndShutdownExecutions(ctx, mutationCtx context.Context, server *http.Server, listener net.Listener, readiness httpserver.Readiness, timeout time.Duration, executions executionShutdowner) error {
	lifecycleCtx, cancelLifecycle := context.WithCancel(ctx)
	executionShutdownResult := make(chan error, 1)
	go func() {
		<-lifecycleCtx.Done()
		// Shutdown detaches manager subscriptions; it deliberately does not
		// cancel agent-owned processes or restart their sandbox.
		executionShutdownCtx, executionShutdownCancel := context.WithTimeout(mutationCtx, timeout)
		defer executionShutdownCancel()
		executionShutdownResult <- executions.Shutdown(executionShutdownCtx)
	}()
	serveErr := httpserver.ServeUntilCanceled(ctx, server, listener, readiness, timeout)
	// Also stop executions when serving fails independently of root cancellation.
	// Cancellation starts before waiting so active SSE handlers can drain while
	// the HTTP server is performing its graceful shutdown.
	cancelLifecycle()
	executionErr := <-executionShutdownResult
	if executionErr != nil {
		executionErr = fmt.Errorf("stop executions: %w", executionErr)
	}
	if err := errors.Join(serveErr, executionErr); err != nil {
		return err
	}
	return nil
}

type retentionConsumerStore interface {
	RecordRetentionConsumers(context.Context, int64) error
}

// announceRetentionConsumers lets artifact retention run for this manager's
// lease: the manager confirms artifacts before use and has published the open
// image bindings of its integrations. Until it succeeds nothing is evicted.
func announceRetentionConsumers(ctx context.Context, bindings interface {
	PublishRetentionBindings(context.Context) error
}, store retentionConsumerStore, generation int64, logger *slog.Logger) {
	delay := time.Second
	for {
		attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := bindings.PublishRetentionBindings(attempt)
		if err == nil {
			err = store.RecordRetentionConsumers(attempt, generation)
		}
		cancel()
		if err == nil {
			logger.Info("Artifact retention consumers announced", "event", "artifact_retention_consumers", "outcome", "recorded", "manager_generation", generation)
			return
		}
		if ctx.Err() != nil {
			return
		}
		logger.Warn("Artifact retention consumers not announced", "event", "artifact_retention_consumers", "outcome", "retry_scheduled", "retry_after_ms", delay.Milliseconds(), "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, 5*time.Minute)
	}
}

// storageService serves the Storage page from the store the tools worker
// writes its measurements to.
func storageService(store any, engineID string) httpapi.StorageService {
	repository, ok := store.(storage.Repository)
	if !ok {
		return nil
	}
	return storage.Service{Repository: repository, EngineID: engineID}
}
