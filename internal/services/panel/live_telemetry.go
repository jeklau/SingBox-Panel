package panel

import (
	"sync"
	"time"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/protocol"
)

// serverTelemetry holds ephemeral runtime metrics reported by a connected
// Agent. These values have no durability requirement across panel restarts
// (which reset every server offline anyway), so keeping them in memory avoids
// high-frequency SQLite writes on every heartbeat and 3-second traffic tick.
type serverTelemetry struct {
	hasHost       bool
	lastSeen      time.Time
	load1         float64
	memUsed       uint64
	memTotal      uint64
	uptime        int64
	singboxActive bool

	hasSingboxVersion bool
	singboxVersion    string

	hasTraffic            bool
	trafficAvailable      bool
	trafficUploadRate     uint64
	trafficDownloadRate   uint64
	trafficTCPConnections int
	trafficUDPConnections int
	trafficUpdatedAt      *time.Time
	trafficRemoteUpload   uint64
	trafficRemoteDownload uint64
}

type liveTelemetryStore struct {
	mu      sync.RWMutex
	entries map[uint]*serverTelemetry
}

func newLiveTelemetryStore() *liveTelemetryStore {
	return &liveTelemetryStore{entries: make(map[uint]*serverTelemetry)}
}

func (s *liveTelemetryStore) getOrCreateLocked(serverID uint) *serverTelemetry {
	e := s.entries[serverID]
	if e == nil {
		e = &serverTelemetry{}
		s.entries[serverID] = e
	}
	return e
}

func (s *liveTelemetryStore) setRegistered(serverID uint, now time.Time, singboxVersion string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.getOrCreateLocked(serverID)
	e.lastSeen = now
	e.hasSingboxVersion = true
	e.singboxVersion = singboxVersion
}

func (s *liveTelemetryStore) setHeartbeat(serverID uint, now time.Time, evt protocol.HeartbeatEvt) (prevVersion string, hadVersion bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.getOrCreateLocked(serverID)
	e.hasHost = true
	e.lastSeen = now
	e.load1 = evt.Load1
	e.memUsed = evt.MemUsed
	e.memTotal = evt.MemTotal
	e.uptime = evt.Uptime
	e.singboxActive = evt.SingboxActive
	prevVersion, hadVersion = e.singboxVersion, e.hasSingboxVersion
	if evt.SingboxVersion != "" {
		e.hasSingboxVersion = true
		e.singboxVersion = evt.SingboxVersion
	}
	return prevVersion, hadVersion
}

func (s *liveTelemetryStore) setSingboxVersion(serverID uint, version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.getOrCreateLocked(serverID)
	e.hasSingboxVersion = true
	e.singboxVersion = version
}

func (s *liveTelemetryStore) setSingboxUninstalled(serverID uint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[serverID]; e != nil {
		e.singboxActive = false
		e.hasSingboxVersion = true
		e.singboxVersion = ""
	}
}

func (s *liveTelemetryStore) setTraffic(serverID uint, snapshot *protocol.TrafficSnapshot, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.getOrCreateLocked(serverID)
	e.hasTraffic = true
	if snapshot == nil || snapshot.Unavailable {
		e.trafficAvailable = false
		e.trafficUploadRate = 0
		e.trafficDownloadRate = 0
		e.trafficTCPConnections = 0
		e.trafficUDPConnections = 0
		return
	}
	e.trafficAvailable = true
	e.trafficUploadRate = snapshot.UploadRate
	e.trafficDownloadRate = snapshot.DownloadRate
	e.trafficTCPConnections = snapshot.TCPConnections
	e.trafficUDPConnections = snapshot.UDPConnections
	sampled := trafficSampleTime(snapshot.SampledAt, now)
	e.trafficUpdatedAt = &sampled
	e.trafficRemoteUpload = snapshot.UploadTotal
	e.trafficRemoteDownload = snapshot.DownloadTotal
}

func (s *liveTelemetryStore) markOffline(serverID uint, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.getOrCreateLocked(serverID)
	e.lastSeen = now
	e.hasTraffic = true
	e.trafficAvailable = false
	e.trafficUploadRate = 0
	e.trafficDownloadRate = 0
	e.trafficTCPConnections = 0
	e.trafficUDPConnections = 0
}

func (s *liveTelemetryStore) delete(serverID uint) {
	s.mu.Lock()
	delete(s.entries, serverID)
	s.mu.Unlock()
}

// overlay merges live in-memory telemetry onto a database-loaded Server row.
func (s *liveTelemetryStore) overlay(srv *model.Server) {
	if s == nil || srv == nil {
		return
	}
	s.mu.RLock()
	e := s.entries[srv.ID]
	if e == nil {
		s.mu.RUnlock()
		return
	}
	snap := *e
	s.mu.RUnlock()

	if !snap.lastSeen.IsZero() && (srv.LastSeen == nil || snap.lastSeen.After(*srv.LastSeen)) {
		t := snap.lastSeen
		srv.LastSeen = &t
	}
	if snap.hasHost {
		srv.Load1 = snap.load1
		srv.MemUsed = snap.memUsed
		srv.MemTotal = snap.memTotal
		srv.Uptime = snap.uptime
		srv.SingboxActive = snap.singboxActive
	}
	if snap.hasTraffic {
		srv.TrafficAvailable = snap.trafficAvailable
		srv.TrafficUploadRate = snap.trafficUploadRate
		srv.TrafficDownloadRate = snap.trafficDownloadRate
		srv.TrafficTCPConnections = snap.trafficTCPConnections
		srv.TrafficUDPConnections = snap.trafficUDPConnections
		if snap.trafficUpdatedAt != nil {
			t := *snap.trafficUpdatedAt
			srv.TrafficUpdatedAt = &t
		}
	}
}
