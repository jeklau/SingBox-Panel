package panel

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/singbox"
)

const (
	subCacheMaxBytes    = 32 << 20 // 32 MiB cap
	subCacheMaxEntries  = 4096
	userCacheMaxEntries = 16384
)

const (
	dirtyConfig uint32 = 1 << iota
	dirtyUsers
	dirtyUserOrders
	dirtyQuota
	dirtyIdentities
)

// cacheInvalidatingConnPool wraps the writer *sql.DB so mutations performed
// inside a database transaction defer cache invalidation until AFTER Commit()
// succeeds, preventing concurrent read-pool readers from caching pre-commit
// WAL snapshots under a post-commit generation number.
type cacheInvalidatingConnPool struct {
	inner gorm.ConnPool
	sqlDB *sql.DB
	state atomic.Pointer[panelState]
}

var (
	_ gorm.ConnPool         = (*cacheInvalidatingConnPool)(nil)
	_ gorm.ConnPoolBeginner = (*cacheInvalidatingConnPool)(nil)
	_ gorm.GetDBConnector   = (*cacheInvalidatingConnPool)(nil)
)

func (p *cacheInvalidatingConnPool) GetDBConn() (*sql.DB, error) {
	if p.sqlDB != nil {
		return p.sqlDB, nil
	}
	if getter, ok := p.inner.(gorm.GetDBConnector); ok {
		return getter.GetDBConn()
	}
	return nil, gorm.ErrInvalidDB
}

func (p *cacheInvalidatingConnPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return p.inner.PrepareContext(ctx, query)
}

func (p *cacheInvalidatingConnPool) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	return p.inner.ExecContext(ctx, query, args...)
}

func (p *cacheInvalidatingConnPool) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	return p.inner.QueryContext(ctx, query, args...)
}

func (p *cacheInvalidatingConnPool) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	return p.inner.QueryRowContext(ctx, query, args...)
}

func (p *cacheInvalidatingConnPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	if b, ok := p.inner.(gorm.TxBeginner); ok {
		tx, err := b.BeginTx(ctx, opts)
		if err != nil {
			return nil, err
		}
		return &cacheInvalidatingTx{tx: tx, committer: tx, pool: p}, nil
	}
	if b, ok := p.inner.(gorm.ConnPoolBeginner); ok {
		cp, err := b.BeginTx(ctx, opts)
		if err != nil {
			return nil, err
		}
		cm, _ := cp.(gorm.TxCommitter)
		return &cacheInvalidatingTx{tx: cp, committer: cm, pool: p}, nil
	}
	return nil, gorm.ErrInvalidTransaction
}

type cacheInvalidatingTx struct {
	tx        gorm.ConnPool
	committer gorm.TxCommitter
	pool      *cacheInvalidatingConnPool
	dirty     atomic.Uint32
}

var (
	_ gorm.ConnPool    = (*cacheInvalidatingTx)(nil)
	_ gorm.TxCommitter = (*cacheInvalidatingTx)(nil)
)

func (t *cacheInvalidatingTx) mark(flags uint32) {
	for {
		cur := t.dirty.Load()
		next := cur | flags
		if next == cur || t.dirty.CompareAndSwap(cur, next) {
			return
		}
	}
}

func (t *cacheInvalidatingTx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return t.tx.PrepareContext(ctx, query)
}

func (t *cacheInvalidatingTx) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	return t.tx.ExecContext(ctx, query, args...)
}

func (t *cacheInvalidatingTx) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, query, args...)
}

func (t *cacheInvalidatingTx) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	return t.tx.QueryRowContext(ctx, query, args...)
}

func (t *cacheInvalidatingTx) Commit() error {
	if t.committer == nil {
		return gorm.ErrInvalidTransaction
	}
	err := t.committer.Commit()
	if err == nil {
		if flags := t.dirty.Swap(0); flags != 0 {
			if st := t.pool.state.Load(); st != nil {
				st.applyInvalidation(flags)
			}
		}
	}
	return err
}

func (t *cacheInvalidatingTx) Rollback() error {
	if t.committer == nil {
		return gorm.ErrInvalidTransaction
	}
	t.dirty.Store(0)
	return t.committer.Rollback()
}

type skipCacheInvalidationCtxKey struct{}

// withoutCacheInvalidation returns a reusable GORM session (clone=1) whose
// context suppresses cache invalidation callbacks for high-frequency telemetry
// and counter updates that do not affect routing, auth, or subscriptions.
// Using WithContext avoids GORM's single-use clone=0 pitfall of db.Set and
// propagates cleanly across transactions and multi-statement helpers.
func withoutCacheInvalidation(db *gorm.DB) *gorm.DB {
	if db == nil {
		return nil
	}
	ctx := context.Background()
	if db.Statement != nil && db.Statement.Context != nil {
		ctx = db.Statement.Context
	}
	return db.WithContext(context.WithValue(ctx, skipCacheInvalidationCtxKey{}, true))
}

func hasSkipCacheInvalidation(db *gorm.DB) bool {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return false
	}
	skip, _ := db.Statement.Context.Value(skipCacheInvalidationCtxKey{}).(bool)
	return skip
}

