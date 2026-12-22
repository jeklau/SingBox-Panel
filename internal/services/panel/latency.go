package panel

import (
	"context"
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/protocol"
)

const (
	latencySampleRetention = 48 * time.Hour
	latencyHourlyRetention = 35 * 24 * time.Hour
	latencyDefaultInterval = 60
	latencyMinInterval     = 15
	latencyMaxInterval     = 3600
	maxLatencyTargets      = 24
)

func validLatencyType(t string) bool {
	return t == "tcping" || t == "icmp"
}

// recordLatencySamples persists incoming probe samples and rolls them into hourly aggregates.
func recordLatencySamples(db *gorm.DB, serverID uint, samples []protocol.LatencySampleItem) error {
	if db == nil || len(samples) == 0 {
		return nil
	}

	// Verify referenced targets still exist so stale in-flight reports are ignored.
	targetIDSet := make(map[uint]struct{}, len(samples))
	targetIDs := make([]uint, 0, len(samples))
	for _, s := range samples {
		if s.TargetID == 0 {
			continue
		}
		if _, exists := targetIDSet[s.TargetID]; !exists {
			targetIDSet[s.TargetID] = struct{}{}
			targetIDs = append(targetIDs, s.TargetID)
		}
	}
	if len(targetIDs) == 0 {
		return nil
	}
	var existingIDs []uint
	if err := db.Model(&model.LatencyTarget{}).Where("id IN ?", targetIDs).Pluck("id", &existingIDs).Error; err != nil {
		return err
	}
	validTargets := make(map[uint]bool, len(existingIDs))
	for _, id := range existingIDs {
		validTargets[id] = true
	}

	now := time.Now().UTC()
	rows := make([]model.LatencySample, 0, len(samples))
	type hourKey struct {
		targetID uint
		hour     time.Time
	}
	type hourAgg struct {
		total   int
		success int
		sumMS   float64
		minMS   float64
		maxMS   float64
	}
	aggs := make(map[hourKey]*hourAgg)

	for _, s := range samples {
		if !validTargets[s.TargetID] {
			continue
		}
		ts := now
		if s.SampledAt > 0 {
			cand := time.Unix(s.SampledAt, 0).UTC()
			if cand.After(now.Add(-24*time.Hour)) && cand.Before(now.Add(5*time.Minute)) {
				ts = cand
			}
		}
		ms := s.LatencyMS
		if !s.OK || math.IsNaN(ms) || math.IsInf(ms, 0) || ms < 0 {
			ms = 0
		}
		rows = append(rows, model.LatencySample{
			ServerID:  serverID,
			TargetID:  s.TargetID,
			SampledAt: ts,
			LatencyMS: ms,
			OK:        s.OK,
		})

		k := hourKey{targetID: s.TargetID, hour: ts.Truncate(time.Hour)}
		agg := aggs[k]
		if agg == nil {
			agg = &hourAgg{}
			aggs[k] = agg
		}
		agg.total++
		if s.OK {
			agg.success++
			agg.sumMS += ms
			if agg.success == 1 || ms < agg.minMS {
				agg.minMS = ms
			}
			if agg.success == 1 || ms > agg.maxMS {
				agg.maxMS = ms
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&rows).Error; err != nil {
			return err
		}
		for k, agg := range aggs {
			var existing model.LatencyHourly
			err := tx.Where("server_id = ? AND target_id = ? AND bucket_hour = ?", serverID, k.targetID, k.hour).
				First(&existing).Error
			if err != nil && err != gorm.ErrRecordNotFound {
				return err
			}
			if err == gorm.ErrRecordNotFound {
				rec := model.LatencyHourly{
					ServerID:     serverID,
					TargetID:     k.targetID,
					BucketHour:   k.hour,
					TotalCount:   agg.total,
					SuccessCount: agg.success,
					LatencySumMS: agg.sumMS,
					MinMS:        agg.minMS,
					MaxMS:        agg.maxMS,
				}
				if err := tx.Create(&rec).Error; err != nil {
					return err
				}
			} else {
				newMin := existing.MinMS
				newMax := existing.MaxMS
				if agg.success > 0 {
					if existing.SuccessCount == 0 || agg.minMS < newMin {
						newMin = agg.minMS
					}
					if existing.SuccessCount == 0 || agg.maxMS > newMax {
						newMax = agg.maxMS
					}
				}
				if err := tx.Model(&model.LatencyHourly{}).
					Where("server_id = ? AND target_id = ? AND bucket_hour = ?", serverID, k.targetID, k.hour).
					Updates(map[string]any{
						"total_count":    existing.TotalCount + agg.total,
						"success_count":  existing.SuccessCount + agg.success,
						"latency_sum_ms": existing.LatencySumMS + agg.sumMS,
						"min_ms":         newMin,
						"max_ms":         newMax,
					}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func pruneLatencyHistory(db *gorm.DB, now time.Time) {
	if db == nil {
		return
	}
	sampleCutoff := now.UTC().Add(-latencySampleRetention)
	hourlyCutoff := now.UTC().Add(-latencyHourlyRetention)
	if err := db.Where("sampled_at < ?", sampleCutoff).Delete(&model.LatencySample{}).Error; err != nil {
		log.Printf("latency: prune samples: %v", err)
	}
	if err := db.Where("bucket_hour < ?", hourlyCutoff).Delete(&model.LatencyHourly{}).Error; err != nil {
		log.Printf("latency: prune hourlies: %v", err)
	}
}

func (a *App) runLatencyPruner(ctx context.Context) {
	pruneLatencyHistory(a.db, time.Now().UTC())
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pruneLatencyHistory(a.db, time.Now().UTC())
		}
	}
}

// buildMonitorConfig constructs the effective NIC + latency target spec list for one server.
func buildMonitorConfig(db *gorm.DB, serverID uint) (protocol.MonitorConfigCmd, error) {
	var srv model.Server
	if err := db.Select("id", "nic_interface").First(&srv, serverID).Error; err != nil {
		return protocol.MonitorConfigCmd{}, err
	}
	var targets []model.LatencyTarget
	if err := db.Where("enabled = ?", true).Order("sort_order ASC, id ASC").Find(&targets).Error; err != nil {
		return protocol.MonitorConfigCmd{}, err
	}
	var overrides []model.ServerLatencyTargetOverride
	if err := db.Where("server_id = ? AND enabled = ?", serverID, false).Find(&overrides).Error; err != nil {
		return protocol.MonitorConfigCmd{}, err
	}
	disabled := make(map[uint]bool, len(overrides))
	for _, ov := range overrides {
		disabled[ov.TargetID] = true
	}

	specs := make([]protocol.LatencyTargetSpec, 0, len(targets))
	for _, t := range targets {
		if disabled[t.ID] {
			continue
		}
		interval := t.IntervalSeconds
		if interval < latencyMinInterval {
			interval = latencyDefaultInterval
		}
		specs = append(specs, protocol.LatencyTargetSpec{
			ID:              t.ID,
			Name:            t.Name,
			Type:            t.Type,
			Host:            t.Host,
			Port:            t.Port,
			IntervalSeconds: interval,
		})
	}
	return protocol.MonitorConfigCmd{
		NICInterface:   srv.NICInterface,
		LatencyTargets: specs,
	}, nil
}

func (a *App) pushMonitorConfig(serverID uint) {
	if a == nil || a.hub == nil {
		return
	}
	cfg, err := buildMonitorConfig(a.rdb(), serverID)
	if err != nil {
		return
	}
	a.hub.sendMonitorConfig(serverID, cfg)
}

func (a *App) pushMonitorConfigToAll() {
	if a == nil || a.hub == nil {
		return
	}
	for _, id := range a.hub.OnlineServerIDs() {
		a.pushMonitorConfig(id)
	}
}

// ---------- Admin API: Global Latency Targets ----------

type latencyTargetReq struct {
	Name            string `json:"name"`
	Type            string `json:"type"`
	Host            string `json:"host"`
	Port            int    `json:"port"`
	IntervalSeconds int    `json:"interval_seconds"`
	Enabled         *bool  `json:"enabled"`
	SortOrder       *int   `json:"sort_order"`
}

func validateLatencyTargetReq(req *latencyTargetReq) (string, bool) {
	req.Name = strings.TrimSpace(req.Name)
	req.Host = strings.TrimSpace(req.Host)
	req.Type = strings.ToLower(strings.TrimSpace(req.Type))
	if req.Type == "" {
		req.Type = "tcping"
	}
	if req.Name == "" || len([]rune(req.Name)) > 48 {
		return "目标名称必填且不超过 48 字", false
	}
	if !validLatencyType(req.Type) {
		return "探测方式仅支持 tcping 或 icmp", false
	}
	if req.Host == "" || len(req.Host) > 255 || strings.ContainsAny(req.Host, " \t\r\n/") {
		return "目标地址格式无效", false
	}
	if req.Type == "tcping" {
		if req.Port < 1 || req.Port > 65535 {
			return "TCPing 端口必须在 1–65535 之间", false
		}
	} else {
		req.Port = 0
	}
	if req.IntervalSeconds == 0 {
		req.IntervalSeconds = latencyDefaultInterval
	}
	if req.IntervalSeconds < latencyMinInterval || req.IntervalSeconds > latencyMaxInterval {
		return "探测间隔必须在 15–3600 秒之间", false
	}
	return "", true
}

func (a *App) listLatencyTargets(c *gin.Context) {
	var targets []model.LatencyTarget
	if err := a.rdb().Order("sort_order ASC, id ASC").Find(&targets).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"targets": targets})
}

func (a *App) createLatencyTarget(c *gin.Context) {
	var count int64
	if err := a.rdb().Model(&model.LatencyTarget{}).Count(&count).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if count >= maxLatencyTargets {
		c.JSON(http.StatusBadRequest, gin.H{"error": "全局延迟监测目标最多添加 24 个"})
		return
	}

	var req latencyTargetReq
	if !bindJSON(c, &req) {
		return
	}
	if msg, ok := validateLatencyTargetReq(&req); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	sortOrder := int(count)
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	}
	target := &model.LatencyTarget{
		Name:            req.Name,
		Type:            req.Type,
		Host:            req.Host,
		Port:            req.Port,
		IntervalSeconds: req.IntervalSeconds,
		Enabled:         enabled,
		SortOrder:       sortOrder,
	}
	if err := withoutCacheInvalidation(a.db).Create(target).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	go a.pushMonitorConfigToAll()
	c.JSON(http.StatusOK, gin.H{"target": target})
}

func (a *App) updateLatencyTarget(c *gin.Context) {
	targetID, ok := uintParam(c, "targetID")
	if !ok {
		return
	}
	var existing model.LatencyTarget
	if err := a.db.First(&existing, targetID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "latency target not found"})
		return
	}
	var req latencyTargetReq
	if !bindJSON(c, &req) {
		return
	}
	if msg, ok := validateLatencyTargetReq(&req); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	enabled := existing.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	sortOrder := existing.SortOrder
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	}
	updates := map[string]any{
		"name":             req.Name,
		"type":             req.Type,
		"host":             req.Host,
		"port":             req.Port,
		"interval_seconds": req.IntervalSeconds,
		"enabled":          enabled,
		"sort_order":       sortOrder,
	}
	if err := withoutCacheInvalidation(a.db).Model(&model.LatencyTarget{}).Where("id = ?", targetID).Updates(updates).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	_ = a.db.First(&existing, targetID).Error
	go a.pushMonitorConfigToAll()
	c.JSON(http.StatusOK, gin.H{"target": existing})
}

