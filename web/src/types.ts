// Types mirror the Go API responses (internal/domain/model + handlers).

export type Role = 'admin' | 'user'

export interface User {
  id: number
  email: string
  role: Role
  server_ids: number[]
  inbound_ids: number[]
  template_id?: number | null
  // Per-cycle traffic quota in bytes (0 = unlimited) and its UTC reset day.
  quota_bytes?: number
  quota_reset_day?: number
  // Usage in the current quota cycle; admin list only, and only with a quota.
  traffic_cycle_used?: number
  node_count?: number
  expire_at: string | null
  enabled: boolean
  last_login_at?: string | null
  last_login_ip?: string
  last_sub_at?: string | null
  last_sub_ip?: string
  last_sub_client?: string
  last_sub_ua?: string
  sub_fetch_count?: number
  // Subscription activity is only present in admin responses.
  sub_fetches_24h?: number
  sub_ips_24h?: number
  // Attributed traffic of the last 30 days (multi-user inbounds only).
  traffic_upload_30d?: number
  traffic_download_30d?: number
  // sub_token intentionally absent: the API never returns it (see model.User).
  // Subscription URLs come from the current-user or admin user-detail endpoints.
  created_at: string
  updated_at: string
}

export interface Server {
  id: number
  name: string
  address: string
  remark: string
  region: string
  online: boolean
  last_seen: string | null
  hostname: string
  os: string
  arch: string
  kernel: string
  public_ip: string
  public_ipv6?: string
  cpu_model?: string
  cpu_cores?: number
  virtualization?: string
  network_interfaces?: string[]
  default_interface?: string
  agent_version: string
  agent_has_update?: boolean
  agent_latest_version?: string
  singbox_installed: boolean
  singbox_version: string
  singbox_active: boolean
  singbox_has_update?: boolean
  singbox_latest_version?: string
  uptime: number
  load1: number
  mem_used: number
  mem_total: number
  host_metrics_available?: boolean
  cpu_percent?: number | null
  swap_used?: number
  swap_total?: number
  disk_used?: number
  disk_total?: number
  singbox_uptime?: number
  nic_active_interface?: string
  nic_rx_rate?: number
  nic_tx_rate?: number
  nic_cycle_rx?: number
  nic_cycle_tx?: number
  nic_cycle_used?: number
  nic_cycle_start?: string | null
  nic_cycle_next_reset?: string | null
  nic_interface?: string
  nic_traffic_quota?: number
  nic_billing_mode?: NICBillingMode
  nic_offset_cycle_start?: string | null
  nic_offset_rx?: number
  nic_offset_tx?: number
  final_outbound: string
  traffic_available?: boolean
  traffic_upload_rate?: number
  traffic_download_rate?: number
  traffic_reset_day?: number
  config_mode: 'managed' | 'raw' | ''
  agent_url: string
  inbounds?: Inbound[]
  created_at: string
  updated_at: string
}

export type NICBillingMode = 'both' | 'tx' | 'rx' | 'max'

export interface HostMetricsSnapshot {
  ts: number
  cpu_percent?: number | null
  load1: number
  mem_used: number
  mem_total: number
  swap_used: number
  swap_total: number
  disk_used: number
  disk_total: number
  uptime: number
  singbox_uptime: number
  singbox_active: boolean
  nic_interface?: string
  nic_rx_rate: number
  nic_tx_rate: number
  network_interfaces?: string[]
  default_interface?: string
}

export interface ServerNetworkConfigInput {
  nic_interface?: string
  nic_traffic_quota?: number
  traffic_reset_day?: number
  nic_billing_mode?: NICBillingMode
  nic_offset_rx?: number
  nic_offset_tx?: number
  reset_offset?: boolean
}

export type LatencyProbeType = 'tcping' | 'icmp'
export type LatencyRange = '1d' | '7d' | '30d'