type parsedInbound struct {
	row         model.Inbound
	settings    singbox.InboundSettings
	settingsErr error
	multiUser   bool
}

type parsedCustomNode struct {
	row         model.CustomNode
	parsed      node
	valid       bool
	userSet     map[uint]struct{}
	excludedSet map[uint]struct{}
}

func (n *parsedCustomNode) hasUser(userID uint) bool {
	if n.row.AllUsers {
		_, excluded := n.excludedSet[userID]
		return !excluded
	}
	_, granted := n.userSet[userID]
	return granted
}

// controlPlaneSnapshot is an immutable, pre-parsed in-memory projection of
// panel configuration tables. Read paths consume it lock-free via atomic load.
type controlPlaneSnapshot struct {
	gen                  uint64
	servers              []model.Server
	serverByID           map[uint]*model.Server
	serverAddress        map[uint]string
	inboundsByServer     map[uint][]parsedInbound // all inbounds per server (ordered by id)
	enabledInbounds      map[uint][]parsedInbound // enabled inbounds per server (ordered by id)
	inboundByID          map[uint]*parsedInbound
	customNodes          []parsedCustomNode // non-hidden custom nodes (ordered by sort_order, id)
	customNodeByID       map[uint]*parsedCustomNode
	allUsersCustomCount  int
	customDeltaByUser    map[uint]int // net delta on top of allUsersCustomCount
	enabledTemplates     map[uint]*model.SubscriptionTemplate
	inboundCounts        map[uint]int64
	outboundCounts       map[uint]int64
	ruleCounts           map[uint]int64
	totalInbounds        int64
	totalOutbounds       int64
	totalRules           int64
}

func (s *controlPlaneSnapshot) customNodeCountForUser(userID uint) int {
	n := s.allUsersCustomCount + s.customDeltaByUser[userID]
	if n < 0 {
		return 0
	}
	return n
}

type cachedUserAuth struct {
	ID           uint
	Email        string
	Role         model.Role
	TokenVersion uint
	Enabled      bool
	ExpireAt     *time.Time
}

func (u *cachedUserAuth) active(now time.Time) bool {
	if !u.Enabled {
		return false
	}
	return u.ExpireAt == nil || !now.After(*u.ExpireAt)
}

type quotaCacheEntry struct {
	usage    quotaUsage
	resetDay int
}

type subCacheKey struct {
	userID    uint
	format    string
	preset    string
	configGen uint64
	userGen   uint64
}

type subCacheValue struct {
	contentType string
	raw         []byte
	gzipped     []byte
	etag        string
	size        int
}

type subCacheNode struct {
	key subCacheKey
	val subCacheValue
}

// panelState coordinates immutable configuration snapshots, O(1) auth/user
// caches, an in-memory monthly quota ledger, and a bounded subscription
// response LRU cache. GORM write callbacks guarantee automatic invalidation
// across both HTTP handlers and direct database mutations in tests.
type panelState struct {
	readDB *gorm.DB

	configGen atomic.Uint64
	userGen   atomic.Uint64

	snapMu   sync.Mutex
	snapshot atomic.Pointer[controlPlaneSnapshot]

	authMu          sync.RWMutex
	authByID        map[uint]cachedUserAuth
	userBySubTok    map[string]*model.User
	userByID        map[uint]*model.User
	orderByUser     map[uint][]model.UserNodeOrder
	enabledUsers    []model.User
	enabledUsersGen uint64

	quotaMu        sync.RWMutex
	quotaEntries   map[uint]quotaCacheEntry
	quotaGen       atomic.Uint64
	traffic30d     map[uint]userBucketValue
	traffic30dHour time.Time

	idMu               sync.RWMutex
	verifiedIdentities map[trafficIdentityKey]trafficIdentityOwner
	idGen              atomic.Uint64

	subMu    sync.Mutex
	subLRU   *list.List
	subMap   map[subCacheKey]*list.Element
	subBytes int
}

type trafficIdentityKey struct {
	serverID  uint
	inboundID uint
	name      string
}

type trafficIdentityOwner struct {
	userID  uint
	userKey string
}

func newPanelState(writerDB, readDB *gorm.DB) *panelState {
	rdb := readDB
	if rdb == nil {
		rdb = writerDB
	}
	st := &panelState{
		readDB:             rdb,
		authByID:           make(map[uint]cachedUserAuth),
		userBySubTok:       make(map[string]*model.User),
		userByID:           make(map[uint]*model.User),
		orderByUser:        make(map[uint][]model.UserNodeOrder),
		quotaEntries:       make(map[uint]quotaCacheEntry),
		verifiedIdentities: make(map[trafficIdentityKey]trafficIdentityOwner),
		subLRU:             list.New(),
		subMap:             make(map[subCacheKey]*list.Element),
	}
	st.configGen.Store(1)
	st.userGen.Store(1)
	st.quotaGen.Store(1)
	st.idGen.Store(1)
	st.registerCallbacks(writerDB)
	return st
}

