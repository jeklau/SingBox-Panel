package panel

import (
	"context"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
)

const (
	// subscriptionFetchRetention bounds the per-fetch history table.
	subscriptionFetchRetention = 30 * 24 * time.Hour
	subFetchFlushInterval      = 2 * time.Second
	subFetchBatchThreshold     = 128
	subFetchMaxBuffered        = 16384
)

type subFetchWriter struct {
	db      *gorm.DB
	mu      sync.Mutex
	flushMu sync.Mutex
	pending []model.SubscriptionFetch
	signal  chan struct{}
	running atomic.Bool
}

func newSubFetchWriter(db *gorm.DB) *subFetchWriter {
	return &subFetchWriter{
		db:     db,
		signal: make(chan struct{}, 1),
	}
}

func (w *subFetchWriter) run(ctx context.Context) {
	w.running.Store(true)
	defer w.running.Store(false)
	ticker := time.NewTicker(subFetchFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.signal:
			w.flush()
		case <-ticker.C:
			w.flush()
		}
	}
}

func (w *subFetchWriter) record(fetch model.SubscriptionFetch) {
	if !w.running.Load() {
		if err := persistSubscriptionFetchBatch(w.db, []model.SubscriptionFetch{fetch}); err != nil {
			log.Printf("usage: record subscription fetch for user %d: %v", fetch.UserID, err)
		}
		return
	}
	w.mu.Lock()
	if len(w.pending) >= subFetchMaxBuffered {
		w.mu.Unlock()
		return
	}
	w.pending = append(w.pending, fetch)
	shouldSignal := len(w.pending) >= subFetchBatchThreshold
	w.mu.Unlock()
	if shouldSignal {
		select {
		case w.signal <- struct{}{}:
		default:
		}
	}
}

func (w *subFetchWriter) flush() {
	if w == nil {
		return
	}
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	w.mu.Lock()
	if len(w.pending) == 0 {
		w.mu.Unlock()
		return
	}
	batch := w.pending
	w.pending = nil
	w.mu.Unlock()
	if err := persistSubscriptionFetchBatch(w.db, batch); err != nil {
		log.Printf("usage: flush %d subscription fetches: %v", len(batch), err)
	}
}

