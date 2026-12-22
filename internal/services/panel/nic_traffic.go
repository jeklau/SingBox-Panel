package panel

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/protocol"
)

const (
	nicBillingBoth = "both"
	nicBillingTx   = "tx"
	nicBillingRx   = "rx"
	nicBillingMax  = "max"
)

func validNICBillingMode(mode string) bool {
	switch mode {
	case nicBillingBoth, nicBillingTx, nicBillingRx, nicBillingMax:
		return true
	default:
		return false
	}
}

func normalizeNICBillingMode(mode string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if validNICBillingMode(mode) {
		return mode
	}
	return nicBillingBoth
}

func validNICInterfaceName(name string) bool {
	if name == "" {
		return true
	}
	if len(name) > 64 {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == ':' {
			continue
		}
		return false
	}
	return true
}

func computeNICBilledBytes(mode string, rx, tx uint64) uint64 {
	switch normalizeNICBillingMode(mode) {
	case nicBillingTx:
		return tx
	case nicBillingRx:
		return rx
	case nicBillingMax:
		if tx > rx {
			return tx
		}
		return rx
	default:
		return rx + tx
	}
}

// recordNICReport persists one acknowledged host NIC traffic batch idempotently.
// Duplicate deliveries for an already-committed (session, sequence) invoke onAck
// without double-counting.
func recordNICReport(db *gorm.DB, serverID uint, report *protocol.NICTrafficReport, onAck func()) error {
	if db == nil || report == nil || report.Session == "" || report.Sequence == 0 || report.Interface == "" {
		return nil
	}
	if !validNICInterfaceName(report.Interface) {
		return nil
	}

	err := db.Transaction(func(tx *gorm.DB) error {
		var cursor model.ServerNICReportCursor
		err := tx.Where("server_id = ?", serverID).First(&cursor).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && cursor.Session == report.Session && report.Sequence <= cursor.LastSequence {
			// Already applied.
			return nil
		}

		// Fold minute buckets into UTC hourly deltas.
		type hourDelta struct {
			rx uint64
			tx uint64
		}
		byHour := make(map[time.Time]hourDelta)
		for _, b := range report.Buckets {
			if b.Time <= 0 || (b.RxBytes == 0 && b.TxBytes == 0) {
				continue
			}
			hour := time.Unix(b.Time, 0).UTC().Truncate(time.Hour)
			d := byHour[hour]
			d.rx += b.RxBytes
			d.tx += b.TxBytes
			byHour[hour] = d
		}

		for hour, d := range byHour {
			row := model.ServerNICHourly{
				ServerID:   serverID,
				Interface:  report.Interface,
				BucketHour: hour,
				RxBytes:    d.rx,
				TxBytes:    d.tx,
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{
					{Name: "server_id"},
					{Name: "interface"},
					{Name: "bucket_hour"},
				},
				DoUpdates: clause.Assignments(map[string]any{
					"rx_bytes": gorm.Expr("rx_bytes + ?", d.rx),
					"tx_bytes": gorm.Expr("tx_bytes + ?", d.tx),
				}),
			}).Create(&row).Error; err != nil {
				return err
			}
		}

		nextCursor := model.ServerNICReportCursor{
			ServerID:     serverID,
			Session:      report.Session,
			LastSequence: report.Sequence,
			UpdatedAt:    time.Now().UTC(),
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "server_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"session", "last_sequence", "updated_at"}),
		}).Create(&nextCursor).Error
	})
	if err != nil {
		return err
	}
	if onAck != nil {
		onAck()
	}
	return nil
}

// applyServerNICCycle populates the server's current monthly host NIC usage,
// applying manual calibration offsets only when they belong to the active cycle.
func applyServerNICCycle(db *gorm.DB, srv *model.Server, now time.Time) {
	if db == nil || srv == nil {
		return
	}
	cycleStart, nextReset := trafficCycleBounds(now, srv.TrafficResetDay)
	srv.NICBillingMode = normalizeNICBillingMode(srv.NICBillingMode)
	srv.NICCycleStart = &cycleStart
	srv.NICCycleNextReset = &nextReset

	iface := strings.TrimSpace(srv.NICInterface)
	if iface == "" {
		iface = strings.TrimSpace(srv.NICActiveInterface)
	}
	if iface == "" {
		iface = strings.TrimSpace(srv.DefaultInterface)
	}

	var totals struct {
		Rx uint64
		Tx uint64
	}
	q := db.Model(&model.ServerNICHourly{}).
		Select("COALESCE(SUM(rx_bytes), 0) AS rx, COALESCE(SUM(tx_bytes), 0) AS tx").
		Where("server_id = ? AND bucket_hour >= ? AND bucket_hour < ?", srv.ID, cycleStart, nextReset)
	if iface != "" {
		q = q.Where("interface = ?", iface)
	}
	_ = q.Scan(&totals).Error

	rx := totals.Rx
	tx := totals.Tx
	if srv.NICOffsetCycleStart != nil && srv.NICOffsetCycleStart.UTC().Equal(cycleStart) {
		rx += srv.NICOffsetRx
		tx += srv.NICOffsetTx
	}
	srv.NICCycleRx = rx
	srv.NICCycleTx = tx
	srv.NICCycleUsed = computeNICBilledBytes(srv.NICBillingMode, rx, tx)
}

