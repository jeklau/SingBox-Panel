package panel

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/protocol"
	"github.com/hann0w0/singbox-panel/internal/domain/singbox"
)

type v2TrafficPending struct {
	serverID   uint
	snapshot   *protocol.TrafficSnapshot
	receivedAt time.Time
	onAck      func()
}

type serverTrafficInboundMap struct {
	inboundIDs map[string]uint
	multiUser  map[string]uint
}

func buildServerTrafficInboundMap(inbounds []model.Inbound) serverTrafficInboundMap {
	res := serverTrafficInboundMap{
		inboundIDs: make(map[string]uint, len(inbounds)),
		multiUser:  make(map[string]uint, len(inbounds)),
	}
	for _, ib := range inbounds {
		res.inboundIDs[ib.Tag] = ib.ID
		var settings singbox.InboundSettings
		if len(ib.Settings) > 0 && json.Unmarshal(ib.Settings, &settings) != nil {
			continue
		}
		if settings.UseMultiUser(string(ib.Type)) {
			res.multiUser[ib.Tag] = ib.ID
		}
	}
	return res
}

func loadTrafficInboundsBatch(tx *gorm.DB, serverIDs []uint) (map[uint]serverTrafficInboundMap, error) {
	if len(serverIDs) == 0 {
		return map[uint]serverTrafficInboundMap{}, nil
	}
	var inbounds []model.Inbound
	if err := tx.Select("id", "server_id", "tag", "type", "settings").Where("server_id IN ?", serverIDs).Find(&inbounds).Error; err != nil {
		return nil, err
	}
	var bindings []model.InboundTrafficIdentity
	if err := tx.Where("server_id IN ?", serverIDs).Find(&bindings).Error; err != nil {
		return nil, err
	}
	byServerID := make(map[uint]map[uint]model.Inbound, len(serverIDs))
	byServerTag := make(map[uint]map[string]uint, len(serverIDs))
	for _, ib := range inbounds {
		if byServerID[ib.ServerID] == nil {
			byServerID[ib.ServerID] = make(map[uint]model.Inbound)
			byServerTag[ib.ServerID] = make(map[string]uint)
		}
		byServerID[ib.ServerID][ib.ID] = ib
		byServerTag[ib.ServerID][ib.Tag] = ib.ID
	}
	// A persisted owner always wins over a current tag, including a tombstone.
	for _, b := range bindings {
		if byServerTag[b.ServerID] == nil {
			byServerTag[b.ServerID] = make(map[string]uint)
		}
		byServerTag[b.ServerID][b.Tag] = b.InboundID
	}
	out := make(map[uint]serverTrafficInboundMap, len(serverIDs))
	for _, sid := range serverIDs {
		tags := byServerTag[sid]
		idMap := byServerID[sid]
		if len(tags) == 0 || len(idMap) == 0 {
			continue
		}
		// Cache UseMultiUser per inbound ID so historical tag aliases avoid duplicate JSON parsing.
		isMulti := make(map[uint]bool, len(idMap))
		for id, ib := range idMap {
			var settings singbox.InboundSettings
			if len(ib.Settings) > 0 && json.Unmarshal(ib.Settings, &settings) != nil {
				continue
			}
			isMulti[id] = settings.UseMultiUser(string(ib.Type))
		}
		entry := serverTrafficInboundMap{
			inboundIDs: make(map[string]uint, len(tags)),
			multiUser:  make(map[string]uint, len(tags)),
		}
		for tag, id := range tags {
			if _, ok := idMap[id]; !ok {
				continue
			}
			entry.inboundIDs[tag] = id
			if isMulti[id] {
				entry.multiUser[tag] = id
			}
		}
		out[sid] = entry
	}
	return out, nil
}

func appendMultiUserDeltas(out []userTrafficDelta, serverID uint, multiUser map[string]uint, users []protocol.UserTrafficSnapshot, bucket time.Time) []userTrafficDelta {
	for _, user := range users {
		inboundID := multiUser[user.Inbound]
		if inboundID == 0 || user.User == "" || user.User == lockoutProxyUserName {
			continue
		}
		if user.Upload == 0 && user.Download == 0 {
			continue
		}
		out = append(out, userTrafficDelta{
			ServerID: serverID, InboundID: inboundID, Name: user.User, Bucket: bucket,
			Upload: user.Upload, Download: user.Download,
		})
	}
	return out
}