func persistSubscriptionFetchBatch(db *gorm.DB, batch []model.SubscriptionFetch) error {
	if len(batch) == 0 || db == nil {
		return nil
	}
	type userRollup struct {
		latest model.SubscriptionFetch
		count  int64
	}
	rollups := make(map[uint]*userRollup, len(batch))
	userIDs := make([]uint, 0, len(batch))
	for _, f := range batch {
		r := rollups[f.UserID]
		if r == nil {
			r = &userRollup{latest: f}
			rollups[f.UserID] = r
			userIDs = append(userIDs, f.UserID)
		} else if !f.CreatedAt.Before(r.latest.CreatedAt) {
			r.latest = f
		}
		r.count++
	}
	sort.Slice(userIDs, func(i, j int) bool { return userIDs[i] < userIDs[j] })
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.CreateInBatches(&batch, 200).Error; err != nil {
			return err
		}
		for _, uid := range userIDs {
			r := rollups[uid]
			if err := withoutCacheInvalidation(tx).Model(&model.User{}).Where("id = ?", uid).UpdateColumns(map[string]any{
				"last_sub_at":     r.latest.CreatedAt,
				"last_sub_ip":     r.latest.IP,
				"last_sub_client": r.latest.Client,
				"last_sub_ua":     r.latest.UserAgent,
				"sub_fetch_count": gorm.Expr("sub_fetch_count + ?", r.count),
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// subscriptionClientPatterns maps User-Agent fragments to display names.
// Order matters: more specific names come before generic ones.
var subscriptionClientPatterns = []struct{ needle, name string }{
	{"shadowrocket", "Shadowrocket"},
	{"quantumult", "Quantumult X"},
	{"loon", "Loon"},
	{"stash", "Stash"},
	{"surge", "Surge"},
	{"clash-verge", "Clash Verge"},
	{"clashx", "ClashX"},
	{"flclash", "FlClash"},
	{"mihomo", "mihomo"},
	{"clash.meta", "Clash Meta"},
	{"clash-meta", "Clash Meta"},
	{"clashmeta", "Clash Meta"},
	{"clash", "Clash"},
	{"hiddify", "Hiddify"},
	{"sfa", "sing-box"},
	{"sfi", "sing-box"},
	{"sfm", "sing-box"},
	{"sing-box", "sing-box"},
	{"singbox", "sing-box"},
	{"v2rayng", "v2rayNG"},
	{"v2rayn", "v2rayN"},
	{"nekobox", "NekoBox"},
	{"karing", "Karing"},
	{"streisand", "Streisand"},
	{"mozilla", "浏览器"},
	{"curl", "curl"},
	{"wget", "wget"},
}

// subscriptionClient names the client from its User-Agent.
func subscriptionClient(userAgent string) string {
	ua := strings.ToLower(userAgent)
	if strings.TrimSpace(ua) == "" {
		return "未知"
	}
	for _, pattern := range subscriptionClientPatterns {
		if strings.Contains(ua, pattern.needle) {
			return pattern.name
		}
	}
	return "其他"
}

func truncateRunes(value string, max int) string {
	if utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	return string(runes[:max])
}

// recordSubscriptionFetch stores one subscription download. Failures are
// logged only: usage tracking must never break subscription delivery.
func (a *App) recordSubscriptionFetch(c *gin.Context, user *model.User, format string, status int) {
	now := time.Now()
	ip := clientIP(c)
	ua := truncateRunes(strings.TrimSpace(c.GetHeader("User-Agent")), 255)
	client := subscriptionClient(ua)
	fetch := model.SubscriptionFetch{
		UserID: user.ID, IP: truncateRunes(ip, 64), Client: client,
		Format: truncateRunes(format, 16), UserAgent: ua, Status: status, CreatedAt: now,
	}
	if a.subFetches != nil {
		a.subFetches.record(fetch)
		return
	}
	if err := persistSubscriptionFetchBatch(a.db, []model.SubscriptionFetch{fetch}); err != nil {
		log.Printf("usage: record subscription fetch for user %d: %v", user.ID, err)
	}
}

// recordLogin stores the latest successful panel login.
func (a *App) recordLogin(c *gin.Context, user *model.User) {
	now := time.Now()
	if err := a.db.Model(&model.User{}).Where("id = ?", user.ID).UpdateColumns(map[string]any{
		"last_login_at": now,
		"last_login_ip": truncateRunes(clientIP(c), 64),
	}).Error; err != nil {
		log.Printf("usage: record login for user %d: %v", user.ID, err)
		return
	}
	user.LastLoginAt = &now
	user.LastLoginIP = truncateRunes(clientIP(c), 64)
}

func pruneSubscriptionFetches(db *gorm.DB, now time.Time) error {
	return db.Where("created_at < ?", now.Add(-subscriptionFetchRetention)).Delete(&model.SubscriptionFetch{}).Error
}

type subscriptionActivity struct {
	Fetches int64 `json:"fetches"`
	IPs     int64 `json:"ips"`
}

type subscriptionActivityRow struct {
	UserID  uint  `gorm:"column:user_id"`
	Fetches int64 `gorm:"column:fetches"`
	IPs     int64 `gorm:"column:ips"`
}

// subscriptionActivitySince counts fetches and distinct source addresses per
// user. Many distinct addresses in a short window suggests a shared link.
func subscriptionActivitySince(db *gorm.DB, since time.Time) (map[uint]subscriptionActivity, error) {
	var rows []subscriptionActivityRow
	if err := db.Model(&model.SubscriptionFetch{}).
		Select("user_id, COUNT(*) AS fetches, COUNT(DISTINCT ip) AS ips").
		Where("created_at >= ?", since).
		Group("user_id").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint]subscriptionActivity, len(rows))
	for _, row := range rows {
		out[row.UserID] = subscriptionActivity{Fetches: row.Fetches, IPs: row.IPs}
	}
	return out, nil
}