func (st *panelState) registerCallbacks(db *gorm.DB) {
	if db == nil {
		return
	}
	// Wrap the writer ConnPool once so transaction commits defer invalidation
	// until after COMMIT becomes visible to the WAL read pool.
	if existing, ok := db.Config.ConnPool.(*cacheInvalidatingConnPool); ok {
		existing.state.Store(st)
	} else if db.Config != nil && db.Config.ConnPool != nil {
		sqlDB, _ := db.DB()
		wrapped := &cacheInvalidatingConnPool{
			inner: db.Config.ConnPool,
			sqlDB: sqlDB,
		}
		wrapped.state.Store(st)
		db.Config.ConnPool = wrapped
		if db.Statement != nil && db.Statement.ConnPool == wrapped.inner {
			db.Statement.ConnPool = wrapped
		}
	}

	onWrite := func(tx *gorm.DB) {
		if tx == nil || tx.Error != nil || tx.Statement == nil {
			return
		}
		if hasSkipCacheInvalidation(tx) {
			return
		}
		table := tx.Statement.Table
		if table == "" && tx.Statement.Schema != nil {
			table = tx.Statement.Schema.Table
		}
		var flags uint32
		switch table {
		case "users":
			flags = dirtyUsers
		case "user_node_orders":
			flags = dirtyUserOrders
		case "servers", "inbounds", "outbounds", "route_rules", "rule_sets",
			"custom_nodes", "custom_node_subscriptions", "subscription_templates", "settings":
			flags = dirtyConfig
		case "traffic_user_hourly":
			flags = dirtyQuota
		case "user_traffic_identities":
			flags = dirtyIdentities
		default:
			return
		}
		if wtx, ok := tx.Statement.ConnPool.(*cacheInvalidatingTx); ok {
			wtx.mark(flags)
			return
		}
		st.applyInvalidation(flags)
	}
	// Replace any previous callback with the same name so tests recreating App
	// against the same gorm.DB always point to the newest panelState.
	if db.Callback().Create().Get("panel:cache_invalidate_create") != nil {
		_ = db.Callback().Create().Replace("panel:cache_invalidate_create", onWrite)
	} else {
		_ = db.Callback().Create().After("gorm:create").Register("panel:cache_invalidate_create", onWrite)
	}
	if db.Callback().Update().Get("panel:cache_invalidate_update") != nil {
		_ = db.Callback().Update().Replace("panel:cache_invalidate_update", onWrite)
	} else {
		_ = db.Callback().Update().After("gorm:update").Register("panel:cache_invalidate_update", onWrite)
	}
	if db.Callback().Delete().Get("panel:cache_invalidate_delete") != nil {
		_ = db.Callback().Delete().Replace("panel:cache_invalidate_delete", onWrite)
	} else {
		_ = db.Callback().Delete().After("gorm:delete").Register("panel:cache_invalidate_delete", onWrite)
	}
}

func (st *panelState) applyInvalidation(flags uint32) {
	if flags&dirtyConfig != 0 {
		st.invalidateConfig()
	}
	if flags&dirtyUsers != 0 {
		st.invalidateUsers()
	}
	if flags&dirtyUserOrders != 0 {
		st.invalidateUserOrders()
	}
	if flags&dirtyQuota != 0 {
		st.invalidateQuota()
	}
	if flags&dirtyIdentities != 0 {
		st.invalidateIdentities()
	}
}

func (st *panelState) invalidateConfig() {
	if st == nil {
		return
	}
	st.configGen.Add(1)
	st.snapshot.Store(nil)
}

func (st *panelState) invalidateUsers() {
	if st == nil {
		return
	}
	st.userGen.Add(1)
	st.authMu.Lock()
	clear(st.authByID)
	clear(st.userBySubTok)
	clear(st.userByID)
	st.enabledUsers = nil
	st.enabledUsersGen = 0
	st.authMu.Unlock()
}

func (st *panelState) invalidateUserOrders() {
	if st == nil {
		return
	}
	st.userGen.Add(1)
	st.authMu.Lock()
	clear(st.orderByUser)
	st.authMu.Unlock()
}

func (st *panelState) invalidateQuota() {
	if st == nil {
		return
	}
	st.quotaGen.Add(1)
	st.quotaMu.Lock()
	clear(st.quotaEntries)
	st.traffic30d = nil
	st.traffic30dHour = time.Time{}
	st.quotaMu.Unlock()
}

func (st *panelState) invalidateIdentities() {
	if st == nil {
		return
	}
	st.idGen.Add(1)
	st.idMu.Lock()
	clear(st.verifiedIdentities)
	st.idMu.Unlock()
}

// getSnapshot returns the current immutable control-plane snapshot, rebuilding
// it at most once per configGen change.
func (st *panelState) getSnapshot(fallbackDB *gorm.DB) (*controlPlaneSnapshot, error) {
	if st == nil {
		return buildControlPlaneSnapshot(fallbackDB, 0)
	}
	wantGen := st.configGen.Load()
	if cur := st.snapshot.Load(); cur != nil && cur.gen == wantGen {
		return cur, nil
	}
	st.snapMu.Lock()
	defer st.snapMu.Unlock()
	wantGen = st.configGen.Load()
	if cur := st.snapshot.Load(); cur != nil && cur.gen == wantGen {
		return cur, nil
	}
	db := st.readDB
	if db == nil {
		db = fallbackDB
	}
	snap, err := buildControlPlaneSnapshot(db, wantGen)
	if err != nil {
		return nil, err
	}
	// Only publish if no concurrent write bumped configGen while we loaded.
	if st.configGen.Load() == wantGen {
		st.snapshot.Store(snap)
	}
	return snap, nil
}

