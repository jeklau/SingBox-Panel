package panel

import (
	"strings"

	"gorm.io/gorm"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
)

// BuiltinRuleSetPreset describes one panel-bundled sing-box remote rule-set.
type BuiltinRuleSetPreset struct {
	Tag            string `json:"tag"`
	Group          string `json:"group"`
	Label          string `json:"label"`
	Type           string `json:"type"`
	Format         string `json:"format"`
	URL            string `json:"url"`
	UpdateInterval string `json:"update_interval"`
}

const metaRulesDatSingBase = "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/sing/geo/"

// builtinRuleSetPresets provides ready-to-use remote SRS rule-sets for the
// four core routing categories (category-ai-!cn, telegram, google, apple).
var builtinRuleSetPresets = []BuiltinRuleSetPreset{
	{
		Tag:            "geosite-category-ai-!cn",
		Group:          "category-ai-!cn",
		Label:          "AI (category-ai-!cn)",
		Type:           "remote",
		Format:         "binary",
		URL:            metaRulesDatSingBase + "geosite/category-ai-!cn.srs",
		UpdateInterval: "1d",
	},
	{
		Tag:            "geosite-telegram",
		Group:          "telegram",
		Label:          "Telegram 域名",
		Type:           "remote",
		Format:         "binary",
		URL:            metaRulesDatSingBase + "geosite/telegram.srs",
		UpdateInterval: "1d",
	},
	{
		Tag:            "geoip-telegram",
		Group:          "telegram",
		Label:          "Telegram IP",
		Type:           "remote",
		Format:         "binary",
		URL:            metaRulesDatSingBase + "geoip/telegram.srs",
		UpdateInterval: "1d",
	},
	{
		Tag:            "geosite-google",
		Group:          "google",
		Label:          "Google 域名",
		Type:           "remote",
		Format:         "binary",
		URL:            metaRulesDatSingBase + "geosite/google.srs",
		UpdateInterval: "1d",
	},
	{
		Tag:            "geoip-google",
		Group:          "google",
		Label:          "Google IP",
		Type:           "remote",
		Format:         "binary",
		URL:            metaRulesDatSingBase + "geoip/google.srs",
		UpdateInterval: "1d",
	},
	{
		Tag:            "geosite-apple",
		Group:          "apple",
		Label:          "Apple 域名",
		Type:           "remote",
		Format:         "binary",
		URL:            metaRulesDatSingBase + "geosite/apple.srs",
		UpdateInterval: "1d",
	},
}

func lookupBuiltinRuleSet(tag string) (BuiltinRuleSetPreset, bool) {
	tag = strings.TrimSpace(tag)
	for _, preset := range builtinRuleSetPresets {
		if preset.Tag == tag {
			return preset, true
		}
	}
	return BuiltinRuleSetPreset{}, false
}

// ensureBuiltinRuleSets materializes any missing built-in rule-sets referenced
// by tags on serverID inside tx. Existing rule-sets with the same tag are left
// untouched so operator customizations (mirror URL, download_detour, etc.) are
// preserved.
func ensureBuiltinRuleSets(tx *gorm.DB, serverID uint, tags []string, downloadDetour string) ([]model.RuleSet, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	var existing []string
	if err := tx.Model(&model.RuleSet{}).Where("server_id = ?", serverID).Pluck("tag", &existing).Error; err != nil {
		return nil, err
	}
	have := stringSet(existing)
	created := make([]model.RuleSet, 0, len(tags))
	for _, rawTag := range tags {
		tag := strings.TrimSpace(rawTag)
		if tag == "" || have[tag] {
			continue
		}
		preset, ok := lookupBuiltinRuleSet(tag)
		if !ok {
			continue
		}
		row := model.RuleSet{
			ServerID:       serverID,
			Tag:            preset.Tag,
			Type:           preset.Type,
			Format:         preset.Format,
			URL:            preset.URL,
			DownloadDetour: downloadDetour,
			UpdateInterval: preset.UpdateInterval,
		}
		if err := tx.Create(&row).Error; err != nil {
			return nil, err
		}
		have[tag] = true
		created = append(created, row)
	}
	return created, nil
}