export interface LatencyTarget {
  id: number
  name: string
  type: LatencyProbeType
  host: string
  port: number
  interval_seconds: number
  enabled: boolean
  sort_order: number
  created_at?: string
  updated_at?: string
}

export interface LatencyPoint {
  time: string
  avg_ms: number | null
  loss_rate: number
  total: number
  success: number
}

export interface LatencyTargetSeries {
  id: number
  name: string
  type: LatencyProbeType
  host: string
  port: number
  interval_seconds: number
  enabled: boolean
  server_enabled: boolean
  latest_ms: number | null
  avg_ms: number | null
  loss_rate: number
  points: LatencyPoint[]
}

export interface ServerLatencySeries {
  range: LatencyRange
  step_seconds: number
  start: string
  end: string
  targets: LatencyTargetSeries[]
}

export type TrafficRange = '15m' | '30m' | '1h' | '12h' | '24h' | '7d' | '30d'

export interface TrafficPoint {
  time: string
  upload: number
  download: number
  upload_rate: number
  download_rate: number
  tcp_connections: number
  udp_connections: number
}

export interface TrafficPortSeries {
  inbound_id: number
  tag: string
  port: number
  type: string
  upload: number
  download: number
  points: TrafficPoint[]
}

export interface TrafficSeries {
  available: boolean
  range: TrafficRange
  step_seconds: number
  timezone?: string
  traffic_reset_day: number
  updated_at: string | null
  upload: number
  download: number
  peak_upload_rate?: number
  peak_download_rate?: number
  unattributed_upload?: number
  unattributed_download?: number
  upload_rate: number
  download_rate: number
  tcp_connections: number
  udp_connections: number
  points: TrafficPoint[]
  ports: TrafficPortSeries[]
}

export type UserTrafficRange = '24h' | '7d' | '30d'

export interface UserTrafficInbound {
  server_id: number
  server_name: string
  inbound_id: number
  tag: string
  port: number
  type: string
  deleted: boolean
  upload: number
  download: number
}

export interface UserTrafficSeries {
  range: UserTrafficRange
  step_seconds: number
  timezone: string
  upload: number
  download: number
  points: TrafficPoint[]
  inbounds: UserTrafficInbound[]
}

export type InboundType =
  | 'shadowsocks'
  | 'snell'
  | 'vless'
  | 'anytls'
  | 'vmess'
  | 'tuic'
  | 'trojan'
  | 'hysteria2'
  | 'socks'

export interface RealitySettings {
  enabled?: boolean
  handshake_server?: string
  handshake_server_port?: number
  private_key?: string
  public_key?: string
  short_id?: string[]
  max_time_difference?: string
  guard?: RealityGuardSettings
}

// RealityGuardSettings describes the optional front SNI filter: the public
// port runs a sniffing `direct` inbound that only relays allowlisted SNI
// handshakes to the real VLESS listener on 127.0.0.1:<internal_port>.
export interface RealityGuardSettings {
  enabled?: boolean
  internal_port?: number
  sniff_timeout?: string
  server_names?: string[]
  tag?: string
}

export interface TLSSettings {
  enabled?: boolean
  server_name?: string
  alpn?: string[]
  self_signed?: boolean
  certificate?: string
  key?: string
  certificate_path?: string
  key_path?: string
  acme_domain?: string
  acme_email?: string
  reality?: RealitySettings
  insecure?: boolean
  fingerprint?: string
}

export interface TransportSettings {
  type?: string // '' (tcp) | ws | httpupgrade
  path?: string
  headers?: Record<string, string | string[]>
  max_early_data?: number
  early_data_header?: string
}

export interface FallbackSettings {
  server?: string
  server_port?: number
}