func buildControlPlaneSnapshot(db *gorm.DB, gen uint64) (*controlPlaneSnapshot, error) {
	var servers []model.Server
	if err := db.Order("id").Find(&servers).Error; err != nil {
		return nil, err
	}
	applyServerOrder(db, servers)

	var inbounds []model.Inbound
	if err := db.Order("id").Find(&inbounds).Error; err != nil {
		return nil, err
	}

	var customs []model.CustomNode
	if err := db.Where("hidden_by_subscription_rule = ?", false).Order("sort_order, id").Find(&customs).Error; err != nil {
		return nil, err
	}

	var templates []model.SubscriptionTemplate
	if err := db.Where("enabled = ?", true).Find(&templates).Error; err != nil {
		return nil, err
	}

	outboundCounts, err := groupedServerCounts(db, &model.Outbound{})
	if err != nil {
		return nil, err
	}
	ruleCounts, err := groupedServerCounts(db, &model.RouteRule{})
	if err != nil {
		return nil, err
	}

	snap := &controlPlaneSnapshot{
		gen:              gen,
		servers:          servers,
		serverByID:       make(map[uint]*model.Server, len(servers)),
		serverAddress:    make(map[uint]string, len(servers)),
		inboundsByServer: make(map[uint][]parsedInbound, len(servers)),
		enabledInbounds:  make(map[uint][]parsedInbound, len(servers)),
		inboundByID:      make(map[uint]*parsedInbound, len(inbounds)),
		customNodes:      make([]parsedCustomNode, len(customs)),
		customNodeByID:   make(map[uint]*parsedCustomNode, len(customs)),
		customDeltaByUser: make(map[uint]int),
		enabledTemplates: make(map[uint]*model.SubscriptionTemplate, len(templates)),
		inboundCounts:    make(map[uint]int64, len(servers)),
		outboundCounts:   outboundCounts,
		ruleCounts:       ruleCounts,
		totalInbounds:    int64(len(inbounds)),
	}
	for _, n := range outboundCounts {
		snap.totalOutbounds += n
	}
	for _, n := range ruleCounts {
		snap.totalRules += n
	}
	for i := range snap.servers {
		srv := &snap.servers[i]
		snap.serverByID[srv.ID] = srv
		host := srv.Address
		if host == "" {
			host = srv.PublicIP
		}
		if normalized, err := normalizeNodeAddress(host); err == nil {
			snap.serverAddress[srv.ID] = normalized
		}
	}

	for i := range inbounds {
		ib := inbounds[i]
		var st singbox.InboundSettings
		var parseErr error
		if len(ib.Settings) > 0 {
			parseErr = json.Unmarshal(ib.Settings, &st)
		}
		pi := parsedInbound{
			row:         ib,
			settings:    st,
			settingsErr: parseErr,
			multiUser:   parseErr == nil && st.UseMultiUser(string(ib.Type)),
		}
		snap.inboundsByServer[ib.ServerID] = append(snap.inboundsByServer[ib.ServerID], pi)
		snap.inboundCounts[ib.ServerID]++
		if ib.Enabled {
			snap.enabledInbounds[ib.ServerID] = append(snap.enabledInbounds[ib.ServerID], pi)
		}
	}
	for sid := range snap.inboundsByServer {
		list := snap.inboundsByServer[sid]
		for i := range list {
			snap.inboundByID[list[i].row.ID] = &list[i]
		}
	}

	parserApp := &App{}
	for i := range customs {
		c := customs[i]
		pn := parsedCustomNode{row: c}
		if parsed, ok := parserApp.customNodeToNode(&c); ok {
			parsed.orderType = userNodeTypeCustom
			parsed.orderID = c.ID
			pn.parsed = parsed
			pn.valid = true
		}
		if c.AllUsers {
			snap.allUsersCustomCount++
			if len(c.ExcludedUserIDs) > 0 {
				pn.excludedSet = make(map[uint]struct{}, len(c.ExcludedUserIDs))
				for _, uid := range c.ExcludedUserIDs {
					if _, dup := pn.excludedSet[uid]; !dup {
						pn.excludedSet[uid] = struct{}{}
						snap.customDeltaByUser[uid]--
					}
				}
			}
		} else if len(c.UserIDs) > 0 {
			pn.userSet = make(map[uint]struct{}, len(c.UserIDs))
			for _, uid := range c.UserIDs {
				if _, dup := pn.userSet[uid]; !dup {
					pn.userSet[uid] = struct{}{}
					snap.customDeltaByUser[uid]++
				}
			}
		}
		snap.customNodes[i] = pn
		snap.customNodeByID[c.ID] = &snap.customNodes[i]
	}

	for i := range templates {
		t := templates[i]
		snap.enabledTemplates[t.ID] = &t
	}
	return snap, nil
}

