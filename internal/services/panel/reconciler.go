package panel

import (
	"context"
	"log"
	"time"

	"gorm.io/gorm"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
)

// Reconciler watches derived user access state. Expiry is not persisted into
// Enabled: extending an expired account should make it active again without an
// administrator also having to flip a second switch. When the derived state
// changes, managed multi-user nodes are regenerated so the user's independent
// credential is added or removed.
type Reconciler struct {
	db             *gorm.DB
	readDB         *gorm.DB
	state          *panelState
	interval       time.Duration
	active         map[uint]bool
	onAccessChange func([]uint)
	lastPrune      time.Time
}

// NewReconciler builds a Reconciler.
func NewReconciler(db *gorm.DB, onAccessChange func([]uint)) *Reconciler {
	return &Reconciler{db: db, interval: 30 * time.Second, active: map[uint]bool{}, onAccessChange: onAccessChange}
}

func (r *Reconciler) rdb() *gorm.DB {
	if r.readDB != nil {
		return r.readDB
	}
	return r.db
}

// Run ticks until ctx is cancelled.
func (r *Reconciler) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	r.tick()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.tick()
		}
	}
}

func (r *Reconciler) tick() {
	now := time.Now()
	rdb := r.rdb()
	// Durable resets survive exhausted short retries and panel restarts. A
	// successful Agent acknowledgement settles the captured revision.
	var pending []uint
	if err := rdb.Model(&model.Server{}).
		Where("proxy_sync_revision > proxy_sync_applied_revision").Pluck("id", &pending).Error; err != nil {
		log.Printf("reconciler: load pending credential synchronization: %v", err)
	} else if len(pending) > 0 && r.onAccessChange != nil {
		r.onAccessChange(pending)
	}
	if now.Sub(r.lastPrune) >= 10*time.Minute {
		r.lastPrune = now
		if err := pruneTrafficRecords(r.db, now); err != nil {
			log.Printf("reconciler: prune traffic records: %v", err)
		}
		if err := pruneSubscriptionFetches(r.db, now); err != nil {
			log.Printf("reconciler: prune subscription fetches: %v", err)
		}
	}
	var users []model.User
	if err := rdb.Find(&users).Error; err != nil {
		return
	}

	var quotaUsers []model.User
	for i := range users {
		u := &users[i]
		if u.Enabled && !u.Expired(now) && u.TrafficQuotaBytes > 0 {
			quotaUsers = append(quotaUsers, *u)
		}
	}
	var quotaByUser map[uint]quotaUsage
	var quotaErr error
	if len(quotaUsers) > 0 {
		quotaByUser, quotaErr = r.state.batchCycleUsage(rdb, quotaUsers, now)
		if quotaErr != nil {
			log.Printf("reconciler: batch read quota usage: %v", quotaErr)
		}
	}

	seen := make(map[uint]bool, len(users))
	for i := range users {
		u := &users[i]
		active := u.Enabled && !u.Expired(now)
		previous, known := r.active[u.ID]
		if active && u.TrafficQuotaBytes > 0 {
			if quotaErr != nil {
				// Never flip access on a failed read; keep the last known state.
				if known {
					active = previous
				}
			} else if usage, ok := quotaByUser[u.ID]; ok && usage.total() >= u.TrafficQuotaBytes {
				active = false
			}
		}
		if known && previous != active && r.onAccessChange != nil {
			r.onAccessChange(u.ServerIDs)
			log.Printf("reconciler: user %d (%s) proxy access changed to active=%t", u.ID, u.Email, active)
		}
		r.active[u.ID] = active
		seen[u.ID] = true
	}
	for id := range r.active {
		if !seen[id] {
			delete(r.active, id)
		}
	}
}

// ResetServersOffline clears stale online flags at panel startup (agents will
// re-register and flip themselves back online).
func ResetServersOffline(db *gorm.DB) {
	db.Model(&model.Server{}).Where("online = ?", true).Update("online", false)
}