func validateTrafficReport(report *protocol.TrafficReport, now time.Time) error {
	if report == nil {
		return nil
	}
	if _, err := uuid.Parse(report.Session); err != nil || len(report.Session) != 36 || report.Sequence == 0 {
		return fmt.Errorf("invalid traffic report identity")
	}
	if len(report.Buckets) == 0 || len(report.Buckets) > 128 {
		return fmt.Errorf("invalid traffic batch size")
	}
	for _, bucket := range report.Buckets {
		// Old samples are expected after an outage. Never clamp them to receive
		// time: doing so would move pre-reset usage into the new billing cycle.
		if bucket.Time <= 0 || bucket.Time%60 != 0 || bucket.Time > now.Add(maxAgentClockSkew).Unix() {
			return fmt.Errorf("invalid traffic bucket timestamp")
		}
	}
	return nil
}

// recordTimestampedTraffic persists history and its receipt in the same
// transaction. Unlike legacy cumulative telemetry, version 2 heartbeats
// cannot contribute bytes, and duplicate batches cannot be charged twice.
func recordTimestampedTraffic(db *gorm.DB, serverID uint, snapshot *protocol.TrafficSnapshot, now time.Time) error {
	_, err := recordTimestampedTrafficWithUsers(db, serverID, snapshot, now)
	return err
}

func recordTimestampedTrafficWithUsers(db *gorm.DB, serverID uint, snapshot *protocol.TrafficSnapshot, now time.Time) (map[userBucketKey]userBucketValue, error) {
	if err := validateTrafficReport(snapshot.Report, now); err != nil {
		return nil, err
	}
	var resolvedOut map[userBucketKey]userBucketValue
	err := db.Transaction(func(tx *gorm.DB) error {
		var server model.Server
		if err := tx.Select("id", "config_mode").First(&server, serverID).Error; err != nil {
			return err
		}
		report := snapshot.Report
		if report == nil {
			return nil
		}
		cursor := model.TrafficReportCursor{ServerID: serverID, Session: report.Session}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&cursor).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&cursor, "server_id = ? AND session = ?", serverID, report.Session).Error; err != nil {
			return err
		}
		if report.Sequence <= cursor.Sequence {
			return nil
		}
		// Restoring an older panel database can rewind this cursor while the
		// Agent keeps running with newer, already acknowledged sequence numbers.
		// Missing historical batches cannot be recovered from that Agent, but
		// they must not prevent its subsequent usage from being accepted.
		inbounds, err := loadTrafficInbounds(tx, serverID)
		if err != nil {
			return err
		}
		ibMap := buildServerTrafficInboundMap(inbounds)
		var deltas []trafficBucketDelta
		var users []userTrafficDelta
		var upload, download uint64
		for _, bucket := range report.Buckets {
			at := time.Unix(bucket.Time, 0).UTC()
			upload += bucket.Upload
			download += bucket.Download
			deltas = append(deltas, trafficBucketDelta{
				Key: trafficBucketKey{ServerID: serverID, Bucket: at},
				Value: trafficBucketValue{Upload: bucket.Upload, Download: bucket.Download,
					UploadRate: bucket.UploadRate, DownloadRate: bucket.DownloadRate,
					TCPConnections: bucket.TCPConnections, UDPConnections: bucket.UDPConnections},
			})
			for _, port := range bucket.Ports {
				if id := ibMap.inboundIDs[port.Inbound]; id != 0 {
					deltas = append(deltas, trafficBucketDelta{
						Key: trafficBucketKey{ServerID: serverID, InboundID: id, Bucket: at},
						Value: trafficBucketValue{Upload: port.Upload, Download: port.Download,
							UploadRate: port.UploadRate, DownloadRate: port.DownloadRate},
					})
				}
			}
			if server.ConfigMode != model.ConfigModeRaw && len(bucket.Users) > 0 {
				users = appendMultiUserDeltas(users, serverID, ibMap.multiUser, bucket.Users, at.Truncate(time.Hour))
			}
		}
		resolver := &trafficWriter{db: tx}
		resolved, err := resolver.resolveUserDeltas(users, now)
		if err != nil {
			return err
		}
		if err := writeTrafficBucketsInTx(tx, deltas); err != nil {
			return err
		}
		userTx := tx
		if skip, ok := db.Get(skipCacheInvalidationKey); ok {
			if b, _ := skip.(bool); b {
				userTx = withoutCacheInvalidation(tx)
			}
		}
		if err := writeUserTrafficBucketsInTx(userTx, resolved); err != nil {
			return err
		}
		if upload > 0 || download > 0 {
			if err := withoutCacheInvalidation(tx).Model(&model.Server{}).Where("id = ?", serverID).Updates(map[string]any{
				"traffic_upload":   gorm.Expr("traffic_upload + ?", upload),
				"traffic_download": gorm.Expr("traffic_download + ?", download),
			}).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&cursor).Update("sequence", report.Sequence).Error; err != nil {
			return err
		}
		resolvedOut = resolved
		return nil
	})
	return resolvedOut, err
}

