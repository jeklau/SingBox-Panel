package panel

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/protocol"
)

// ErrAgentOffline is returned when a command targets a disconnected agent.
var ErrAgentOffline = errors.New("agent offline")

const (
	hubWriteWait             = 10 * time.Second
	hubPongWait              = 90 * time.Second
	hubPingPeriod            = (hubPongWait * 9) / 10
	maxPanelAgentMessageSize = 16 << 20
	maxPanelAgentPayloadSize = 15 << 20
)

// Hub tracks live agent connections and brokers request/response commands.
type Hub struct {
	db        *gorm.DB
	conns     map[uint]*agentConn
	mu        sync.RWMutex
	live      *liveHub
	telemetry *liveTelemetryStore
	state     *keyedMutex[uint]
	// traffic buffers per-minute history and writes it in batches.
	traffic *trafficWriter

	// AfterRegister, if set, runs when an agent (re)registers — used to push the
	// latest config so a reconnecting server converges automatically.
	AfterRegister func(serverID uint)
	// AfterStatsCapabilityChange, if set, runs when a heartbeat reports a
	// sing-box version that crosses the stats API threshold (e.g. after an
	// in-place upgrade to 1.14), so the config can enable or drop the service.
	AfterStatsCapabilityChange func(serverID uint)
}

// NewHub builds a Hub bound to a database.
func NewHub(db *gorm.DB) *Hub {
	h := &Hub{
		db: db, conns: map[uint]*agentConn{}, live: newLiveHub(),
		telemetry: newLiveTelemetryStore(), state: newKeyedMutex[uint](),
		traffic: newTrafficWriter(db),
	}
	h.live.onSubscriberChange = func(serverID uint, active bool) {
		ttl := 0
		if active {
			ttl = 90
		}
		h.sendLiveMetrics(serverID, active, ttl)
	}
	return h
}

func (h *Hub) applyServerTelemetry(srv *model.Server) {
	if h == nil || srv == nil {
		return
	}
	h.telemetry.overlay(srv)
}

func (h *Hub) matchesConfigHash(serverID uint, hash string) bool {
	if h == nil || hash == "" {
		return false
	}
	ac := h.connection(serverID)
	if ac == nil {
		return false
	}
	ac.mu.Lock()
	matched := ac.configSHA256 != "" && ac.configSHA256 == hash
	ac.mu.Unlock()
	return matched
}

func (h *Hub) setConfigHash(serverID uint, hash string) {
	if h == nil {
		return
	}
	ac := h.connection(serverID)
	if ac == nil {
		return
	}
	ac.mu.Lock()
	ac.configSHA256 = hash
	ac.mu.Unlock()
}

func (h *Hub) sendLiveMetrics(serverID uint, enable bool, ttlSeconds int) {
	if h == nil {
		return
	}
	ac := h.connection(serverID)
	if ac == nil {
		return
	}
	ac.mu.Lock()
	supported := ac.capabilities["live_on_demand"]
	ac.mu.Unlock()
	if !supported {
		return
	}
	env, err := protocol.NewEnvelope(protocol.CmdLiveMetrics, "", protocol.LiveMetricsCmd{
		Enable:     enable,
		TTLSeconds: ttlSeconds,
	})
	if err != nil {
		return
	}
	select {
	case ac.send <- env:
	case <-ac.done:
	default:
	}
}

func (h *Hub) renewLiveMetrics(serverID uint) {
	h.sendLiveMetrics(serverID, true, 90)
}

func (h *Hub) sendMonitorConfig(serverID uint, cfg protocol.MonitorConfigCmd) {
	if h == nil {
		return
	}
	ac := h.connection(serverID)
	if ac == nil {
		return
	}
	ac.mu.Lock()
	supported := ac.capabilities["monitor_config"]
	ac.mu.Unlock()
	if !supported {
		return
	}
	env, err := protocol.NewEnvelope(protocol.CmdSetMonitorConfig, "", cfg)
	if err != nil {
		return
	}
	select {
	case ac.send <- env:
	case <-ac.done:
	default:
	}
}

