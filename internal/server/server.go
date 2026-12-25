package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/bridge"
	"github.com/Audacity88/eyrie-router/internal/commander"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
	"github.com/Audacity88/eyrie-router/internal/project"
	"github.com/Audacity88/eyrie-router/internal/reviewops"
)

// Server is the Eyrie web dashboard backend.
type Server struct {
	cfg    config.Config
	mux    *http.ServeMux
	server *http.Server
	hidden *config.HiddenStore
	events *EventBus
	vault  *config.KeyVault

	httpCancel context.CancelFunc

	// WHY cached stores: Handlers previously called NewStore() per request
	// (38 call sites across projects.go, instances.go, hierarchy.go). Each
	// call does os.UserHomeDir() + os.MkdirAll(). These are initialized
	// once in New() and shared across all requests. Thread safety is handled
	// by each store's internal RWMutex.
	projectStore  *project.Store
	chatStore     *project.ChatStore
	instanceStore *instance.Store
	reviewStore   *reviewops.Store
	githubClient  *reviewops.GitHubClient

	codexLifecycleLocks sync.Map // map[instance ID]*sync.Mutex

	// commander is the built-in LLM-driven orchestrator. The user chats
	// with it directly via /api/commander/chat. It has direct access to
	// the project store via its tool registry.
	//
	// May be nil at startup if no API key is configured. The handler
	// guard (commanderAvailable) attempts lazy initialization on each
	// request so the user can add a key via the Settings page and the
	// commander comes online without a server restart.
	commander   *commander.Commander
	commanderMu sync.Mutex

	// activeChats stores cancel functions for in-flight project chat
	// orchestrations. Keyed by project ID. Used by the stop endpoint
	// to cancel the detached agent context.
	activeChats sync.Map // map[string]context.CancelFunc

	// pairAttempted tracks which agents we've already tried to auto-pair
	// so we don't spawn goroutines on every discovery poll.
	pairAttempted sync.Map // map[string]bool

	// chief is the Chief front door (see chief.go). nil when the bridge
	// is not configured.
	chief              *bridge.Service
	mailboxStore       *mailbox.Store
	ownMailbox         bool
	mailboxMu          sync.Mutex
	mailboxClosing     bool
	mailboxConnections map[string]context.CancelFunc
	mailboxWG          sync.WaitGroup
	approvals          *approvalRelay
	captainActions     *captainActions // S2-07 fixture only; live use disabled

	pickerApprovals *approvals.Store
	// Bootstrap capabilities come only from the local browser launcher.
	pickerDecisionSession *pickerDecisionSession
	pickerBrowserLaunch   func(context.Context, string) error

	codexWorkerMu     sync.Mutex
	codexWorkers      map[string]*codexWorkerJob
	codexWorkerClosed bool
	codexWorkerStore  *codexWorkerStore
}