// ---------- User & Auth Cache ----------

func (st *panelState) getAuthUser(db *gorm.DB, uid uint) (cachedUserAuth, bool, error) {
	var genBefore uint64
	if st != nil {
		st.authMu.RLock()
		u, ok := st.authByID[uid]
		st.authMu.RUnlock()
		if ok {
			return u, true, nil
		}
		genBefore = st.userGen.Load()
	}
	var row model.User
	if err := db.Select("id", "email", "role", "token_version", "enabled", "expire_at").First(&row, uid).Error; err != nil {
		return cachedUserAuth{}, false, err
	}
	entry := cachedUserAuth{
		ID:           row.ID,
		Email:        row.Email,
		Role:         row.Role,
		TokenVersion: row.TokenVersion,
		Enabled:      row.Enabled,
		ExpireAt:     row.ExpireAt,
	}
	if st != nil && st.userGen.Load() == genBefore {
		st.authMu.Lock()
		if st.userGen.Load() == genBefore {
			if len(st.authByID) >= userCacheMaxEntries {
				clear(st.authByID)
			}
			st.authByID[uid] = entry
		}
		st.authMu.Unlock()
	}
	return entry, true, nil
}

func (st *panelState) getUserBySubToken(db *gorm.DB, token string) (*model.User, error) {
	var genBefore uint64
	if st != nil {
		st.authMu.RLock()
		u := st.userBySubTok[token]
		st.authMu.RUnlock()
		if u != nil {
			cp := *u
			return &cp, nil
		}
		genBefore = st.userGen.Load()
	}
	var user model.User
	if err := db.Where("sub_token = ?", token).First(&user).Error; err != nil {
		return nil, err
	}
	if st != nil && st.userGen.Load() == genBefore {
		st.authMu.Lock()
		if st.userGen.Load() == genBefore {
			if len(st.userBySubTok) >= userCacheMaxEntries {
				clear(st.userBySubTok)
			}
			stored := user
			st.userBySubTok[token] = &stored
		}
		st.authMu.Unlock()
	}
	return &user, nil
}

func (st *panelState) getUserNodeOrders(db *gorm.DB, userID uint) ([]model.UserNodeOrder, error) {
	var genBefore uint64
	if st != nil {
		st.authMu.RLock()
		rows, ok := st.orderByUser[userID]
		st.authMu.RUnlock()
		if ok {
			return rows, nil
		}
		genBefore = st.userGen.Load()
	}
	var rows []model.UserNodeOrder
	if err := db.Where("user_id = ?", userID).Order("sort_order, id").Find(&rows).Error; err != nil {
		return nil, err
	}
	if st != nil && st.userGen.Load() == genBefore {
		st.authMu.Lock()
		if st.userGen.Load() == genBefore {
			if len(st.orderByUser) >= userCacheMaxEntries {
				clear(st.orderByUser)
			}
			st.orderByUser[userID] = rows
		}
		st.authMu.Unlock()
	}
	return rows, nil
}

// ---------- Monthly Quota Ledger ----------

func (st *panelState) userCycleUsage(db *gorm.DB, u *model.User, now time.Time) (quotaUsage, error) {
	start, next := trafficCycleBounds(now, u.TrafficResetDay)
	if st != nil {
		st.quotaMu.RLock()
		entry, ok := st.quotaEntries[u.ID]
		st.quotaMu.RUnlock()
		if ok && entry.resetDay == u.TrafficResetDay &&
			entry.usage.Start.Equal(start) && entry.usage.NextReset.Equal(next) {
			return entry.usage, nil
		}
	}
	genBefore := uint64(0)
	if st != nil {
		genBefore = st.quotaGen.Load()
	}
	usage, err := userCycleUsage(db, u, now)
	if err != nil {
		return usage, err
	}
	if st != nil && st.quotaGen.Load() == genBefore {
		st.quotaMu.Lock()
		if st.quotaGen.Load() == genBefore {
			st.quotaEntries[u.ID] = quotaCacheEntry{usage: usage, resetDay: u.TrafficResetDay}
		}
		st.quotaMu.Unlock()
	}
	return usage, nil
}