// agentConn is one live agent WebSocket connection.
type agentConn struct {
	serverID uint
	remoteIP string
	conn     *websocket.Conn
	send     chan protocol.Envelope
	hub      *Hub
	done     chan struct{}
	stopped  chan struct{}

	mu           sync.Mutex
	pending      map[string]chan protocol.CommandResultEvt
	closed       bool
	configSHA256 string
	capabilities map[string]bool
}

// register installs a connection for a server, displacing any previous one.
func (h *Hub) register(serverID uint, remoteIP string, conn *websocket.Conn) *agentConn {
	ac := &agentConn{
		serverID:     serverID,
		remoteIP:     remoteIP,
		conn:         conn,
		send:         make(chan protocol.Envelope, 64),
		hub:          h,
		done:         make(chan struct{}),
		stopped:      make(chan struct{}),
		pending:      map[string]chan protocol.CommandResultEvt{},
		capabilities: map[string]bool{},
	}
	unlockState := h.state.lock(serverID)
	h.mu.Lock()
	old := h.conns[serverID]
	h.conns[serverID] = ac
	h.mu.Unlock()
	touchServerSeen(h.db, serverID, true)
	unlockState()
	if old != nil {
		old.close()
	}
	return ac
}

func (h *Hub) connection(serverID uint) *agentConn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.conns[serverID]
}

func (h *Hub) isCurrentConnection(serverID uint, ac *agentConn) bool {
	if ac == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.conns[serverID] == ac
}

func (h *Hub) unregister(ac *agentConn) {
	unlockState := h.state.lock(ac.serverID)
	defer unlockState()
	removed := false
	h.mu.Lock()
	if h.conns[ac.serverID] == ac {
		delete(h.conns, ac.serverID)
		removed = true
	}
	h.mu.Unlock()
	if removed {
		now := time.Now()
		h.telemetry.markOffline(ac.serverID, now)
		touchServerSeen(h.db, ac.serverID, false)
		h.live.publishTraffic(ac.serverID, nil)
	}
}

// IsOnline reports whether a server's agent is connected.
func (h *Hub) IsOnline(serverID uint) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.conns[serverID]
	return ok
}

// Disconnect closes a node connection after its database record has been
// deleted. A removed Agent cannot reconnect because its token no longer exists.
func (h *Hub) Disconnect(serverID uint) {
	h.mu.RLock()
	ac := h.conns[serverID]
	h.mu.RUnlock()
	if ac != nil {
		ac.close()
	}
}

// DisconnectAndWait closes the current connection and waits until its read
// pump has stopped. Deletion uses this before its final cleanup so an event
// already being persisted cannot recreate an orphan traffic row afterward.
func (h *Hub) DisconnectAndWait(ctx context.Context, serverID uint) error {
	h.mu.RLock()
	ac := h.conns[serverID]
	h.mu.RUnlock()
	if ac == nil {
		return nil
	}
	ac.close()
	if ac.stopped == nil {
		return nil
	}
	select {
	case <-ac.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// OnlineServerIDs returns the currently-connected server IDs.
func (h *Hub) OnlineServerIDs() []uint {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]uint, 0, len(h.conns))
	for id := range h.conns {
		out = append(out, id)
	}
	return out
}

// SendCommand sends a command to an agent and waits for its result. The caller
// controls the timeout via ctx.
func (h *Hub) SendCommand(ctx context.Context, serverID uint, t protocol.MessageType, payload any) (protocol.CommandResultEvt, error) {
	ac := h.connection(serverID)
	if ac == nil {
		return protocol.CommandResultEvt{}, ErrAgentOffline
	}
	return h.sendCommandToConnection(ctx, ac, t, payload)
}

