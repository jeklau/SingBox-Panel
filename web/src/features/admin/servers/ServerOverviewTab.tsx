import { useCallback, useEffect, useMemo, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import {
  Activity,
  ArrowUpDown,
  Box,
  Calendar,
  Clock,
  Cpu,
  Download,
  Eye,
  FileText,
  Gauge,
  Globe,
  Info,
  Monitor,
  Network,
  RotateCw,
  Settings,
  SlidersHorizontal,
  Terminal,
} from 'lucide-react'
import { Button, Tooltip } from '../../../ui'
import { errMsg, getServerLatency, getServerTraffic, isCanceledRequest } from '../../../api'
import { useSSE } from '../../../useSSE'
import type { SSEMessage } from '../../../useSSE'
import type {
  HostMetricsSnapshot,
  LatencyRange,
  NICBillingMode,
  Server,
  ServerLatencySeries,
  TrafficRange,
  TrafficSeries,
} from '../../../types'
import { formatBytes, formatDuration } from '../../../util'
import { LatencyChart, UsageBarChart, latencySeriesColor } from './ServerOverviewCharts'
import { NetworkSettingsModal } from './NetworkSettingsModal'
import { LatencyTargetsModal } from './LatencyTargetsModal'
import '../../../styles/server-overview.css'

const DAY_RANGES: { key: LatencyRange; trafficRange: TrafficRange; label: string }[] = [
  { key: '1d', trafficRange: '24h', label: '1天' },
  { key: '7d', trafficRange: '7d', label: '7天' },
  { key: '30d', trafficRange: '30d', label: '30天' },
]

const BILLING_MODE_LABELS: Record<NICBillingMode, string> = {
  both: '双向',
  tx: '仅出站',
  rx: '仅入站',
  max: '单向取大',
}

const PROTOCOL_LABELS: Record<string, string> = {
  vless: 'vless',
  vmess: 'vmess',
  ss: 'shadowsocks',
  shadowsocks: 'shadowsocks',
  trojan: 'trojan',
  hysteria2: 'hysteria2',
  hysteria: 'hysteria',
  tuic: 'tuic',
  anytls: 'anytls',
  socks: 'socks',
  socks5: 'socks5',
  snell: 'snell',
  mixed: 'mixed',
}

function formatVirtualization(v?: string): string {
  const s = (v || '').trim()
  if (!s) return '—'
  if (s.toLowerCase() === 'none') return '物理机'
  return s
}

function formatShortDate(iso?: string | null): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const y = d.getUTCFullYear()
  const m = String(d.getUTCMonth() + 1).padStart(2, '0')
  const day = String(d.getUTCDate()).padStart(2, '0')
  return `${y}-${m}-${day}`
}

function progressTone(pct: number | null): string {
  if (pct === null) return ''
  if (pct >= 90) return ' is-danger'
  if (pct >= 80) return ' is-warn'
  return ''
}

function RangeSwitch({
  value,
  onChange,
  label,
}: {
  value: LatencyRange
  onChange: (next: LatencyRange) => void
  label: string
}) {
  return (
    <div className="so-range-group" role="group" aria-label={label}>
      {DAY_RANGES.map((item) => (
        <button
          key={item.key}
          type="button"
          className={`so-range-btn${value === item.key ? ' is-active' : ''}`}
          aria-pressed={value === item.key}
          onClick={() => onChange(item.key)}
        >
          {item.label}
        </button>
      ))}
    </div>
  )
}