// batchCycleUsage loads current-cycle usage for every quota user in users,
// hitting the database at most ONCE for all cache-missing users combined.
func (st *panelState) batchCycleUsage(db *gorm.DB, users []model.User, now time.Time) (map[uint]quotaUsage, error) {
	out := make(map[uint]quotaUsage)
	var missing []*model.User
	var earliestStart time.Time

	for i := range users {
		u := &users[i]
		if u.TrafficQuotaBytes == 0 {
			continue
		}
		start, next := trafficCycleBounds(now, u.TrafficResetDay)
		if st != nil {
			st.quotaMu.RLock()
			entry, ok := st.quotaEntries[u.ID]
			st.quotaMu.RUnlock()
			if ok && entry.resetDay == u.TrafficResetDay &&
				entry.usage.Start.Equal(start) && entry.usage.NextReset.Equal(next) {
				out[u.ID] = entry.usage
				continue
			}
		}
		missing = append(missing, u)
		if earliestStart.IsZero() || start.Before(earliestStart) {
			earliestStart = start
		}
	}
	if len(missing) == 0 {
		return out, nil
	}

	genBefore := uint64(0)
	if st != nil {
		genBefore = st.quotaGen.Load()
	}
	missingIDs := make([]uint, len(missing))
	boundsByUser := make(map[uint]quotaUsage, len(missing))
	for i, u := range missing {
		missingIDs[i] = u.ID
		start, next := trafficCycleBounds(now, u.TrafficResetDay)
		boundsByUser[u.ID] = quotaUsage{Start: start, NextReset: next}
	}

	// Single query across all missing quota users grouped by (user_id, bucket).
	var rows []struct {
		UserID   uint      `gorm:"column:user_id"`
		Bucket   time.Time `gorm:"column:bucket"`
		Upload   uint64    `gorm:"column:upload"`
		Download uint64    `gorm:"column:download"`
	}
	if err := db.Model(&model.TrafficUserHourly{}).
		Select("user_id, bucket, SUM(upload) AS upload, SUM(download) AS download").
		Where("user_id IN ? AND bucket >= ?", missingIDs, earliestStart.UTC().Truncate(time.Hour)).
		Group("user_id, bucket").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		b := boundsByUser[row.UserID]
		bucketUTC := row.Bucket.UTC()
		if !bucketUTC.Before(b.Start.UTC().Truncate(time.Hour)) && bucketUTC.Before(b.NextReset.UTC()) {
			b.Upload += row.Upload
			b.Download += row.Download
			boundsByUser[row.UserID] = b
		}
	}
	for _, u := range missing {
		usage := boundsByUser[u.ID]
		out[u.ID] = usage
	}
	if st != nil && st.quotaGen.Load() == genBefore {
		st.quotaMu.Lock()
		if st.quotaGen.Load() == genBefore {
			for _, u := range missing {
				st.quotaEntries[u.ID] = quotaCacheEntry{usage: boundsByUser[u.ID], resetDay: u.TrafficResetDay}
			}
		}
		st.quotaMu.Unlock()
	}
	return out, nil
}

// addCommittedUserTraffic incrementally folds newly committed per-user hourly
// deltas into cached QuotaLedger and 30d-total entries without re-querying DB.
func (st *panelState) addCommittedUserTraffic(values map[userBucketKey]userBucketValue) {
	if st == nil || len(values) == 0 {
		return
	}
	st.quotaMu.Lock()
	defer st.quotaMu.Unlock()
	cutoff30d := st.traffic30dHour.Add(-30 * 24 * time.Hour)
	for key, val := range values {
		bucketUTC := key.Bucket.UTC()
		if entry, ok := st.quotaEntries[key.UserID]; ok {
			if !bucketUTC.Before(entry.usage.Start.UTC().Truncate(time.Hour)) && bucketUTC.Before(entry.usage.NextReset.UTC()) {
				entry.usage.Upload += val.Upload
				entry.usage.Download += val.Download
				st.quotaEntries[key.UserID] = entry
			}
		}
		if st.traffic30d != nil && !bucketUTC.Before(cutoff30d) {
			cur := st.traffic30d[key.UserID]
			cur.Upload += val.Upload
			cur.Download += val.Download
			st.traffic30d[key.UserID] = cur
		}
	}
}

// getEnabledUsers returns a read-only slice of enabled users ordered by id,
// cached per userGen so bulk config builds share one query instead of N*M.
func (st *panelState) getEnabledUsers(db *gorm.DB) ([]model.User, error) {
	var genBefore uint64
	if st != nil {
		genBefore = st.userGen.Load()
		st.authMu.RLock()
		if st.enabledUsers != nil && st.enabledUsersGen == genBefore {
			users := st.enabledUsers
			st.authMu.RUnlock()
			return users, nil
		}
		st.authMu.RUnlock()
	}
	var users []model.User
	if err := db.Where("enabled = ?", true).Order("id").Find(&users).Error; err != nil {
		return nil, err
	}
	if st != nil && st.userGen.Load() == genBefore {
		st.authMu.Lock()
		if st.userGen.Load() == genBefore {
			st.enabledUsers = users
			st.enabledUsersGen = genBefore
		}
		st.authMu.Unlock()
	}
	return users, nil
}

// userTrafficTotals30d returns cached 30-day per-user traffic totals for the
// current UTC hour, updated incrementally as new traffic commits.
func (st *panelState) userTrafficTotals30d(db *gorm.DB, now time.Time) (map[uint]userBucketValue, error) {
	hour := now.UTC().Truncate(time.Hour)
	if st != nil {
		st.quotaMu.RLock()
		if st.traffic30d != nil && st.traffic30dHour.Equal(hour) {
			cp := make(map[uint]userBucketValue, len(st.traffic30d))
			for k, v := range st.traffic30d {
				cp[k] = v
			}
			st.quotaMu.RUnlock()
			return cp, nil
		}
		st.quotaMu.RUnlock()
	}
	var genBefore uint64
	if st != nil {
		genBefore = st.quotaGen.Load()
	}
	totals, err := userTrafficTotalsSince(db, hour.Add(-30*24*time.Hour))
	if err != nil {
		return nil, err
	}
	if st != nil && st.quotaGen.Load() == genBefore {
		st.quotaMu.Lock()
		if st.quotaGen.Load() == genBefore {
			stored := make(map[uint]userBucketValue, len(totals))
			for k, v := range totals {
				stored[k] = v
			}
			st.traffic30d = stored
			st.traffic30dHour = hour
		}
		st.quotaMu.Unlock()
	}
	return totals, nil
}

