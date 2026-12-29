package rpc

import (
	"encoding/json"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

type pathFindUpdateTarget struct {
	connection *websocketConnection
	session    *PathFindSession
	generation uint64
}

func (s *PathFindSession) validate(view types.LedgerStateView) *rpcerrors.RpcError {
	return handlers.ValidatePathFindAccounts(view, s.srcAccount, s.dstAccount, s.dstAmount, s.convertAll, "path_find")
}

func (ws *WebSocketServer) executePathFind(wsConn *websocketConnection, ctx *types.RpcContext, cmd types.WebSocketCommand) (any, *rpcerrors.RpcError) {
	if rpcErr := handlers.RequirePathSearch(ctx); rpcErr != nil {
		return nil, rpcErr
	}
	var params map[string]json.RawMessage
	if len(cmd.Params) == 0 || json.Unmarshal(cmd.Params, &params) != nil {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	rawSubcommand, exists := params["subcommand"]
	if !exists {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	var subcommand *string
	if err := json.Unmarshal(rawSubcommand, &subcommand); err != nil || subcommand == nil {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	wsConn.SetAPIVersion(ctx.ApiVersion)

	switch *subcommand {
	case "create":
		ctx.LoadCost = uint32(resource.FeeHeavyBurdenRPC().Cost())
		return ws.executePathFindCreate(wsConn, ctx, cmd)
	case "close":
		return ws.executePathFindClose(wsConn, ctx, cmd)
	case "status":
		return ws.executePathFindStatus(wsConn, ctx, cmd)
	default:
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
}

// executePathFindCreate creates a new persistent pathfinding session.
// Any existing session on this connection is replaced (matching rippled).
func (ws *WebSocketServer) executePathFindCreate(wsConn *websocketConnection, ctx *types.RpcContext, cmd types.WebSocketCommand) (any, *rpcerrors.RpcError) {
	ws.bindPathFindRefreshManager(wsConn)
	wsConn.clearPathFindSession()

	session, rpcErr := ParseAndCreateSession(cmd.Params, cmd.ID)
	if rpcErr != nil {
		return nil, rpcErr
	}

	if ctx.Services == nil || ctx.Services.Ledger() == nil {
		return nil, rpcerrors.NewRpcError(rpcerrors.RpcNO_CURRENT, "noCurrent", "noCurrent",
			"No closed ledger available")
	}
	session.setSearchLevelMax(ctx.Services.Capabilities().PathSearchMax)
	view, err := ctx.Services.LedgerViews().GetClosedLedgerView()
	if err != nil {
		return nil, rpcerrors.NewRpcError(rpcerrors.RpcNO_CURRENT, "noCurrent", "noCurrent",
			"No closed ledger available")
	}
	if rpcErr := session.validate(view); rpcErr != nil {
		return nil, rpcErr
	}

	result := session.Compute(view, true)
	if result != nil && !result.Failed {
		ctx.ChargeAdditional(resource.FeePathFind(result.SourceAssetCount))
	}
	event := session.CommitResult(result, false)

	wsConn.installPathFindSession(session)
	ws.queuePathFindSessions(ws.pathFindCreateView(wsConn, ctx.Services), wsConn)

	return event, nil
}

// executePathFindClose closes the active pathfinding session on this connection.
func (ws *WebSocketServer) executePathFindClose(wsConn *websocketConnection, _ *types.RpcContext, _ types.WebSocketCommand) (any, *rpcerrors.RpcError) {
	session := wsConn.clearPathFindSession()

	if session == nil {
		return nil, rpcerrors.RpcErrorNoPathRequest()
	}

	return pathFindCommandResult(session.Close())
}

// executePathFindStatus returns the current status of the active pathfinding session.
func (ws *WebSocketServer) executePathFindStatus(wsConn *websocketConnection, _ *types.RpcContext, _ types.WebSocketCommand) (any, *rpcerrors.RpcError) {
	wsConn.mutex.RLock()
	session := wsConn.pathFindSession
	wsConn.mutex.RUnlock()

	if session == nil {
		return nil, rpcerrors.RpcErrorNoPathRequest()
	}

	return pathFindCommandResult(session.Status())
}

func pathFindCommandResult(event *PathFindEvent) (any, *rpcerrors.RpcError) {
	err := event.rpcErr
	if err == nil {
		return event, nil
	}
	if event.Closed {
		err = err.WithExtra(map[string]any{"closed": true})
	}
	return nil, err
}

// UpdatePathFindSessions snapshots active sessions and queues one bounded,
// asynchronous refresh generation. The ledger-close callback must not perform
// ledger-view acquisition or path computation itself.
func (ws *WebSocketServer) UpdatePathFindSessions(getView func() (types.LedgerStateView, error)) {
	ws.queuePathFindSessions(getView, nil)
}

func (ws *WebSocketServer) queuePathFindSessions(getView func() (types.LedgerStateView, error), additional *websocketConnection) {
	manager := ws.ensurePathFindRefreshManager()
	ws.connectionsMutex.RLock()
	var targets []pathFindUpdateTarget
	seen := make(map[*websocketConnection]struct{}, len(ws.connections)+1)
	for _, conn := range ws.connections {
		seen[conn] = struct{}{}
		ws.bindPathFindRefreshManager(conn)
		if target, ok := conn.snapshotPathFindUpdate(); ok {
			targets = append(targets, target)
		}
	}
	ws.connectionsMutex.RUnlock()
	if _, exists := seen[additional]; additional != nil && !exists {
		ws.bindPathFindRefreshManager(additional)
		if target, ok := additional.snapshotPathFindUpdate(); ok {
			targets = append(targets, target)
		}
	}

	manager.enqueue(getView, targets)
}

func (ws *WebSocketServer) pathFindCreateView(conn *websocketConnection, services *types.ServiceGraph) func() (types.LedgerStateView, error) {
	current := currentPathFindView(services)
	ledger := services.Ledger()
	source, ok := ledger.(types.LedgerShortcutSource)
	if !ok {
		return current
	}
	return func() (types.LedgerStateView, error) {
		// A new validated ledger takes priority over an open-ledger refresh.
		seq := ledger.GetValidatedLedgerIndex()
		if seq == 0 || ws.ensurePathFindRefreshManager().refreshingLedger(seq) {
			return current()
		}
		view, _, err := source.GetLedgerViewByShortcut(conn.Context(), "validated")
		return view, err
	}
}

func currentPathFindView(services *types.ServiceGraph) func() (types.LedgerStateView, error) {
	return func() (types.LedgerStateView, error) {
		ledger := services.Ledger()
		if source, ok := ledger.(types.LedgerViewSource); ok {
			view, _, err := source.GetOpenLedgerView()
			return view, err
		}
		return services.LedgerViews().GetClosedLedgerView()
	}
}
func (c *websocketConnection) clearPathFindSession() *PathFindSession {
	c.mutex.Lock()
	session := c.pathFindSession
	generation := c.pathFindGeneration
	manager := c.pathFindRefresh
	c.pathFindSession = nil
	c.pathFindGeneration++
	c.mutex.Unlock()
	if manager != nil && session != nil {
		manager.cancel(c, session, generation)
	}
	return session
}
func (c *websocketConnection) installPathFindSession(session *PathFindSession) {
	c.mutex.Lock()
	previous := c.pathFindSession
	previousGeneration := c.pathFindGeneration
	manager := c.pathFindRefresh
	c.pathFindSession = session
	c.pathFindStopped = false
	c.pathFindGeneration++
	c.mutex.Unlock()
	if manager != nil && previous != nil {
		manager.cancel(c, previous, previousGeneration)
	}
}
func (ws *WebSocketServer) ensurePathFindRefreshManager() *pathFindRefreshManager {
	ws.pathFindRefreshMu.Lock()
	defer ws.pathFindRefreshMu.Unlock()
	if ws.pathFindRefresh == nil {
		ws.pathFindRefresh = newPathFindRefreshManager(ws)
	}
	return ws.pathFindRefresh
}
func (ws *WebSocketServer) bindPathFindRefreshManager(conn *websocketConnection) {
	manager := ws.ensurePathFindRefreshManager()
	conn.mutex.Lock()
	if conn.pathFindRefresh == nil {
		conn.pathFindRefresh = manager
	}
	conn.mutex.Unlock()
}
func (c *websocketConnection) snapshotPathFindUpdate() (pathFindUpdateTarget, bool) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()

	if c.pathFindSession == nil || c.pathFindStopped {
		return pathFindUpdateTarget{}, false
	}
	return pathFindUpdateTarget{
		connection: c,
		session:    c.pathFindSession,
		generation: c.pathFindGeneration,
	}, true
}
func (target pathFindUpdateTarget) beginRefresh() (*resource.Consumer, bool) {
	c := target.connection
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.pathFindSession != target.session || c.pathFindGeneration != target.generation {
		return nil, false
	}
	if c.resourceConsumer.Warn() {
		c.pathFindStopped = true
		c.pathFindGeneration++
		return nil, false
	}
	return c.resourceConsumer.Retain(), true
}
func (target pathFindUpdateTarget) current() bool {
	target.connection.mutex.RLock()
	defer target.connection.mutex.RUnlock()
	return target.connection.pathFindSession == target.session &&
		target.connection.pathFindGeneration == target.generation
}