func (h *Hub) sendCommandToConnection(ctx context.Context, ac *agentConn, t protocol.MessageType, payload any) (protocol.CommandResultEvt, error) {
	if ac == nil || !h.isCurrentConnection(ac.serverID, ac) {
		return protocol.CommandResultEvt{}, ErrAgentOffline
	}

	id := uuid.NewString()
	env, err := protocol.NewEnvelope(t, id, payload)
	if err != nil {
		return protocol.CommandResultEvt{}, err
	}

	ch := make(chan protocol.CommandResultEvt, 1)
	ac.mu.Lock()
	ac.pending[id] = ch
	ac.mu.Unlock()
	defer func() {
		ac.mu.Lock()
		delete(ac.pending, id)
		ac.mu.Unlock()
	}()

	select {
	case ac.send <- env:
	case <-ac.done:
		return protocol.CommandResultEvt{}, ErrAgentOffline
	case <-ctx.Done():
		return protocol.CommandResultEvt{}, ctx.Err()
	}

	select {
	case res := <-ch:
		if !res.OK {
			return res, errors.New(res.Error)
		}
		return res, nil
	case <-ac.done:
		return protocol.CommandResultEvt{}, ErrAgentOffline
	case <-ctx.Done():
		return protocol.CommandResultEvt{}, ctx.Err()
	}
}

// serve runs the read and write pumps until the connection ends.
func (ac *agentConn) serve() {
	if ac.stopped != nil {
		defer close(ac.stopped)
	}
	go ac.writePump()
	ac.readPump()
}

func (ac *agentConn) close() {
	ac.mu.Lock()
	if ac.closed {
		ac.mu.Unlock()
		return
	}
	ac.closed = true
	close(ac.done)
	ac.mu.Unlock()
	if ac.conn != nil {
		_ = ac.conn.Close()
	}
}

func (ac *agentConn) readPump() {
	defer func() {
		ac.close()
		ac.hub.unregister(ac)
	}()
	ac.conn.SetReadLimit(maxPanelAgentMessageSize)
	_ = ac.conn.SetReadDeadline(time.Now().Add(hubPongWait))
	ac.conn.SetPongHandler(func(string) error {
		return ac.conn.SetReadDeadline(time.Now().Add(hubPongWait))
	})
	registered := false
	for {
		_, data, err := ac.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = ac.conn.SetReadDeadline(time.Now().Add(hubPongWait))
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		if len(env.Payload) > maxPanelAgentPayloadSize {
			return
		}
		if !registered {
			if env.Type != protocol.EvtRegister {
				return
			}
			var event protocol.RegisterEvt
			if err := env.Decode(&event); err != nil {
				return
			}
			registered = true
			ac.hub.onRegister(ac, event)
			continue
		}
		if env.Type == protocol.EvtRegister {
			// Registration defines the connection identity and may trigger a config
			// push. It is valid exactly once as the first application message.
			return
		}
		if env.Type == protocol.EvtCommandResult {
			ac.routeResult(env)
			continue
		}
		ac.hub.handleEvent(ac, env)
	}
}

func (ac *agentConn) writePump() {
	ping := time.NewTicker(hubPingPeriod)
	defer ping.Stop()
	for {
		select {
		case <-ac.done:
			return
		case env := <-ac.send:
			_ = ac.conn.SetWriteDeadline(time.Now().Add(hubWriteWait))
			if err := ac.conn.WriteJSON(env); err != nil {
				ac.close()
				return
			}
		case <-ping.C:
			_ = ac.conn.SetWriteDeadline(time.Now().Add(hubWriteWait))
			if err := ac.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				ac.close()
				return
			}
		}
	}
}

func (ac *agentConn) routeResult(env protocol.Envelope) {
	var res protocol.CommandResultEvt
	if err := env.Decode(&res); err != nil {
		return
	}
	ac.mu.Lock()
	ch := ac.pending[env.ID]
	ac.mu.Unlock()
	if ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
}