// rememberProxyTrafficIdentitiesCached avoids redundant DB write transactions
// during config rebuilds for identities already verified in memory.
func (st *panelState) rememberProxyTrafficIdentitiesCached(db *gorm.DB, rows []model.UserTrafficIdentity) error {
	if len(rows) == 0 {
		return nil
	}
	if st == nil {
		return rememberProxyTrafficIdentities(db, rows)
	}
	genBefore := st.idGen.Load()
	var unseen []model.UserTrafficIdentity
	st.idMu.RLock()
	for _, row := range rows {
		key := trafficIdentityKey{serverID: row.ServerID, inboundID: row.InboundID, name: row.Name}
		if owner, ok := st.verifiedIdentities[key]; ok {
			if owner.userID != row.UserID || owner.userKey != row.UserKey {
				st.idMu.RUnlock()
				return fmt.Errorf("proxy traffic identity already belongs to another account")
			}
			continue
		}
		unseen = append(unseen, row)
	}
	st.idMu.RUnlock()
	if len(unseen) == 0 {
		return nil
	}
	type inboundGroupKey struct{ serverID, inboundID uint }
	groups := make(map[inboundGroupKey][]model.UserTrafficIdentity)
	for _, row := range unseen {
		gk := inboundGroupKey{serverID: row.ServerID, inboundID: row.InboundID}
		groups[gk] = append(groups[gk], row)
	}
	writeDB := withoutCacheInvalidation(db)
	for _, batch := range groups {
		if err := rememberProxyTrafficIdentities(writeDB, batch); err != nil {
			return err
		}
	}
	if st.idGen.Load() == genBefore {
		st.idMu.Lock()
		if st.idGen.Load() == genBefore {
			for _, row := range unseen {
				key := trafficIdentityKey{serverID: row.ServerID, inboundID: row.InboundID, name: row.Name}
				st.verifiedIdentities[key] = trafficIdentityOwner{userID: row.UserID, userKey: row.UserKey}
			}
		}
		st.idMu.Unlock()
	}
	return nil
}

// ---------- Subscription Response LRU Cache ----------

func (st *panelState) getSubCache(key subCacheKey) (subCacheValue, bool) {
	if st == nil {
		return subCacheValue{}, false
	}
	st.subMu.Lock()
	defer st.subMu.Unlock()
	if elem, ok := st.subMap[key]; ok {
		st.subLRU.MoveToFront(elem)
		return elem.Value.(subCacheNode).val, true
	}
	return subCacheValue{}, false
}

