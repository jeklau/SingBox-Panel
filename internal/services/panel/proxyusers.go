package panel

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/singbox"
)

func proxyIdentity(user *model.User, inboundID uint) singbox.ProxyUser {
	seed := user.ProxyToken
	if seed == "" {
		// Rows are backfilled by schema migration 3. This fallback keeps tests and
		// manually-created rows deterministic without coupling proxy credentials
		// to the login password.
		seed = user.SubToken
	}
	identity := user.Email
	if identity == "" {
		identity = fmt.Sprintf("u%d", user.ID)
	}
	uuidSum := sha256.Sum256([]byte(fmt.Sprintf("uuid:%s:%d", seed, inboundID)))
	uuidBytes := uuidSum[:16]
	uuidBytes[6] = (uuidBytes[6] & 0x0f) | 0x40
	uuidBytes[8] = (uuidBytes[8] & 0x3f) | 0x80
	passwordSum := sha256.Sum256([]byte(fmt.Sprintf("password:%s:%d", seed, inboundID)))
	return singbox.ProxyUser{
		Name:     identity,
		Username: identity,
		UUID: fmt.Sprintf("%x-%x-%x-%x-%x",
			uuidBytes[0:4], uuidBytes[4:6], uuidBytes[6:8], uuidBytes[8:10], uuidBytes[10:16]),
		Password: base64.RawURLEncoding.EncodeToString(passwordSum[:18]),
	}
}

// proxyUsersForInboundPreloaded builds a multi-user inbound's proxy user list
// from preloaded enabled users, templates, and batch-loaded quota usage so
// BuildServerConfig does O(1) DB work across all inbounds of a server.
func proxyUsersForInboundPreloaded(
	srv *model.Server,
	inbound *model.Inbound,
	settings singbox.InboundSettings,
	users []model.User,
	templates map[uint]*model.SubscriptionTemplate,
	quotaByUser map[uint]quotaUsage,
	now time.Time,
) ([]singbox.ProxyUser, []model.UserTrafficIdentity, error) {
	if !settings.UseMultiUser(string(inbound.Type)) {
		return nil, nil, nil
	}
	identities := make([]singbox.ProxyUser, 0, len(users))
	trafficIdentities := make([]model.UserTrafficIdentity, 0, len(users))
	for i := range users {
		user := &users[i]
		var tpl *model.SubscriptionTemplate
		if user.TemplateID != nil {
			tpl = templates[*user.TemplateID]
		}
		if user.Expired(now) || !userInboundGranted(user, tpl, srv, inbound) {
			continue
		}
		if user.TrafficQuotaBytes > 0 {
			if usage, ok := quotaByUser[user.ID]; ok && usage.total() >= user.TrafficQuotaBytes {
				continue
			}
		}
		identity := proxyIdentity(user, inbound.ID)
		identity.Name = proxyTrafficName(user)
		identities = append(identities, identity)
		trafficIdentities = append(trafficIdentities, model.UserTrafficIdentity{
			ServerID: inbound.ServerID, InboundID: inbound.ID, Name: identity.Name,
			UserID: user.ID, UserKey: identity.Name,
		})
	}
	if len(identities) == 0 {
		// Several protocols interpret an omitted/empty users list as anonymous or
		// single-credential mode. Keep one unissued credential so revoking the last
		// real user never turns the listener into an open proxy. The Agent token is
		// a stable server-side secret and is never exposed in subscriptions.
		if srv.AgentToken == "" {
			return nil, nil, fmt.Errorf("server %d has no agent token for multi-user lockout credential", inbound.ServerID)
		}
		lockout := proxyIdentity(&model.User{ProxyToken: "lockout:" + srv.AgentToken}, inbound.ID)
		lockout.Name = lockoutProxyUserName
		lockout.Username = lockout.Name
		identities = append(identities, lockout)
	}
	return identities, trafficIdentities, nil
}

func proxyUsersForInbound(db *gorm.DB, inbound *model.Inbound, settings singbox.InboundSettings) ([]singbox.ProxyUser, error) {
	if !settings.UseMultiUser(string(inbound.Type)) {
		return nil, nil
	}
	var users []model.User
	if err := db.Where("enabled = ?", true).Order("id").Find(&users).Error; err != nil {
		return nil, err
	}
	templates, err := enabledTemplates(db)
	if err != nil {
		return nil, err
	}
	var server model.Server
	if err := db.Select("id", "name", "region", "agent_token").First(&server, inbound.ServerID).Error; err != nil {
		return nil, err
	}
	now := time.Now()
	quotaByUser, err := (*panelState)(nil).batchCycleUsage(db, users, now)
	if err != nil {
		return nil, err
	}
	identities, trafficIdentities, err := proxyUsersForInboundPreloaded(&server, inbound, settings, users, templates, quotaByUser, now)
	if err != nil {
		return nil, err
	}
	if err := rememberProxyTrafficIdentities(db, trafficIdentities); err != nil {
		return nil, fmt.Errorf("register proxy traffic identities: %w", err)
	}
	return identities, nil
}

func mergeServerIDs(groups ...[]uint) []uint {
	seen := make(map[uint]bool)
	var ids []uint
	for _, group := range groups {
		for _, id := range group {
			if id == 0 || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

// refreshUserProxyAccess schedules convergence for every affected managed
// node after a grant, enablement, expiry or deletion changes. The orchestrator
// coalesces repeated requests per server, so a burst of user edits cannot leave
// dozens of goroutines queued behind the same slow or offline Agent.
func (a *App) refreshUserProxyAccess(serverIDs ...[]uint) {
	ids := mergeServerIDs(serverIDs...)
	if len(ids) == 0 || a.orch == nil {
		return
	}
	for _, serverID := range ids {
		a.orch.PushConfigIfManaged(serverID)
	}
}
