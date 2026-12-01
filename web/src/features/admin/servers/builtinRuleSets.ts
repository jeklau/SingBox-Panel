import type { BuiltinRuleSetPreset } from '../../../types'

const META_RULES_SING_BASE = 'https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/sing/geo/'

// Mirrors internal/services/panel/builtin_rulesets.go so forms have immediate
// preset metadata before or without a separate catalog fetch.
export const DEFAULT_BUILTIN_RULE_SETS: BuiltinRuleSetPreset[] = [
  {
    tag: 'geosite-category-ai-!cn',
    group: 'category-ai-!cn',
    label: 'AI (category-ai-!cn)',
    type: 'remote',
    format: 'binary',
    url: `${META_RULES_SING_BASE}geosite/category-ai-!cn.srs`,
    update_interval: '1d',
  },
  {
    tag: 'geosite-telegram',
    group: 'telegram',
    label: 'Telegram 域名',
    type: 'remote',
    format: 'binary',
    url: `${META_RULES_SING_BASE}geosite/telegram.srs`,
    update_interval: '1d',
  },
  {
    tag: 'geoip-telegram',
    group: 'telegram',
    label: 'Telegram IP',
    type: 'remote',
    format: 'binary',
    url: `${META_RULES_SING_BASE}geoip/telegram.srs`,
    update_interval: '1d',
  },
  {
    tag: 'geosite-google',
    group: 'google',
    label: 'Google 域名',
    type: 'remote',
    format: 'binary',
    url: `${META_RULES_SING_BASE}geosite/google.srs`,
    update_interval: '1d',
  },
  {
    tag: 'geoip-google',
    group: 'google',
    label: 'Google IP',
    type: 'remote',
    format: 'binary',
    url: `${META_RULES_SING_BASE}geoip/google.srs`,
    update_interval: '1d',
  },
  {
    tag: 'geosite-apple',
    group: 'apple',
    label: 'Apple 域名',
    type: 'remote',
    format: 'binary',
    url: `${META_RULES_SING_BASE}geosite/apple.srs`,
    update_interval: '1d',
  },
]