func New(cfg config.Config) (*Server, error) {
	hidden, err := config.NewHiddenStore()
	if err != nil {
		slog.Warn("failed to load hidden sessions store", "error", err)
		hidden = nil
	}
	vault, err := config.NewKeyVault()
	if err != nil {
		slog.Warn("failed to load key vault", "error", err)
		vault = config.GetKeyVault() // fallback to singleton (empty if both fail)
	}
	projStore, err := project.NewStore()
	if err != nil {
		return nil, fmt.Errorf("project store: %w", err)
	}
	chatSt, err := project.NewChatStore()
	if err != nil {
		return nil, fmt.Errorf("chat store: %w", err)
	}
	instStore, err := instance.NewStore()
	if err != nil {
		return nil, fmt.Errorf("instance store: %w", err)
	}
	reviewStore, err := reviewops.NewStore()
	if err != nil {
		return nil, fmt.Errorf("review store: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("approvals directory unavailable")
	}
	approvalDB, err := approvals.Open(filepath.Join(home, ".eyrie", "approvals", "approvals.db"), approvals.Options{})
	if err != nil {
		return nil, fmt.Errorf("approvals store unavailable")
	}
	s := &Server{
		approvals:     newApprovalRelay(approvalDB),
		cfg:           cfg,
		hidden:        hidden,
		vault:         vault,
		events:        NewEventBus(),
		projectStore:  projStore,
		chatStore:     chatSt,
		instanceStore: instStore,
		reviewStore:   reviewStore,
		githubClient:  reviewops.NewGitHubClient(),
	}
	s.pickerDecisionSession = &pickerDecisionSession{}
	s.pickerBrowserLaunch = openPickerBrowser
	workerHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if err := s.initCodexWorkers(filepath.Join(workerHome, ".eyrie", "workers", "codex.db")); err != nil {
		return nil, fmt.Errorf("worker store: %w", err)
	}
	mailPath, err := mailbox.DefaultPath()
	if err != nil {
		return nil, err
	}
	s.mailboxStore, err = mailbox.Open(mailPath, mailbox.Options{})
	if err != nil {
		return nil, fmt.Errorf("mailbox store: %w", err)
	}
	s.ownMailbox = true
	s.pickerApprovals, err = approvals.Open(filepath.Join(workerHome, ".eyrie", "approvals", "picker.db"), approvals.Options{})
	if err != nil {
		_ = s.codexWorkerStore.close()
		return nil, fmt.Errorf("picker approvals: %w", err)
	}
	// Commander is constructed AFTER s is populated so its tools can
	// receive method values of server methods (runDiscovery, send, etc.).
	// Method values close over the receiver pointer, so the callbacks
	// will have access to the fully-initialized server when invoked.
	cmd, err := commander.NewDefault(commander.DefaultConfig{
		Projects:      projStore,
		Chat:          chatSt,
		Discovery:     s.runDiscovery,
		SendToProject: s.sendCommanderMessageToProject,
		RestartAgent:  s.restartAgentByName,
		Vault:         vault,
	})
	if err != nil {
		// Non-fatal: the server runs without a commander. The chat
		// endpoints return 503 and the UI shows a "configure API key"
		// card. The user can set a key via the Settings page and restart.
		slog.Warn("commander unavailable (set OPENROUTER_API_KEY or ANTHROPIC_API_KEY)", "error", err)
	}
	s.commander = cmd // may be nil
	s.mux = http.NewServeMux()
	s.registerRoutes()
	s.server = &http.Server{
		Handler:      managementHandler(s.mux, cfg.Dashboard.Host),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 0, // SSE streams need unbounded writes
		IdleTimeout:  60 * time.Second,
	}
	s.initHTTPContext()
	return s, nil
}

func (s *Server) registerRoutes() {
	s.registerCaptainActions()
	s.registerChiefRoutes()
	s.mux.HandleFunc("GET /api/projects/{id}/approvals", loopbackApprovalPeer(s.handleListApprovals))
	s.mux.HandleFunc("POST /api/projects/{id}/approvals/{aid}", localApprovalUI(s.handleDecideApproval))
	s.mux.HandleFunc("POST /api/agents/{name}/workers/read-only", s.handleCodexWorker)
	s.mux.HandleFunc("GET /api/codex-workers/{attempt}", s.handleCodexWorkerStatus)
	s.mux.HandleFunc("GET /api/codex-worker-requests/{request}", s.handleCodexWorkerRequest)
	s.mux.HandleFunc("POST /api/codex-workers/{attempt}/cancel", s.handleCodexWorkerStatus)
	s.registerRealtimeMailboxRoutes()
	s.mux.HandleFunc("GET /api/agents", s.handleListAgents)
	s.mux.HandleFunc("GET /api/agents/status", loopbackOnly(s.handleAgentsStatus))
	s.mux.HandleFunc("GET /api/agents/{name}/config", s.handleAgentConfig)
	s.mux.HandleFunc("POST /api/agents/{name}/{action}", s.handleAgentAction)
	s.mux.HandleFunc("GET /api/agents/{name}/logs", s.handleAgentLogs)
	s.mux.HandleFunc("GET /api/agents/{name}/activity", s.handleAgentActivity)
	s.mux.HandleFunc("GET /api/agents/{name}/sessions", s.handleAgentSessions)
	s.mux.HandleFunc("POST /api/agents/{name}/sessions", s.handleCreateSession)
	s.mux.HandleFunc("GET /api/agents/{name}/sessions/{session}/messages", s.handleAgentMessages)
	s.mux.HandleFunc("POST /api/agents/{name}/chat", s.handleAgentChat)
	s.mux.HandleFunc("DELETE /api/agents/{name}/sessions/{session}", s.handleDeleteSession)
	s.mux.HandleFunc("POST /api/agents/{name}/sessions/{session}/reset", s.handleResetSession)
	s.mux.HandleFunc("DELETE /api/agents/{name}/sessions/{session}/destroy", s.handleDestroySession)
	s.mux.HandleFunc("POST /api/agents/{name}/sessions/{session}/hide", s.handleHideSession)
	s.mux.HandleFunc("POST /api/agents/{name}/sessions/{session}/unhide", s.handleUnhideSession)
	s.mux.HandleFunc("PUT /api/agents/{name}/config", s.handleAgentConfigUpdate)
	s.mux.HandleFunc("POST /api/agents/{name}/config/validate", s.handleAgentConfigValidate)
	s.mux.HandleFunc("GET /api/agents/{name}/terminal/ws", s.handleTerminal)
	s.mux.HandleFunc("GET /api/terminal/ws", s.handleShellTerminal)
	s.mux.HandleFunc("GET /api/agents/{name}/models", s.handleAgentModels)
	s.mux.HandleFunc("PUT /api/agents/{name}/display-name", s.handleUpdateDisplayName)

	// Registry and install endpoints
	s.mux.HandleFunc("GET /api/registry/frameworks", s.handleListFrameworks)
	s.mux.HandleFunc("GET /api/registry/frameworks/{id}", s.handleFrameworkDetail)
	s.mux.HandleFunc("POST /api/registry/install", s.handleInstallFramework)
	s.mux.HandleFunc("GET /api/registry/install/status", s.handleInstallStatus)
	s.mux.HandleFunc("GET /api/registry/install/{id}/logs", s.handleInstallLogs)
	s.mux.HandleFunc("POST /api/registry/uninstall", s.handleUninstallFramework)
	s.mux.HandleFunc("GET /api/registry/frameworks/{id}/config", s.handleFrameworkConfigRead)
	s.mux.HandleFunc("PUT /api/registry/frameworks/{id}/config", s.handleFrameworkConfigPatch)
	s.mux.HandleFunc("GET /api/registry/frameworks/{id}/health", s.handleFrameworkHealthProxy)

	// API reference (self-documenting, consumed by agents)
	s.mux.HandleFunc("GET /api/reference", s.handleAPIReference)

	// Instance endpoints
	s.mux.HandleFunc("GET /api/instances", s.handleListInstances)
	s.mux.HandleFunc("POST /api/instances", s.handleCreateInstance)
	s.mux.HandleFunc("GET /api/instances/{id}", s.handleGetInstance)
	s.mux.HandleFunc("PUT /api/instances/{id}", s.handleUpdateInstance)
	s.mux.HandleFunc("DELETE /api/instances/{id}", s.handleDeleteInstance)
	s.mux.HandleFunc("POST /api/instances/migrate", s.handleMigrateInstances)
	s.mux.HandleFunc("POST /api/instances/{id}/{action}", s.handleInstanceAction)

	// Project endpoints
	s.mux.HandleFunc("GET /api/projects", s.handleListProjects)
	s.mux.HandleFunc("POST /api/projects", s.handleCreateProject)
	s.mux.HandleFunc("GET /api/projects/{id}", s.handleGetProject)
	s.mux.HandleFunc("PUT /api/projects/{id}", s.handleUpdateProject)
	s.mux.HandleFunc("PUT /api/projects/{id}/targets", s.handleSetProjectTargets)
	s.mux.HandleFunc("POST /api/projects/{id}/targets/{target}/{action}", s.handleProjectTargetAction)
	s.mux.HandleFunc("DELETE /api/projects/{id}", s.handleDeleteProject)
	s.mux.HandleFunc("POST /api/projects/{id}/agents", s.handleAddProjectAgent)
	s.mux.HandleFunc("DELETE /api/projects/{id}/agents/{instanceId}", s.handleRemoveProjectAgent)
	s.mux.HandleFunc("GET /api/projects/{id}/chat", s.handleProjectChatMessages)
	s.mux.HandleFunc("POST /api/projects/{id}/chat", s.handleProjectChatSend)
	s.mux.HandleFunc("GET /api/projects/{id}/chat/status", s.handleProjectChatStatus)
	s.mux.HandleFunc("POST /api/projects/{id}/chat/stop", s.handleProjectChatStop)
	s.mux.HandleFunc("DELETE /api/projects/{id}/chat", s.handleProjectChatClear)
	s.mux.HandleFunc("POST /api/projects/{id}/reset", s.handleProjectReset)
	s.mux.HandleFunc("POST /api/projects/{id}/share-branch", s.handleShareBranch)
	s.mux.HandleFunc("GET /api/projects/{id}/activity", s.handleProjectActivity)
	s.mux.HandleFunc("GET /api/projects/{id}/events", s.handleProjectEvents)
	s.mux.HandleFunc("POST /api/review-tasks", s.handleCreateReviewTask)
	s.mux.HandleFunc("GET /api/review-tasks", s.handleListReviewTasks)
	s.mux.HandleFunc("GET /api/review-tasks/{id}", s.handleGetReviewTask)
	s.mux.HandleFunc("POST /api/review-tasks/{id}/run", s.handleRunReviewTask)
	s.mux.HandleFunc("GET /api/review-tasks/{id}/artifacts", s.handleListReviewTaskArtifacts)

	// Commander (built-in LLM orchestrator — the user's chat surface)
	s.mux.HandleFunc("POST /api/commander/chat", s.handleCommanderChat)
	s.mux.HandleFunc("GET /api/commander/history", s.handleCommanderHistory)
	s.mux.HandleFunc("DELETE /api/commander/history", s.handleCommanderClear)
	s.mux.HandleFunc("POST /api/commander/confirm/{id}", s.handleCommanderConfirm)
	s.mux.HandleFunc("GET /api/commander/status", s.handleCommanderStatus)
	s.mux.HandleFunc("DELETE /api/commander/always/{key}", s.handleCommanderRevokeAlways)
	s.mux.HandleFunc("GET /api/commander/memory", s.handleCommanderMemory)

	// Metrics
	s.mux.HandleFunc("GET /api/metrics", s.handleMetrics)

	// Hierarchy endpoints
	s.mux.HandleFunc("GET /api/hierarchy", s.handleGetHierarchy)
	s.mux.HandleFunc("GET /api/hierarchy/commander", s.handleGetCommander)
	s.mux.HandleFunc("POST /api/projects/{id}/captain/brief", s.handleBriefCaptain)

	// Local file-backed agent mesh
	s.mux.HandleFunc("GET /api/mesh/status", s.handleMeshStatus)
	s.mux.HandleFunc("GET /api/command-room", s.handleCommandRoom)
	s.mux.HandleFunc("POST /api/command-room/dispatch", s.handleCommandRoomDispatch)

	// Key vault endpoints
	s.mux.HandleFunc("GET /api/keys", s.handleListKeys)
	s.mux.HandleFunc("PUT /api/keys/{provider}", s.handleSetKey)
	s.mux.HandleFunc("DELETE /api/keys/{provider}", s.handleDeleteKey)
	s.mux.HandleFunc("POST /api/keys/{provider}/validate", s.handleValidateKey)

	// Persona endpoints (also aliased under /api/registry/ for consistency)
	s.mux.HandleFunc("GET /api/registry/personas", s.handleListPersonas)
	s.mux.HandleFunc("GET /api/personas", s.handleListPersonas)
	s.mux.HandleFunc("GET /api/personas/categories", s.handleListCategories)
	s.mux.HandleFunc("GET /api/personas/{id}", s.handleGetPersona)
	s.mux.HandleFunc("POST /api/personas/install", s.handleInstallPersona)
	s.mux.HandleFunc("PUT /api/personas/{id}", s.handleUpdatePersona)
	s.mux.HandleFunc("DELETE /api/personas/{id}", s.handleDeletePersona)
	s.registerPickerRoutes()

	// Serve embedded frontend
	distFS, err := fs.Sub(staticFS, staticRoot)
	if err != nil {
		slog.Error("failed to create sub filesystem for static assets", "error", err)
		return
	}
	fileServer := http.FileServer(http.FS(distFS))
	s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		// For SPA routing: serve index.html for paths that don't match a file
		path := r.URL.Path
		if path != "/" {
			// Try to open the file; if it doesn't exist, serve index.html
			f, err := distFS.Open(path[1:]) // strip leading /
			if err != nil {
				r.URL.Path = "/"
			} else {
				f.Close()
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}

// Initialise before Serve so every HTTP connection inherits a context that
// shutdown can cancel, including connections accepted just before shutdown.
func (s *Server) initHTTPContext() {
	ctx, cancel := context.WithCancel(context.Background())
	s.httpCancel = cancel
	s.server.BaseContext = func(net.Listener) context.Context { return ctx }
}

func (s *Server) Start() error {
	addr := fmt.Sprintf("%s:%d", s.cfg.Dashboard.Host, s.cfg.Dashboard.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.Join(fmt.Errorf("listen %s: %w", addr, err), s.Shutdown(context.Background()))
	}

	return s.serveHTTP(ln)
}

func (s *Server) serveHTTP(ln net.Listener) error {
	err := s.server.Serve(ln)
	// A failed listener must not leave workers without supervision or retain
	// store ownership after verified shutdown.
	return errors.Join(err, s.Shutdown(context.Background()))
}

func (s *Server) Shutdown(ctx context.Context) error {
	if err := s.stopCodexWorkers(ctx); err != nil {
		return err
	}
	if err := s.stopMailboxStreams(ctx); err != nil {
		return err
	}
	// SSE handlers wait on request cancellation, which HTTP Shutdown alone
	// does not signal. Workers have separate supervision contexts.
	if s.httpCancel != nil {
		s.httpCancel()
	}
	httpCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := s.server.Shutdown(httpCtx)
	if err != nil {
		// A blocked writer or handler must not hold shutdown indefinitely.
		if closeErr := s.server.Close(); closeErr != nil {
			return errors.Join(err, closeErr)
		}
	}
	if s.codexWorkerStore != nil {
		err = errors.Join(err, s.codexWorkerStore.close())
	}
	if err == nil && s.ownMailbox {
		err = s.mailboxStore.Close()
	}
	if s.approvals != nil {
		err = errors.Join(err, s.approvals.store.Close())
	}
	if s.pickerApprovals != nil {
		err = errors.Join(err, s.pickerApprovals.Close())
	}
	return err
}

// runDiscovery is a helper used by API handlers. After discovery, it
// triggers auto-pairing for any alive ZeroClaw agents that lack a token.
func (s *Server) runDiscovery(ctx context.Context) discovery.Result {
	result := discovery.Run(ctx, s.cfg)

	// Auto-pair alive ZeroClaw agents that have no token. The attempt map
	// prevents concurrent pairing goroutines for the same agent. On failure,
	// the entry is cleared so the next discovery cycle retries.
	for _, ar := range result.Agents {
		if ar.Alive && ar.Agent.Framework == adapter.FrameworkZeroClaw && ar.Agent.Token == "" {
			if _, loaded := s.pairAttempted.LoadOrStore(discovery.AgentID(ar.Agent), true); !loaded {
				agentName := discovery.AgentID(ar.Agent)
				agentPort := ar.Agent.Port
				go func() {
					autoPairZeroClaw(agentName, agentPort)
					// Check if token was actually stored — if not, clear
					// the flag so we retry on next discovery cycle.
					if ts, err := config.NewTokenStore(); err == nil {
						if ts.Get(agentName) == "" {
							s.pairAttempted.Delete(agentName)
						}
					}
				}()
			}
		}
	}

	return result
}

// managementHandler is the full middleware stack for the management API:
// browserGuard (Host/Origin/fetch-metadata, see browser_guard.go) around
// the localhost CORS wrapper around the route mux.
func managementHandler(mux http.Handler, bindHost string) http.Handler {
	return newBrowserGuard(corsHandler(mux), bindHost)
}

// corsHandler wraps a handler with CORS headers. Only localhost origins are
// reflected (for Vite dev server). In production the frontend is same-origin
// so no CORS header is needed. Non-matching origins get no CORS header,
// causing the browser to block the cross-origin request.
func corsHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && isLocalhostOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isLocalhostOrigin checks whether an Origin header refers to a localhost address.
func isLocalhostOrigin(origin string) bool {
	// Match http://localhost:*, http://127.0.0.1:*, http://[::1]:*
	for _, prefix := range []string{
		"http://localhost", "https://localhost",
		"http://127.0.0.1", "https://127.0.0.1",
		"http://[::1]", "https://[::1]",
	} {
		if origin == prefix || len(origin) > len(prefix) && origin[:len(prefix)] == prefix && origin[len(prefix)] == ':' {
			return true
		}
	}
	return false
}