type serverNetworkConfigReq struct {
	NICInterface    *string `json:"nic_interface"`
	NICTrafficQuota *uint64 `json:"nic_traffic_quota"`
	TrafficResetDay *int    `json:"traffic_reset_day"`
	NICBillingMode  *string `json:"nic_billing_mode"`
	NICOffsetRx     *uint64 `json:"nic_offset_rx"`
	NICOffsetTx     *uint64 `json:"nic_offset_tx"`
	ResetOffset     bool    `json:"reset_offset"`
}

func (a *App) updateServerNetworkConfig(c *gin.Context) {
	id, ok := uintParam(c, "id")
	if !ok {
		return
	}
	unlockOperation := a.lockServerOperation(id)
	defer unlockOperation()

	var srv model.Server
	if err := a.db.First(&srv, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "server not found"})
		return
	}

	var req serverNetworkConfigReq
	if !bindJSON(c, &req) {
		return
	}

	updates := map[string]any{}
	resetDay := srv.TrafficResetDay
	if req.TrafficResetDay != nil {
		if !validTrafficResetDay(*req.TrafficResetDay) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "流量重置日必须是 1–31 日"})
			return
		}
		resetDay = *req.TrafficResetDay
		updates["traffic_reset_day"] = resetDay
	}

	nicChanged := false
	if req.NICInterface != nil {
		iface := strings.TrimSpace(*req.NICInterface)
		if !validNICInterfaceName(iface) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "网卡名称格式无效"})
			return
		}
		if iface != srv.NICInterface {
			nicChanged = true
		}
		updates["nic_interface"] = iface
	}

	if req.NICTrafficQuota != nil {
		updates["nic_traffic_quota"] = *req.NICTrafficQuota
	}

	if req.NICBillingMode != nil {
		mode := strings.ToLower(strings.TrimSpace(*req.NICBillingMode))
		if !validNICBillingMode(mode) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "统计方式仅支持 both / tx / rx / max"})
			return
		}
		updates["nic_billing_mode"] = mode
	}

	cycleStart, _ := trafficCycleBounds(time.Now().UTC(), resetDay)
	if req.ResetOffset {
		updates["nic_offset_cycle_start"] = nil
		updates["nic_offset_rx"] = uint64(0)
		updates["nic_offset_tx"] = uint64(0)
	} else if req.NICOffsetRx != nil || req.NICOffsetTx != nil {
		offsetRx := srv.NICOffsetRx
		offsetTx := srv.NICOffsetTx
		if srv.NICOffsetCycleStart == nil || !srv.NICOffsetCycleStart.UTC().Equal(cycleStart) {
			offsetRx, offsetTx = 0, 0
		}
		if req.NICOffsetRx != nil {
			offsetRx = *req.NICOffsetRx
		}
		if req.NICOffsetTx != nil {
			offsetTx = *req.NICOffsetTx
		}
		updates["nic_offset_cycle_start"] = &cycleStart
		updates["nic_offset_rx"] = offsetRx
		updates["nic_offset_tx"] = offsetTx
	}

	if len(updates) > 0 {
		if err := withoutCacheInvalidation(a.db).Model(&model.Server{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}

	if nicChanged {
		go a.pushMonitorConfig(id)
	}

	if err := a.db.Preload("Inbounds").First(&srv, id).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	a.hub.applyServerTelemetry(&srv)
	srv.Online = a.hub.IsOnline(srv.ID)
	applyServerNICCycle(a.rdb(), &srv, time.Now().UTC())
	c.JSON(http.StatusOK, gin.H{"server": srv})
}