export interface InboundSettings {
  method?: string
  ss_server_psk?: string
  flow?: string
  packet_encoding?: string
  vmess_security?: string
  vmess_alter_id?: number
  up_mbps?: number
  down_mbps?: number
  obfs_type?: string
  obfs_password?: string
  gecko_min_packet_size?: number
  gecko_max_packet_size?: number
  ignore_client_bandwidth?: boolean
  congestion_control?: string
  auth_timeout?: string
  zero_rtt_handshake?: boolean
  heartbeat?: string
  tuic_udp_relay_mode?: string
  anytls_udp_over_stream?: boolean
  trojan_fallback?: FallbackSettings
  snell_version?: number
  snell_psk?: string
  snell_reuse?: boolean
  snell_network?: string
  snell_obfs_mode?: string
  snell_obfs_host?: string
  snell_mode?: string
  // single-credential mode
  single_user?: boolean
  multi_user?: boolean
  username?: string
  uuid?: string
  password?: string
  transport?: TransportSettings
  tls?: TLSSettings
}

// OutboundType is a routing target protocol (plus "direct").
export type OutboundType =
  | 'direct'
  | 'vless'
  | 'vmess'
  | 'trojan'
  | 'shadowsocks'
  | 'hysteria2'
  | 'tuic'
  | 'socks'
  | 'anytls'
  | 'snell'

export interface OutboundSettings {
  server?: string
  server_port?: number
  username?: string
  uuid?: string
  password?: string
  settings?: InboundSettings
}

export interface Outbound {
  id: number
  server_id: number
  tag: string
  type: OutboundType
  settings: OutboundSettings
  remark: string
  sort: number
  // Set when the outbound was imported from a panel node and follows it.
  source_kind?: 'inbound' | 'custom_node'
  source_id?: number
}

// RuleMatch mirrors singbox.RuleInput match fields.
export interface RuleMatch {
  action?: 'route' | 'sniff' | 'reject' | 'hijack-dns'
  inbound?: string[]
  domain?: string[]
  domain_suffix?: string[]
  domain_keyword?: string[]
  ip_cidr?: string[]
  source_ip_cidr?: string[]
  port?: number[]
  protocol?: string[]
  sniffer?: string[]
  method?: 'default' | 'drop'
  network?: string
  rule_set?: string[]
  rule_set_ip_cidr_match_source?: boolean
}

export interface RouteRule {
  id: number
  server_id: number
  sort: number
  match: RuleMatch
  outbound: string
  remark: string
  enabled: boolean
}

export interface RuleSet {
  id: number
  server_id: number
  tag: string
  type: 'remote' | 'local'
  format: 'binary' | 'source'
  url?: string
  path?: string
  download_detour?: string
  update_interval?: string
  created_at?: string
  updated_at?: string
}

export interface BuiltinRuleSetPreset {
  tag: string
  group: string
  label: string
  type: 'remote' | 'local'
  format: 'binary' | 'source'
  url: string
  update_interval: string
}

export interface Inbound {
  id: number
  server_id: number
  tag: string
  type: InboundType
  listen_port: number
  enabled: boolean
  settings: InboundSettings
  remark: string
  preset_groups?: string[]
  created_at: string
  updated_at: string
}

export interface Overview {
  servers_total: number
  servers_online: number
  users_total: number
  users_enabled: number
  users_expiring: number
  inbounds_total: number
  outbounds_total: number
  rules_total: number
  cpu_percent: number
  mem_used: number
  mem_total: number
  mem_percent: number
  uptime_seconds: number
}

export interface InboundBrief {
  tag: string
  type: string
  listen_port: number
}

export interface StatusData {
  singbox_installed: boolean
  singbox_version: string
  service_active: boolean
  service_enabled: boolean
  has_config?: boolean
  inbounds?: InboundBrief[]
  hostname?: string
  os?: string
  arch?: string
  kernel?: string
  public_ip?: string
  load1?: number
  mem_used?: number
  mem_total?: number
  uptime?: number
}

export interface RemoteConfig {
  path: string
  exists: boolean
  raw: string
  inbounds?: InboundBrief[]
}