// commitTimestampedBatch persists a micro-batch of v2 traffic reports across
// multiple agents in a single database transaction. Every receipt check,
// bucket upsert, lifetime counter increment, and cursor update commits
// atomically; callers only send TrafficAck after this returns nil.
func commitTimestampedBatch(db *gorm.DB, items []v2TrafficPending) ([]v2TrafficPending, map[userBucketKey]userBucketValue, error) {
	if len(items) == 0 {
		return nil, nil, nil
	}
	type cursorKey struct {
		serverID uint
		session  string
	}

	serverIDSet := make(map[uint]bool, len(items))
	serverIDs := make([]uint, 0, len(items))
	cursorSeedSet := make(map[cursorKey]bool, len(items))
	cursorSeeds := make([]model.TrafficReportCursor, 0, len(items))
	for _, item := range items {
		if item.snapshot == nil || item.snapshot.Report == nil {
			continue
		}
		if !serverIDSet[item.serverID] {
			serverIDSet[item.serverID] = true
			serverIDs = append(serverIDs, item.serverID)
		}
		ck := cursorKey{serverID: item.serverID, session: item.snapshot.Report.Session}
		if !cursorSeedSet[ck] {
			cursorSeedSet[ck] = true
			cursorSeeds = append(cursorSeeds, model.TrafficReportCursor{ServerID: ck.serverID, Session: ck.session})
		}
	}
	if len(serverIDs) == 0 {
		return items, nil, nil
	}
	sort.Slice(serverIDs, func(i, j int) bool { return serverIDs[i] < serverIDs[j] })
	sort.Slice(cursorSeeds, func(i, j int) bool {
		if cursorSeeds[i].ServerID != cursorSeeds[j].ServerID {
			return cursorSeeds[i].ServerID < cursorSeeds[j].ServerID
		}
		return cursorSeeds[i].Session < cursorSeeds[j].Session
	})

	var committed []v2TrafficPending
	var resolvedUsers map[userBucketKey]userBucketValue

	err := db.Transaction(func(tx *gorm.DB) error {
		var servers []model.Server
		if err := tx.Select("id", "config_mode").Where("id IN ?", serverIDs).Find(&servers).Error; err != nil {
			return err
		}
		serverModes := make(map[uint]string, len(servers))
		for _, srv := range servers {
			serverModes[srv.ID] = srv.ConfigMode
		}
		if len(serverModes) == 0 {
			return nil
		}

		// Filter cursor seeds to still-existing servers before inserting.
		liveCursorSeeds := cursorSeeds[:0]
		liveServerIDs := make([]uint, 0, len(serverModes))
		for _, sid := range serverIDs {
			if _, ok := serverModes[sid]; ok {
				liveServerIDs = append(liveServerIDs, sid)
			}
		}
		for _, seed := range cursorSeeds {
			if _, ok := serverModes[seed.ServerID]; ok {
				liveCursorSeeds = append(liveCursorSeeds, seed)
			}
		}
		if len(liveCursorSeeds) > 0 {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&liveCursorSeeds, 200).Error; err != nil {
				return err
			}
		}

		var existingCursors []model.TrafficReportCursor
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("server_id IN ?", liveServerIDs).
			Order("server_id, session").
			Find(&existingCursors).Error; err != nil {
			return err
		}
		cursors := make(map[cursorKey]*model.TrafficReportCursor, len(existingCursors))
		for i := range existingCursors {
			c := &existingCursors[i]
			cursors[cursorKey{serverID: c.ServerID, session: c.Session}] = c
		}

		inboundsByServer, err := loadTrafficInboundsBatch(tx, liveServerIDs)
		if err != nil {
			return err
		}

		var deltas []trafficBucketDelta
		var userDeltas []userTrafficDelta
		serverUpload := make(map[uint]uint64, len(liveServerIDs))
		serverDownload := make(map[uint]uint64, len(liveServerIDs))
		dirtyCursors := make(map[cursorKey]uint64)
		batchCommitted := make([]v2TrafficPending, 0, len(items))

		for _, item := range items {
			if item.snapshot == nil || item.snapshot.Report == nil {
				batchCommitted = append(batchCommitted, item)
				continue
			}
			configMode, ok := serverModes[item.serverID]
			if !ok {
				continue // server was deleted concurrently
			}
			report := item.snapshot.Report
			ck := cursorKey{serverID: item.serverID, session: report.Session}
			cur := cursors[ck]
			if cur == nil {
				continue
			}
			batchCommitted = append(batchCommitted, item)
			if report.Sequence <= cur.Sequence {
				continue // idempotent duplicate; still ack after commit
			}
			cur.Sequence = report.Sequence
			dirtyCursors[ck] = report.Sequence

			ibMap := inboundsByServer[item.serverID]
			for _, bucket := range report.Buckets {
				at := time.Unix(bucket.Time, 0).UTC()
				serverUpload[item.serverID] += bucket.Upload
				serverDownload[item.serverID] += bucket.Download
				deltas = append(deltas, trafficBucketDelta{
					Key: trafficBucketKey{ServerID: item.serverID, Bucket: at},
					Value: trafficBucketValue{
						Upload: bucket.Upload, Download: bucket.Download,
						UploadRate: bucket.UploadRate, DownloadRate: bucket.DownloadRate,
						TCPConnections: bucket.TCPConnections, UDPConnections: bucket.UDPConnections,
					},
				})
				for _, port := range bucket.Ports {
					if id := ibMap.inboundIDs[port.Inbound]; id != 0 {
						deltas = append(deltas, trafficBucketDelta{
							Key: trafficBucketKey{ServerID: item.serverID, InboundID: id, Bucket: at},
							Value: trafficBucketValue{
								Upload: port.Upload, Download: port.Download,
								UploadRate: port.UploadRate, DownloadRate: port.DownloadRate,
							},
						})
					}
				}
				if configMode != model.ConfigModeRaw && len(bucket.Users) > 0 {
					userDeltas = appendMultiUserDeltas(userDeltas, item.serverID, ibMap.multiUser, bucket.Users, at.Truncate(time.Hour))
				}
			}
		}

		var resolved map[userBucketKey]userBucketValue
		if len(userDeltas) > 0 {
			resolver := &trafficWriter{db: tx}
			resolved, err = resolver.resolveUserDeltas(userDeltas, time.Now())
			if err != nil {
				return err
			}
		}
		if err := writeTrafficBucketsInTx(tx, deltas); err != nil {
			return err
		}
		userTx := tx
		if skip, ok := db.Get(skipCacheInvalidationKey); ok {
			if b, _ := skip.(bool); b {
				userTx = withoutCacheInvalidation(tx)
			}
		}
		if err := writeUserTrafficBucketsInTx(userTx, resolved); err != nil {
			return err
		}
		for _, sid := range liveServerIDs {
			up, down := serverUpload[sid], serverDownload[sid]
			if up == 0 && down == 0 {
				continue
			}
			if err := withoutCacheInvalidation(tx).Model(&model.Server{}).Where("id = ?", sid).Updates(map[string]any{
				"traffic_upload":   gorm.Expr("traffic_upload + ?", up),
				"traffic_download": gorm.Expr("traffic_download + ?", down),
			}).Error; err != nil {
				return err
			}
		}
		for _, seed := range liveCursorSeeds {
			ck := cursorKey{serverID: seed.ServerID, session: seed.Session}
			seq, dirty := dirtyCursors[ck]
			if !dirty {
				continue
			}
			cur := cursors[ck]
			if err := tx.Model(&model.TrafficReportCursor{}).
				Where("server_id = ? AND session = ?", cur.ServerID, cur.Session).
				Update("sequence", seq).Error; err != nil {
				return err
			}
		}
		committed = batchCommitted
		resolvedUsers = resolved
		return nil
	})
	return committed, resolvedUsers, err
}