func (a *App) deleteLatencyTarget(c *gin.Context) {
	targetID, ok := uintParam(c, "targetID")
	if !ok {
		return
	}
	err := withoutCacheInvalidation(a.db).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("target_id = ?", targetID).Delete(&model.ServerLatencyTargetOverride{}).Error; err != nil {
			return err
		}
		if err := tx.Where("target_id = ?", targetID).Delete(&model.LatencySample{}).Error; err != nil {
			return err
		}
		if err := tx.Where("target_id = ?", targetID).Delete(&model.LatencyHourly{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.LatencyTarget{}, targetID).Error
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	go a.pushMonitorConfigToAll()
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ---------- Admin API: Per-Server Latency Overrides & Time-Series Query ----------

type serverLatencyTargetsReq struct {
	DisabledTargetIDs []uint `json:"disabled_target_ids"`
}

func (a *App) updateServerLatencyTargets(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	var srv model.Server
	if err := a.db.Select("id").First(&srv, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "server not found"})
		return
	}
	var req serverLatencyTargetsReq
	if !bindJSON(c, &req) {
		return
	}

	seen := make(map[uint]struct{}, len(req.DisabledTargetIDs))
	rows := make([]model.ServerLatencyTargetOverride, 0, len(req.DisabledTargetIDs))
	for _, tid := range req.DisabledTargetIDs {
		if tid == 0 {
			continue
		}
		if _, dup := seen[tid]; dup {
			continue
		}
		seen[tid] = struct{}{}
		rows = append(rows, model.ServerLatencyTargetOverride{
			ServerID: id,
			TargetID: tid,
			Enabled:  false,
		})
	}

	err := withoutCacheInvalidation(a.db).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("server_id = ?", id).Delete(&model.ServerLatencyTargetOverride{}).Error; err != nil {
			return err
		}
		if len(rows) > 0 {
			return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error
		}
		return nil
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	go a.pushMonitorConfig(id)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

type latencyPointDTO struct {
	Time     time.Time `json:"time"`
	AvgMS    *float64  `json:"avg_ms"`
	LossRate float64   `json:"loss_rate"`
	Total    int       `json:"total"`
	Success  int       `json:"success"`
}

type latencyTargetSeriesDTO struct {
	ID              uint              `json:"id"`
	Name            string            `json:"name"`
	Type            string            `json:"type"`
	Host            string            `json:"host"`
	Port            int               `json:"port"`
	IntervalSeconds int               `json:"interval_seconds"`
	Enabled         bool              `json:"enabled"`
	ServerEnabled   bool              `json:"server_enabled"`
	LatestMS        *float64          `json:"latest_ms"`
	AvgMS           *float64          `json:"avg_ms"`
	LossRate        float64           `json:"loss_rate"`
	Points          []latencyPointDTO `json:"points"`
}

type latencyRangeCfg struct {
	duration time.Duration
	step     time.Duration
	hourly   bool
}

var latencyRanges = map[string]latencyRangeCfg{
	"1d":  {duration: 24 * time.Hour, step: 10 * time.Minute, hourly: false},
	"7d":  {duration: 7 * 24 * time.Hour, step: time.Hour, hourly: true},
	"30d": {duration: 30 * 24 * time.Hour, step: 4 * time.Hour, hourly: true},
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func (a *App) serverLatency(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	rangeKey := strings.ToLower(strings.TrimSpace(c.DefaultQuery("range", "1d")))
	cfg, ok := latencyRanges[rangeKey]
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "range 仅支持 1d / 7d / 30d"})
		return
	}

	rdb := a.rdb()
	var srv model.Server
	if err := rdb.Select("id").First(&srv, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "server not found"})
		return
	}

	var targets []model.LatencyTarget
	if err := rdb.Where("enabled = ?", true).Order("sort_order ASC, id ASC").Find(&targets).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var overrides []model.ServerLatencyTargetOverride
	if err := rdb.Where("server_id = ? AND enabled = ?", id, false).Find(&overrides).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	disabled := make(map[uint]bool, len(overrides))
	for _, ov := range overrides {
		disabled[ov.TargetID] = true
	}

	now := time.Now().UTC()
	end := now.Truncate(cfg.step).Add(cfg.step)
	start := end.Add(-cfg.duration)

	type bucketAcc struct {
		total   int
		success int
		sumMS   float64
	}
	perTargetBuckets := make(map[uint]map[int64]*bucketAcc, len(targets))
	latestByTarget := make(map[uint]struct {
		ts time.Time
		ms float64
	})

	if len(targets) > 0 {
		if !cfg.hourly {
			var samples []model.LatencySample
			if err := rdb.Where("server_id = ? AND sampled_at >= ? AND sampled_at < ?", id, start, end).
				Order("sampled_at ASC").Find(&samples).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			for _, s := range samples {
				b := s.SampledAt.UTC().Truncate(cfg.step).Unix()
				m := perTargetBuckets[s.TargetID]
				if m == nil {
					m = make(map[int64]*bucketAcc)
					perTargetBuckets[s.TargetID] = m
				}
				acc := m[b]
				if acc == nil {
					acc = &bucketAcc{}
					m[b] = acc
				}
				acc.total++
				if s.OK {
					acc.success++
					acc.sumMS += s.LatencyMS
					prev, hasPrev := latestByTarget[s.TargetID]
					if !hasPrev || s.SampledAt.After(prev.ts) {
						latestByTarget[s.TargetID] = struct {
							ts time.Time
							ms float64
						}{ts: s.SampledAt, ms: s.LatencyMS}
					}
				}
			}
		} else {
			var hourlies []model.LatencyHourly
			if err := rdb.Where("server_id = ? AND bucket_hour >= ? AND bucket_hour < ?", id, start, end).
				Order("bucket_hour ASC").Find(&hourlies).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			for _, h := range hourlies {
				b := h.BucketHour.UTC().Truncate(cfg.step).Unix()
				m := perTargetBuckets[h.TargetID]
				if m == nil {
					m = make(map[int64]*bucketAcc)
					perTargetBuckets[h.TargetID] = m
				}
				acc := m[b]
				if acc == nil {
					acc = &bucketAcc{}
					m[b] = acc
				}
				acc.total += h.TotalCount
				acc.success += h.SuccessCount
				acc.sumMS += h.LatencySumMS
				if h.SuccessCount > 0 {
					prev, hasPrev := latestByTarget[h.TargetID]
					if !hasPrev || h.BucketHour.After(prev.ts) {
						latestByTarget[h.TargetID] = struct {
							ts time.Time
							ms float64
						}{ts: h.BucketHour, ms: h.LatencySumMS / float64(h.SuccessCount)}
					}
				}
			}
		}
	}

	resultTargets := make([]latencyTargetSeriesDTO, 0, len(targets))
	for _, t := range targets {
		serverEnabled := !disabled[t.ID]
		m := perTargetBuckets[t.ID]

		keys := make([]int64, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

		points := make([]latencyPointDTO, 0, len(keys))
		var totalAll, successAll int
		var sumAll float64
		for _, k := range keys {
			acc := m[k]
			totalAll += acc.total
			successAll += acc.success
			sumAll += acc.sumMS
			var avgPtr *float64
			if acc.success > 0 {
				v := round1(acc.sumMS / float64(acc.success))
				avgPtr = &v
			}
			loss := 0.0
			if acc.total > 0 {
				loss = round1(100.0 * float64(acc.total-acc.success) / float64(acc.total))
			}
			points = append(points, latencyPointDTO{
				Time:     time.Unix(k, 0).UTC(),
				AvgMS:    avgPtr,
				LossRate: loss,
				Total:    acc.total,
				Success:  acc.success,
			})
		}

		var avgAllPtr *float64
		if successAll > 0 {
			v := round1(sumAll / float64(successAll))
			avgAllPtr = &v
		}
		var latestPtr *float64
		if l, ok := latestByTarget[t.ID]; ok {
			v := round1(l.ms)
			latestPtr = &v
		}
		lossAll := 0.0
		if totalAll > 0 {
			lossAll = round1(100.0 * float64(totalAll-successAll) / float64(totalAll))
		}

		resultTargets = append(resultTargets, latencyTargetSeriesDTO{
			ID:              t.ID,
			Name:            t.Name,
			Type:            t.Type,
			Host:            t.Host,
			Port:            t.Port,
			IntervalSeconds: t.IntervalSeconds,
			Enabled:         t.Enabled,
			ServerEnabled:   serverEnabled,
			LatestMS:        latestPtr,
			AvgMS:           avgAllPtr,
			LossRate:        lossAll,
			Points:          points,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"range":        rangeKey,
		"step_seconds": int(cfg.step.Seconds()),
		"start":        start,
		"end":          end,
		"targets":      resultTargets,
	})
}
