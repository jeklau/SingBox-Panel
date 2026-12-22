package panel

import (
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/hann0w0/singbox-panel/internal/domain/protocol"
)

// liveEvent is one real-time sample delivered to SSE subscribers.
type liveEvent struct {
	Kind string      `json:"kind"` // "traffic" | "host" | "progress" | "log"
	TS   int64       `json:"ts"`   // unix ms
	Data interface{} `json:"data"`
}

// trafficSub is one SSE subscriber for a specific server.
type trafficSub struct {
	ch chan liveEvent
}

// liveHub maintains in-memory rolling windows of recent traffic samples per
// server and broadcasts new events to SSE subscribers. It is decoupled from the
// WebSocket Hub so SSE delivery never blocks agent command processing.
//
// Delivery invariants: unsubscribe removes the subscriber from lh.subs and only
// then closes its channel, while every publish sends while holding lh.mu. Sends
// are therefore serialized against removal+close, so a publisher can never send
// on a closed channel (which would panic) — a subscriber that is too slow to
// drain its buffer simply drops the sample.
type liveHub struct {
	mu   sync.Mutex
	subs map[uint][]*trafficSub // serverID -> subscribers

	// recentTraffic keeps the last 120 samples (≈6 min at 3s interval) per server
	// so a newly connected SSE client gets immediate history instead of an empty chart.
	recentTraffic map[uint][]liveEvent

	// latestHost caches the most recent live host metrics snapshot per server so
	// newly opened overview tabs immediately receive fresh CPU/swap/disk/NIC rates.
	latestHost map[uint]liveEvent

	// onSubscriberChange, if set, is called outside mu when a server transitions
	// between 0 and >=1 active SSE subscribers.
	onSubscriberChange func(serverID uint, active bool)
}

func newLiveHub() *liveHub {
	return &liveHub{
		subs:          make(map[uint][]*trafficSub),
		recentTraffic: make(map[uint][]liveEvent),
		latestHost:    make(map[uint]liveEvent),
	}
}

func (lh *liveHub) hasSubscribers(serverID uint) bool {
	lh.mu.Lock()
	n := len(lh.subs[serverID])
	lh.mu.Unlock()
	return n > 0
}

// subscribe registers an SSE subscriber for a server and returns the subscription
// plus a backlog of recent samples.
func (lh *liveHub) subscribe(serverID uint) (*trafficSub, []liveEvent) {
	sub := &trafficSub{ch: make(chan liveEvent, 64)}
	lh.mu.Lock()
	wasEmpty := len(lh.subs[serverID]) == 0
	lh.subs[serverID] = append(lh.subs[serverID], sub)
	recent := lh.recentTraffic[serverID]
	hostEvt, hasHost := lh.latestHost[serverID]
	extra := 0
	if hasHost {
		extra = 1
	}
	backlog := make([]liveEvent, 0, len(recent)+extra)
	if hasHost {
		backlog = append(backlog, hostEvt)
	}
	backlog = append(backlog, recent...)
	hook := lh.onSubscriberChange
	lh.mu.Unlock()
	if wasEmpty && hook != nil {
		hook(serverID, true)
	}
	return sub, backlog
}

func (lh *liveHub) unsubscribe(serverID uint, sub *trafficSub) {
	lh.mu.Lock()
	subs := lh.subs[serverID]
	for i, s := range subs {
		if s == sub {
			lh.subs[serverID] = append(subs[:i], subs[i+1:]...)
			break
		}
	}
	nowEmpty := false
	if len(lh.subs[serverID]) == 0 {
		delete(lh.subs, serverID)
		nowEmpty = true
	}
	hook := lh.onSubscriberChange
	lh.mu.Unlock()
	close(sub.ch)
	if nowEmpty && hook != nil {
		hook(serverID, false)
	}
}

// publishHost stores the latest host metrics snapshot and broadcasts it to SSE subscribers.
func (lh *liveHub) publishHost(serverID uint, snapshot *protocol.HostMetricsSnapshot) {
	if snapshot == nil {
		return
	}
	evt := liveEvent{
		Kind: "host",
		TS:   time.Now().UnixMilli(),
		Data: snapshot,
	}
	lh.mu.Lock()
	lh.latestHost[serverID] = evt
	for _, sub := range lh.subs[serverID] {
		select {
		case sub.ch <- evt:
		default:
		}
	}
	lh.mu.Unlock()
}

// publishTraffic stores a traffic sample in the rolling window and broadcasts
// it to all subscribers for that server.
func (lh *liveHub) publishTraffic(serverID uint, snapshot *protocol.TrafficSnapshot) {
	// A null sample marks the source unavailable. Keep it in the backlog so
	// reconnecting viewers cannot mistake the last good rate for a live one.
	evt := liveEvent{
		Kind: "traffic",
		TS:   time.Now().UnixMilli(),
		Data: snapshot,
	}
	lh.mu.Lock()
	rt := lh.recentTraffic[serverID]
	rt = append(rt, evt)
	if len(rt) > 120 {
		rt = rt[len(rt)-120:]
	}
	lh.recentTraffic[serverID] = rt
	for _, sub := range lh.subs[serverID] {
		select {
		case sub.ch <- evt:
		default: // drop if subscriber is slow
		}
	}
	lh.mu.Unlock()
}

// publishProgress forwards a progress event to subscribers (and logs it).
func (lh *liveHub) publishProgress(serverID uint, evt protocol.ProgressEvt) {
	le := liveEvent{
		Kind: "progress",
		TS:   time.Now().UnixMilli(),
		Data: evt,
	}
	log.Printf("agent[%d] progress[%s]: %s", serverID, evt.ID, evt.Line)
	lh.mu.Lock()
	for _, sub := range lh.subs[serverID] {
		select {
		case sub.ch <- le:
		default:
		}
	}
	lh.mu.Unlock()
}

// publishLog forwards a log line to subscribers.
func (lh *liveHub) publishLog(serverID uint, evt protocol.LogEvt) {
	le := liveEvent{
		Kind: "log",
		TS:   time.Now().UnixMilli(),
		Data: evt,
	}
	lh.mu.Lock()
	for _, sub := range lh.subs[serverID] {
		select {
		case sub.ch <- le:
		default:
		}
	}
	lh.mu.Unlock()
}

func (lh *liveHub) clearServer(serverID uint) {
	lh.mu.Lock()
	delete(lh.recentTraffic, serverID)
	delete(lh.latestHost, serverID)
	lh.mu.Unlock()
}

// SSE formats a liveEvent as an SSE data frame.
func (e liveEvent) SSE() string {
	// Encode age at delivery time, not publication time, so backlog and queued
	// events can be expired without comparing the browser and server clocks.
	data, _ := json.Marshal(struct {
		liveEvent
		AgeMS int64 `json:"age_ms"`
	}{liveEvent: e, AgeMS: max(int64(0), time.Now().UnixMilli()-e.TS)})
	return "data: " + string(data) + "\n\n"
}