export function ServerOverviewTab({
  server,
  busy,
  onEditConfig,
  onRestart,
  onInstallSingbox,
  onServerUpdated,
}: {
  server: Server
  busy: string
  onEditConfig: () => void
  onRestart: () => void
  onInstallSingbox: () => void
  onServerUpdated: (next: Server) => void
}) {
  const navigate = useNavigate()
  const [liveHost, setLiveHost] = useState<HostMetricsSnapshot | null>(null)
  const [netModalOpen, setNetModalOpen] = useState(false)
  const [latModalOpen, setLatModalOpen] = useState(false)

  // Latency monitoring state
  const [latencyRange, setLatencyRange] = useState<LatencyRange>('1d')
  const [latencyData, setLatencyData] = useState<ServerLatencySeries | null>(null)
  const [latencyLoading, setLatencyLoading] = useState(false)
  const [latencyError, setLatencyError] = useState<string | null>(null)
  const [hiddenTargets, setHiddenTargets] = useState<Set<number>>(() => new Set())
  const [latencyReloadKey, setLatencyReloadKey] = useState(0)

  // Sing-box historical usage & port traffic state
  const [usageRange, setUsageRange] = useState<LatencyRange>('1d')
  const [portRange, setPortRange] = useState<LatencyRange>('1d')
  const [trafficByRange, setTrafficByRange] = useState<Partial<Record<TrafficRange, TrafficSeries>>>({})
  const [trafficLoading, setTrafficLoading] = useState<Partial<Record<TrafficRange, boolean>>>({})

  // Reset per-server transient live state when switching servers.
  useEffect(() => {
    setLiveHost(null)
    setHiddenTargets(new Set())
    setTrafficByRange({})
    setTrafficLoading({})
    setLatencyData(null)
    setLatencyError(null)
  }, [server.id])

  // On-demand 3s SSE live telemetry while viewing Overview on an online server.
  const onSSEMessage = useCallback((msg: SSEMessage) => {
    if (msg.kind === 'host' && msg.data && typeof msg.data === 'object') {
      setLiveHost(msg.data as HostMetricsSnapshot)
    }
  }, [])
  useSSE(`/api/admin/servers/${server.id}/traffic/live`, server.online, onSSEMessage)

  // Fetch latency series.
  useEffect(() => {
    const controller = new AbortController()
    setLatencyLoading(true)
    setLatencyError(null)
    getServerLatency(server.id, latencyRange, controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) setLatencyData(res)
      })
      .catch((error) => {
        if (!isCanceledRequest(error) && !controller.signal.aborted) {
          setLatencyError(errMsg(error))
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) setLatencyLoading(false)
      })
    return () => controller.abort()
  }, [server.id, latencyRange, latencyReloadKey])

  // Fetch sing-box traffic series for selected ranges (deduplicated when both cards use the same range).
  const neededTrafficRanges = useMemo(() => {
    const r1 = DAY_RANGES.find((d) => d.key === usageRange)!.trafficRange
    const r2 = DAY_RANGES.find((d) => d.key === portRange)!.trafficRange
    return r1 === r2 ? [r1] : [r1, r2]
  }, [usageRange, portRange])

  useEffect(() => {
    const controllers: AbortController[] = []
    for (const tr of neededTrafficRanges) {
      if (trafficByRange[tr]) continue
      const controller = new AbortController()
      controllers.push(controller)
      setTrafficLoading((prev) => ({ ...prev, [tr]: true }))
      getServerTraffic(server.id, tr, controller.signal)
        .then((res) => {
          if (!controller.signal.aborted) {
            setTrafficByRange((prev) => ({ ...prev, [tr]: res }))
          }
        })
        .catch(() => undefined)
        .finally(() => {
          if (!controller.signal.aborted) {
            setTrafficLoading((prev) => ({ ...prev, [tr]: false }))
          }
        })
    }
    return () => controllers.forEach((c) => c.abort())
  }, [server.id, neededTrafficRanges, trafficByRange])

  // Merge live SSE snapshot onto server record.
  const online = server.online
  const hasHostV2 = Boolean(liveHost || server.host_metrics_available)
  const cpuPercent = online
    ? (liveHost?.cpu_percent !== undefined ? liveHost.cpu_percent : server.cpu_percent ?? null)
    : null
  const load1 = online ? (liveHost?.load1 ?? server.load1 ?? 0) : null
  const memUsed = liveHost?.mem_used ?? server.mem_used ?? 0
  const memTotal = liveHost?.mem_total ?? server.mem_total ?? 0
  const memPct = online && memTotal > 0 ? Math.min(100, (memUsed / memTotal) * 100) : null

  const swapUsed = liveHost?.swap_used ?? server.swap_used ?? 0
  const swapTotal = liveHost?.swap_total ?? server.swap_total ?? 0
  const swapDisabled = online && hasHostV2 && swapTotal === 0
  const swapPct = online && hasHostV2 ? (swapTotal > 0 ? Math.min(100, (swapUsed / swapTotal) * 100) : 0) : null

  const diskUsed = liveHost?.disk_used ?? server.disk_used ?? 0
  const diskTotal = liveHost?.disk_total ?? server.disk_total ?? 0
  const diskPct = online && diskTotal > 0 ? Math.min(100, (diskUsed / diskTotal) * 100) : null

  const hostUptime = liveHost?.uptime ?? server.uptime ?? 0
  const singboxActive = liveHost ? liveHost.singbox_active : server.singbox_active
  const singboxUptime = liveHost?.singbox_uptime ?? server.singbox_uptime ?? 0

  const activeNic = server.nic_interface || liveHost?.nic_interface || server.nic_active_interface || server.default_interface || ''
  const nicRxRate = online && hasHostV2 ? (liveHost?.nic_rx_rate ?? server.nic_rx_rate ?? 0) : null
  const nicTxRate = online && hasHostV2 ? (liveHost?.nic_tx_rate ?? server.nic_tx_rate ?? 0) : null

  const cycleRx = server.nic_cycle_rx ?? 0
  const cycleTx = server.nic_cycle_tx ?? 0
  const cycleUsed = server.nic_cycle_used ?? 0
  const nicQuota = server.nic_traffic_quota ?? 0
  const quotaPct = nicQuota > 0 ? Math.min(100, (cycleUsed / nicQuota) * 100) : null
  const overQuota = nicQuota > 0 && cycleUsed >= nicQuota
  const nearQuota = nicQuota > 0 && !overQuota && cycleUsed / nicQuota >= 0.85

  const billingMode = (server.nic_billing_mode || 'both') as NICBillingMode
  const resetDay = server.traffic_reset_day || 1
  const nextResetStr = formatShortDate(server.nic_cycle_next_reset)

  const cpuModelLabel = server.cpu_model
    ? `${server.cpu_model}${server.cpu_cores ? ` (${server.cpu_cores} 核)` : ''}`
    : server.cpu_cores
      ? `${server.cpu_cores} 核`
      : '—'

  const allTargets = latencyData?.targets ?? []
  const activeTargets = useMemo(() => allTargets.filter((t) => t.server_enabled), [allTargets])

  const usageTrafficRange = DAY_RANGES.find((d) => d.key === usageRange)!.trafficRange
  const portTrafficRange = DAY_RANGES.find((d) => d.key === portRange)!.trafficRange
  const usageSeries = trafficByRange[usageTrafficRange]
  const portSeries = trafficByRange[portTrafficRange]
  const sortedPorts = useMemo(() => {
    const list = portSeries?.ports ?? []
    return [...list].sort((a, b) => (b.upload + b.download) - (a.upload + a.download))
  }, [portSeries])

  const toggleLegend = (id: number) => {
    setHiddenTargets((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  return (
    <div className="so-wrap">
      {/* Row 1: 4-column Resource KPI Strip */}
      <section className="so-kpi-strip" aria-label="主机实时资源">
        <div className="so-kpi-cell">
          <div className="so-kpi-top">
            <span>CPU</span>
            <span className="so-kpi-sub">{load1 !== null ? `负载 ${load1.toFixed(2)}` : '—'}</span>
          </div>
          <div className="so-kpi-value">{cpuPercent !== null ? `${cpuPercent.toFixed(1)}%` : '—'}</div>
          <progress
            className={`so-progress${progressTone(cpuPercent)}`}
            max={100}
            value={cpuPercent ?? 0}
            aria-label="CPU 使用率"
          />
          <div className="so-kpi-foot">{server.cpu_cores ? `${server.cpu_cores} vCPU` : '—'}</div>
        </div>

        <div className="so-kpi-cell">
          <div className="so-kpi-top">
            <span>内存</span>
            <span className="so-kpi-sub">{memPct !== null ? `${Math.round(memPct)}%` : '—'}</span>
          </div>
          <div className="so-kpi-value">{memPct !== null ? `${memPct.toFixed(1)}%` : '—'}</div>
          <progress
            className={`so-progress${progressTone(memPct)}`}
            max={100}
            value={memPct ?? 0}
            aria-label="内存使用率"
          />
          <div className="so-kpi-foot">
            {online && memTotal > 0 ? `${formatBytes(memUsed)} / ${formatBytes(memTotal)}` : '—'}
          </div>
        </div>

        <div className="so-kpi-cell">
          <div className="so-kpi-top">
            <span>Swap</span>
            <span className="so-kpi-sub">
              {swapDisabled ? '未启用' : swapPct !== null ? `${Math.round(swapPct)}%` : '—'}
            </span>
          </div>
          <div className="so-kpi-value">
            {swapDisabled ? '0%' : swapPct !== null ? `${swapPct.toFixed(1)}%` : '—'}
          </div>
          <progress
            className={`so-progress${progressTone(swapPct)}`}
            max={100}
            value={swapPct ?? 0}
            aria-label="Swap 使用率"
          />
          <div className="so-kpi-foot">
            {online && hasHostV2 ? `${formatBytes(swapUsed)} / ${formatBytes(swapTotal)}` : '—'}
          </div>
        </div>

        <div className="so-kpi-cell">
          <div className="so-kpi-top">
            <span>硬盘</span>
            <span className="so-kpi-sub">{diskPct !== null ? `${Math.round(diskPct)}%` : '—'}</span>
          </div>
          <div className="so-kpi-value">{diskPct !== null ? `${diskPct.toFixed(1)}%` : '—'}</div>
          <progress
            className={`so-progress${progressTone(diskPct)}`}
            max={100}
            value={diskPct ?? 0}
            aria-label="根分区硬盘使用率"
          />
          <div className="so-kpi-foot">
            {online && diskTotal > 0 ? `${formatBytes(diskUsed)} / ${formatBytes(diskTotal)}` : '—'}
          </div>
        </div>
      </section>

      {/* Row 2: 基础参数 + 网络信息 */}
      <div className="so-grid">
        <section className="so-card ui-card">
          <div className="so-card-head">
            <h2 className="so-card-title">基础参数</h2>
          </div>
          <div className="so-tiles">
            <div className="so-tile">
              <span className="so-tile-label"><Cpu /> CPU</span>
              <span className="so-tile-val">{cpuModelLabel}</span>
            </div>
            <div className="so-tile-row cols-2">
              <div className="so-tile">
                <span className="so-tile-label"><Monitor /> 系统</span>
                <span className="so-tile-val">{server.os || '—'}</span>
              </div>
              <div className="so-tile">
                <span className="so-tile-label"><Terminal /> 内核版本</span>
                <span className="so-tile-val mono">{server.kernel || '—'}</span>
              </div>
            </div>
            <div className="so-tile-row cols-3">
              <div className="so-tile">
                <span className="so-tile-label"><Cpu /> 架构</span>
                <span className="so-tile-val mono">{server.arch || '—'}</span>
              </div>
              <div className="so-tile">
                <span className="so-tile-label"><Box /> 虚拟化</span>
                <span className="so-tile-val">{formatVirtualization(server.virtualization)}</span>
              </div>
              <div className="so-tile">
                <span className="so-tile-label"><Clock /> 运行时长</span>
                <span className="so-tile-val">{online && hostUptime > 0 ? formatDuration(hostUptime) : '—'}</span>
              </div>
            </div>
          </div>
        </section>

        <section className="so-card ui-card">
          <div className="so-card-head">
            <h2 className="so-card-title">网络信息</h2>
            <div className="so-card-actions">
              <Tooltip title="网络与流量设置">
                <button
                  type="button"
                  className="so-icon-btn"
                  aria-label="网络与流量设置"
                  onClick={() => setNetModalOpen(true)}
                >
                  <Settings />
                </button>
              </Tooltip>
            </div>
          </div>
          <div className="so-tiles">
            <div className="so-tile">
              <div className="so-tile-top">
                <span className="so-tile-label"><ArrowUpDown /> 总流量</span>
                <span className="so-tile-extra">
                  ↑ {formatBytes(cycleTx)} · ↓ {formatBytes(cycleRx)}
                </span>
              </div>
              <div className={`so-tile-val so-tile-val-lg${overQuota ? ' is-danger' : nearQuota ? ' is-warn' : ''}`}>
                {formatBytes(cycleUsed)}{' '}
                <span className="so-muted">/ {nicQuota > 0 ? formatBytes(nicQuota) : '不限'}</span>
              </div>
              {quotaPct !== null && (
                <progress
                  className={`so-progress${overQuota ? ' is-danger' : nearQuota ? ' is-warn' : ''}`}
                  max={100}
                  value={quotaPct}
                  aria-label="当月流量配额进度"
                />
              )}
            </div>

            <div className="so-tile">
              <span className="so-tile-label"><Gauge /> 网络速率</span>
              <div className="so-rate-pair">
                <span className="so-rate-up">↑ {nicTxRate !== null ? `${formatBytes(nicTxRate)}/s` : '—'}</span>
                <span className="so-rate-down">↓ {nicRxRate !== null ? `${formatBytes(nicRxRate)}/s` : '—'}</span>
              </div>
            </div>

            <div className="so-tile-row cols-3">
              <div className="so-tile">
                <span className="so-tile-label"><Network /> 监听网卡</span>
                <span className="so-tile-val mono" title={server.nic_interface ? '手动指定' : '自动检测默认网卡'}>
                  {activeNic || '—'}
                </span>
              </div>
              <div className="so-tile">
                <span className="so-tile-label"><Calendar /> 重置周期</span>
                <span className="so-tile-val">
                  每月 {resetDay} 日{nextResetStr ? ` · ${nextResetStr}` : ''}
                </span>
              </div>
              <div className="so-tile">
                <span className="so-tile-label"><SlidersHorizontal /> 统计方式</span>
                <span className="so-tile-val">{BILLING_MODE_LABELS[billingMode] || '双向'}</span>
              </div>
            </div>
          </div>
        </section>
      </div>

      {/* Row 3: 节点信息 + 延迟监测 */}
      <div className="so-grid">
        <section className="so-card ui-card">
          <div className="so-card-head">
            <h2 className="so-card-title">节点信息</h2>
            <div className="so-card-actions">
              <Tooltip title="查看配置文件">
                <button type="button" className="so-icon-btn" aria-label="查看配置文件" onClick={onEditConfig}>
                  <Eye />
                </button>
              </Tooltip>
              <Tooltip title="重启 sing-box">
                <button
                  type="button"
                  className="so-icon-btn"
                  aria-label="重启 sing-box"
                  disabled={!online || !!busy}
                  onClick={onRestart}
                >
                  <RotateCw />
                </button>
              </Tooltip>
              <Tooltip title="安装 / 升级 sing-box">
                <button
                  type="button"
                  className="so-icon-btn"
                  aria-label="安装或升级 sing-box"
                  disabled={!!busy}
                  onClick={onInstallSingbox}
                >
                  <Download />
                </button>
              </Tooltip>
              <Tooltip title="查看该机日志">
                <button
                  type="button"
                  className="so-icon-btn"
                  aria-label="查看该机日志"
                  onClick={() => navigate(`/admin/logs?server=${server.id}`)}
                >
                  <FileText />
                </button>
              </Tooltip>
            </div>
          </div>
          <div className="so-tiles">
            <div className="so-tile-row cols-2">
              <div className="so-tile">
                <span className="so-tile-label"><Box /> sing-box</span>
                <span className="so-tile-val mono">
                  {server.singbox_installed ? (server.singbox_version || '已安装') : '未安装'}
                  {server.singbox_has_update && (
                    <span className="sd-up" title={`可升级至 ${server.singbox_latest_version || ''}`}> ↑</span>
                  )}
                </span>
              </div>
              <div className="so-tile">
                <span className="so-tile-label"><Clock /> 运行时长</span>
                <span className="so-tile-val">
                  {online && singboxActive && singboxUptime > 0 ? formatDuration(singboxUptime) : '—'}
                </span>
              </div>
            </div>

            <div className="so-tile-row cols-2">
              <div className="so-tile">
                <span className="so-tile-label"><Activity /> Agent</span>
                <span className="so-tile-val mono">
                  {server.agent_version || '—'}
                  {server.agent_has_update && (
                    <span className="sd-up" title={`可升级至 ${server.agent_latest_version || ''}`}> ↑</span>
                  )}
                </span>
              </div>
              <div className="so-tile">
                <span className="so-tile-label"><Globe /> 域名</span>
                <span className="so-tile-val mono">{server.address || '—'}</span>
              </div>
            </div>

            <div className="so-tile-row cols-2">
              <div className="so-tile">
                <span className="so-tile-label"><Network /> IPv4</span>
                <span className="so-tile-val mono">{server.public_ip || '—'}</span>
              </div>
              <div className="so-tile">
                <span className="so-tile-label"><Network /> IPv6</span>
                <span className="so-tile-val mono">{server.public_ipv6 || '—'}</span>
              </div>
            </div>
          </div>
        </section>

        <section className="so-card ui-card">
          <div className="so-card-head">
            <h2 className="so-card-title">延迟监测</h2>
            <div className="so-card-actions">
              <RangeSwitch value={latencyRange} onChange={setLatencyRange} label="延迟监测时间范围" />
              <Tooltip title="管理节点延迟目标">
                <button
                  type="button"
                  className="so-icon-btn"
                  aria-label="管理节点延迟目标"
                  onClick={() => setLatModalOpen(true)}
                >
                  <Settings />
                </button>
              </Tooltip>
            </div>
          </div>

          {latencyError ? (
            <div className="so-empty-box">{latencyError}</div>
          ) : latencyLoading && !latencyData ? (
            <div className="so-empty-box">加载延迟数据…</div>
          ) : allTargets.length === 0 ? (
            <div className="so-empty-box">
              <span>尚未配置延迟监测目标</span>
              <Button size="small" onClick={() => navigate('/admin/settings?tab=latency')}>
                前往设置添加监测目标
              </Button>
            </div>
          ) : activeTargets.length === 0 ? (
            <div className="so-empty-box">
              <span>当前节点已关闭所有监测目标</span>
              <Button size="small" onClick={() => setLatModalOpen(true)}>
                启用监测目标
              </Button>
            </div>
          ) : (
            <>
              <div className="so-latency-legends">
                {activeTargets.map((t, idx) => {
                  const hidden = hiddenTargets.has(t.id)
                  const ms = t.latest_ms ?? t.avg_ms
                  const lossClass = t.loss_rate >= 10 ? ' is-danger' : t.loss_rate > 0 ? ' is-warn' : ''
                  return (
                    <button
                      key={t.id}
                      type="button"
                      className={`so-legend-pill${hidden ? ' is-hidden' : ''}`}
                      aria-pressed={!hidden}
                      onClick={() => toggleLegend(t.id)}
                    >
                      <span className="so-legend-dot" style={{ background: latencySeriesColor(idx) }} />
                      <span>{t.name}</span>
                      <span className="so-legend-ms">{ms !== null ? `${Math.round(ms)} ms` : '—'}</span>
                      {t.loss_rate > 0 && (
                        <span className={`so-legend-loss${lossClass}`}>{t.loss_rate}%</span>
                      )}
                    </button>
                  )
                })}
              </div>
              <LatencyChart targets={activeTargets} hiddenIds={hiddenTargets} range={latencyRange} />
            </>
          )}
        </section>
      </div>

      {/* Row 4: 历史用量 + 端口流量 (sing-box proxy traffic) */}
      <div className="so-grid">
        <section className="so-card ui-card">
          <div className="so-card-head">
            <h2 className="so-card-title">历史用量</h2>
            <div className="so-card-actions">
              <RangeSwitch value={usageRange} onChange={setUsageRange} label="历史用量时间范围" />
            </div>
          </div>
          {trafficLoading[usageTrafficRange] && !usageSeries ? (
            <div className="so-empty-box">加载用量数据…</div>
          ) : (
            <UsageBarChart points={usageSeries?.points ?? []} range={usageTrafficRange} />
          )}
        </section>

        <section className="so-card ui-card">
          <div className="so-card-head">
            <h2 className="so-card-title">
              端口流量
              <Tooltip title="统计 sing-box 各入站端口的代理流量（不含非代理主机流量）">
                <span className="so-card-info-icon" tabIndex={0} aria-label="端口流量口径说明">
                  <Info />
                </span>
              </Tooltip>
            </h2>
            <div className="so-card-actions">
              <RangeSwitch value={portRange} onChange={setPortRange} label="端口流量时间范围" />
            </div>
          </div>
          {trafficLoading[portTrafficRange] && !portSeries ? (
            <div className="so-empty-box">加载端口流量…</div>
          ) : sortedPorts.length === 0 ? (
            <div className="so-empty-box">暂无端口流量记录</div>
          ) : (
            <div className="so-port-table-wrap">
              <table className="so-port-table">
                <thead>
                  <tr>
                    <th scope="col">标签</th>
                    <th scope="col">协议</th>
                    <th scope="col" className="is-num">入站</th>
                    <th scope="col" className="is-num">出站</th>
                    <th scope="col" className="is-num">总和</th>
                  </tr>
                </thead>
                <tbody>
                  {sortedPorts.map((p) => {
                    const total = (p.upload || 0) + (p.download || 0)
                    const proto = PROTOCOL_LABELS[p.type.trim().toLowerCase()] || p.type
                    return (
                      <tr key={`${p.inbound_id}-${p.tag}`}>
                        <td className="sd-strong">{p.tag}</td>
                        <td><span className="ui-tag">{proto}</span></td>
                        <td className="is-num">{formatBytes(p.download)}</td>
                        <td className="is-num">{formatBytes(p.upload)}</td>
                        <td className="is-num is-strong">{formatBytes(total)}</td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}
        </section>
      </div>

      <NetworkSettingsModal
        open={netModalOpen}
        server={server}
        onCancel={() => setNetModalOpen(false)}
        onSaved={onServerUpdated}
      />

      <LatencyTargetsModal
        open={latModalOpen}
        serverId={server.id}
        targets={allTargets}
        onCancel={() => setLatModalOpen(false)}
        onSaved={() => setLatencyReloadKey((n) => n + 1)}
        onOpenGlobalSettings={() => navigate('/admin/settings?tab=latency')}
      />
    </div>
  )
}