func (st *panelState) putSubCache(key subCacheKey, contentType string, raw []byte) subCacheValue {
	sum := sha256.Sum256(raw)
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`
	var gz []byte
	if len(raw) >= 512 {
		var buf bytes.Buffer
		gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err == nil {
			if _, werr := gw.Write(raw); werr == nil && gw.Close() == nil && buf.Len() < len(raw) {
				gz = buf.Bytes()
			}
		}
	}
	val := subCacheValue{
		contentType: contentType,
		raw:         raw,
		gzipped:     gz,
		etag:        etag,
		size:        len(raw) + len(gz) + 128,
	}
	if st == nil || val.size > subCacheMaxBytes/4 {
		return val
	}
	st.subMu.Lock()
	defer st.subMu.Unlock()
	if elem, ok := st.subMap[key]; ok {
		old := elem.Value.(subCacheNode)
		st.subBytes -= old.val.size
		elem.Value = subCacheNode{key: key, val: val}
		st.subBytes += val.size
		st.subLRU.MoveToFront(elem)
		return val
	}
	elem := st.subLRU.PushFront(subCacheNode{key: key, val: val})
	st.subMap[key] = elem
	st.subBytes += val.size
	for (st.subBytes > subCacheMaxBytes || st.subLRU.Len() > subCacheMaxEntries) && st.subLRU.Len() > 0 {
		back := st.subLRU.Back()
		node := back.Value.(subCacheNode)
		delete(st.subMap, node.key)
		st.subBytes -= node.val.size
		st.subLRU.Remove(back)
	}
	return val
}

func clientAcceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "gzip" || strings.HasPrefix(part, "gzip;") {
			if strings.Contains(part, "q=0") && !strings.Contains(part, "q=0.") {
				return false
			}
			return true
		}
	}
	return false
}

// gatherNodesFromSnapshot builds a user's node list purely from the in-memory
// control-plane snapshot and cached user_node_orders (zero SQL on warm hit).
func (a *App) gatherNodesFromSnapshot(snap *controlPlaneSnapshot, user *model.User) ([]node, error) {
	var out []node
	var tpl *model.SubscriptionTemplate
	if user.TemplateID != nil {
		tpl = snap.enabledTemplates[*user.TemplateID]
	}

	if len(user.ServerIDs) > 0 || tpl != nil {
		var serverIDSet map[uint]struct{}
		if tpl == nil {
			serverIDSet = make(map[uint]struct{}, len(user.ServerIDs))
			for _, sid := range user.ServerIDs {
				serverIDSet[sid] = struct{}{}
			}
		}
		for i := range snap.servers {
			srv := &snap.servers[i]
			if tpl == nil {
				if _, ok := serverIDSet[srv.ID]; !ok {
					continue
				}
			}
			host := snap.serverAddress[srv.ID]
			if host == "" {
				continue
			}
			inbounds := snap.enabledInbounds[srv.ID]
			if len(inbounds) == 0 {
				continue
			}
			var batch []node
			for j := range inbounds {
				pi := &inbounds[j]
				ib := &pi.row
				explicit := user.HasInbound(srv.ID, ib.ID)
				granted := explicit || tpl.Matches(managedTemplateNode(srv, ib))
				if !granted {
					continue
				}
				st := pi.settings
				if err := st.ValidateMultiUser(string(ib.Type)); err != nil {
					if !explicit {
						continue
					}
					return nil, fmt.Errorf("inbound %q settings: %w", ib.Tag, err)
				}
				var identity singbox.ProxyUser
				if pi.multiUser {
					st.SingleUser = false
					identity = proxyIdentity(user, ib.ID)
				} else {
					st.MultiUser = false
					st.SingleUser = true
					identity = st.SingleUserIdentity()
				}
				batch = append(batch, node{
					orderType:    userNodeTypeManaged,
					orderID:      ib.ID,
					tag:          ib.Tag,
					server:       host,
					port:         ib.ListenPort,
					typ:          string(ib.Type),
					region:       srv.Region,
					settings:     st,
					user:         identity,
					presetGroups: ib.PresetGroups,
				})
			}
			if len(batch) > 0 {
				nameServerNodes(srv.Name, batch)
				out = append(out, batch...)
			}
		}
	}

	for i := range snap.customNodes {
		cn := &snap.customNodes[i]
		if !cn.row.Enabled || !cn.valid {
			continue
		}
		explicit := cn.hasUser(user.ID)
		if !explicit && tpl == nil {
			continue
		}
		n := cn.parsed
		if !explicit && !tpl.Matches(model.TemplateNode{
			Name: n.name, Tag: n.tag, Protocol: n.typ, Server: cn.row.SourceName,
			Region: n.region, Group: cn.row.Group, Source: "external",
		}) {
			continue
		}
		out = append(out, n)
	}

	if len(out) > 0 {
		orders, err := a.state.getUserNodeOrders(a.rdb(), user.ID)
		if err == nil && len(orders) > 0 {
			applyUserNodeOrderRows(orders, out)
		}
	}
	return out, nil
}

func applyUserNodeOrderRows(rows []model.UserNodeOrder, nodes []node) {
	if len(nodes) == 0 || len(rows) == 0 {
		return
	}
	type orderKey struct {
		nodeType string
		nodeID   uint
	}
	positions := make(map[orderKey]int, len(rows))
	customNames := make(map[orderKey]string, len(rows))
	for i, row := range rows {
		key := orderKey{nodeType: row.NodeType, nodeID: row.NodeID}
		positions[key] = i
		if custom := strings.TrimSpace(row.CustomName); custom != "" {
			customNames[key] = custom
		}
	}
	for i := range nodes {
		key := orderKey{nodeType: nodes[i].orderType, nodeID: nodes[i].orderID}
		if custom := customNames[key]; custom != "" {
			nodes[i].name = custom
			if flagRegion := regionFromName(custom); flagRegion != "" {
				nodes[i].region = flagRegion
			}
		}
	}
	unknown := len(rows)
	if len(nodes) < 2 {
		return
	}
	sort.SliceStable(nodes, func(i, j int) bool {
		pi, ok := positions[orderKey{nodeType: nodes[i].orderType, nodeID: nodes[i].orderID}]
		if !ok {
			pi = unknown
		}
		pj, ok := positions[orderKey{nodeType: nodes[j].orderType, nodeID: nodes[j].orderID}]
		if !ok {
			pj = unknown
		}
		return pi < pj
	})
}

func (a *App) renderSubscriptionPayload(format, preset string, nodes []node) (contentType string, data []byte) {
	switch format {
	case "sing-box", "singbox":
		return "application/json; charset=utf-8", a.renderSingboxBytes(nodes)
	case "clash", "clash-meta", "clashmeta":
		return "text/yaml; charset=utf-8", a.renderClashBytes(preset, nodes)
	case "shadowrocket":
		proxies, _ := shadowrocketProxies(nodes)
		b, _ := marshalClashProxiesYAML(proxies)
		return "text/yaml; charset=utf-8", b
	case "surge":
		return "text/plain; charset=utf-8", a.renderSurgeBytes(nodes)
	default:
		return "text/plain; charset=utf-8", a.renderLinksBytes(nodes)
	}
}