// handleEvent persists a spontaneous agent event.
func (h *Hub) handleEvent(ac *agentConn, env protocol.Envelope) {
	unlock := h.state.lock(ac.serverID)
	defer unlock()
	if !h.isCurrentConnection(ac.serverID, ac) {
		return
	}
	serverID := ac.serverID
	switch env.Type {
	case protocol.EvtHeartbeat:
		var e protocol.HeartbeatEvt
		if env.Decode(&e) == nil {
			h.onHeartbeat(ac, e)
		}
	case protocol.EvtTraffic:
		var e protocol.TrafficEvt
		if env.Decode(&e) == nil && e.Traffic != nil {
			now := time.Now()
			h.telemetry.setTraffic(serverID, e.Traffic, now)
			if e.Traffic.AccountingVersion >= 2 {
				if report := e.Traffic.Report; report != nil {
					session, seq := report.Session, report.Sequence
					onAck := func() {
						if !h.isCurrentConnection(serverID, ac) {
							return
						}
						ack, err := protocol.NewEnvelope(protocol.EvtTrafficAck, "", protocol.TrafficAck{Session: session, Sequence: seq})
						if err == nil {
							select {
							case ac.send <- ack:
							case <-ac.done:
							default:
							} // the Agent will retry an unacknowledged batch
						}
					}
					if err := h.traffic.recordV2(serverID, e.Traffic, onAck); err != nil {
						log.Printf("traffic: record server %d: %v", serverID, err)
						return
					}
				}
			} else {
				if err := h.traffic.record(serverID, e.Traffic); err != nil {
					log.Printf("traffic: record server %d: %v", serverID, err)
					return
				}
			}
			// The live stream only needs node and port data; per-user deltas
			// stay out of its in-memory backlog.
			live := *e.Traffic
			live.Users = nil
			live.Report = nil
			if live.Unavailable {
				h.live.publishTraffic(serverID, nil)
			} else {
				h.live.publishTraffic(serverID, &live)
			}
		}
	case protocol.EvtHostMetrics:
		var e protocol.HostMetricsEvt
		if env.Decode(&e) == nil && e.Host != nil {
			now := time.Now()
			h.telemetry.setHostMetrics(serverID, now, e.Host)
			h.live.publishHost(serverID, e.Host)
		}
	case protocol.EvtNICTraffic:
		var e protocol.NICTrafficEvt
		if env.Decode(&e) == nil && e.Report != nil {
			session, seq := e.Report.Session, e.Report.Sequence
			onAck := func() {
				if !h.isCurrentConnection(serverID, ac) {
					return
				}
				ack, err := protocol.NewEnvelope(protocol.EvtNICTrafficAck, "", protocol.NICTrafficAck{Session: session, Sequence: seq})
				if err == nil {
					select {
					case ac.send <- ack:
					case <-ac.done:
					default:
					}
				}
			}
			if err := recordNICReport(h.db, serverID, e.Report, onAck); err != nil {
				log.Printf("nic traffic: record server %d: %v", serverID, err)
			}
		}
	case protocol.EvtLatency:
		var e protocol.LatencyReportEvt
		if env.Decode(&e) == nil && len(e.Samples) > 0 {
			if err := recordLatencySamples(h.db, serverID, e.Samples); err != nil {
				log.Printf("latency: record server %d: %v", serverID, err)
			}
		}
	case protocol.EvtProgress:
		var e protocol.ProgressEvt
		if env.Decode(&e) == nil {
			h.live.publishProgress(serverID, e)
		}
	case protocol.EvtLog:
		var e protocol.LogEvt
		if env.Decode(&e) == nil {
			h.live.publishLog(serverID, e)
			log.Printf("agent[%d] %s: %s", serverID, e.Level, e.Msg)
		}
	}
}

func (h *Hub) onRegister(ac *agentConn, e protocol.RegisterEvt) {
	unlock := h.state.lock(ac.serverID)
	defer unlock()
	if !h.isCurrentConnection(ac.serverID, ac) {
		return
	}
	serverID := ac.serverID
	now := time.Now()
	ac.mu.Lock()
	ac.configSHA256 = e.ConfigSHA256
	clear(ac.capabilities)
	for _, capName := range e.Capabilities {
		ac.capabilities[capName] = true
	}
	liveOnDemand := ac.capabilities["live_on_demand"]
	ac.mu.Unlock()

	h.telemetry.setRegistered(serverID, now, e.SingboxVersion)
	updates := map[string]any{
		"online":            true,
		"last_seen":         &now,
		"hostname":          e.Hostname,
		"os":                e.OS,
		"arch":              e.Arch,
		"kernel":            e.Kernel,
		"agent_version":     e.AgentVersion,
		"singbox_installed": e.SingboxInstalled,
		"singbox_version":   e.SingboxVersion,
		"agent_url":         e.PanelURL,
	}
	newIP, hasValidIP := normalizedIPv4(e.PublicIP)
	if hasValidIP {
		updates["public_ip"] = newIP
	}
	if ipv6, ok := normalizedIPv6(e.PublicIPv6); ok {
		updates["public_ipv6"] = ipv6
	}
	if e.CPUModel != "" {
		updates["cpu_model"] = trimRunes(e.CPUModel, 128)
	}
	if e.CPUCores > 0 {
		updates["cpu_cores"] = e.CPUCores
	}
	if e.Virtualization != "" {
		updates["virtualization"] = trimRunes(e.Virtualization, 32)
	}
	if len(e.NetworkInterfaces) > 0 {
		if raw, err := json.Marshal(e.NetworkInterfaces); err == nil {
			updates["network_interfaces"] = string(raw)
		}
	}
	if e.DefaultInterface != "" && validNICInterfaceName(e.DefaultInterface) {
		updates["default_interface"] = e.DefaultInterface
	}

	// Only invalidate ControlPlaneSnapshot if fields that affect routing,
	// subscription addresses, or sing-box stats capabilities changed.
	var prev model.Server
	structuralChange := true
	if h.db.Select("public_ip", "singbox_installed", "singbox_version").First(&prev, serverID).Error == nil {
		ipChanged := hasValidIP && prev.PublicIP != newIP
		structuralChange = ipChanged ||
			prev.SingboxInstalled != e.SingboxInstalled ||
			prev.SingboxVersion != e.SingboxVersion
	}
	updateDB := h.db
	if !structuralChange {
		updateDB = withoutCacheInvalidation(h.db)
	}
	updateDB.Model(&model.Server{}).Where("id = ?", serverID).Updates(updates)

	if liveOnDemand {
		active := h.live.hasSubscribers(serverID)
		ttl := 0
		if active {
			ttl = 90
		}
		h.sendLiveMetrics(serverID, active, ttl)
	}
	if h.AfterRegister != nil {
		h.AfterRegister(serverID)
	}
}

func (h *Hub) onHeartbeat(ac *agentConn, e protocol.HeartbeatEvt) {
	if !h.isCurrentConnection(ac.serverID, ac) {
		return
	}
	serverID := ac.serverID
	now := time.Now()
	prevVersion, hadVersion := h.telemetry.setHeartbeat(serverID, now, e)
	if e.Host != nil {
		h.live.publishHost(serverID, e.Host)
	}

	capabilityChanged := false
	if e.SingboxVersion != "" {
		if !hadVersion {
			var previous model.Server
			if h.db.Select("singbox_version").First(&previous, serverID).Error == nil {
				prevVersion = previous.SingboxVersion
				hadVersion = true
			}
		}
		if !hadVersion || prevVersion != e.SingboxVersion {
			if hadVersion && statsAPISupported(prevVersion) != statsAPISupported(e.SingboxVersion) {
				capabilityChanged = true
			}
			h.db.Model(&model.Server{}).Where("id = ?", serverID).Updates(map[string]any{
				"singbox_version":   e.SingboxVersion,
				"singbox_installed": true,
			})
		}
	}
	if capabilityChanged && h.AfterStatsCapabilityChange != nil {
		h.AfterStatsCapabilityChange(serverID)
	}
	h.telemetry.setTraffic(serverID, e.Traffic, now)
	if e.Traffic != nil && e.Traffic.AccountingVersion < 2 {
		if err := h.traffic.record(serverID, e.Traffic); err != nil {
			log.Printf("traffic: record server %d: %v", serverID, err)
		}
	}
	if e.Traffic == nil {
		h.live.publishTraffic(serverID, nil)
	}
}
