import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { TooltipProvider } from '../../../components/ui/tooltip'
import { getServerLatency, getServerTraffic, updateServerNetworkConfig } from '../../../api'
import type { SSEMessage } from '../../../useSSE'
import type { Server, ServerLatencySeries, TrafficSeries } from '../../../types'
import { ServerOverviewTab } from './ServerOverviewTab'

let sseHandler: ((msg: SSEMessage) => void) | null = null

vi.mock('../../../api', async (importOriginal) => ({
  ...await importOriginal<typeof import('../../../api')>(),
  getServerLatency: vi.fn(),
  getServerTraffic: vi.fn(),
  updateServerNetworkConfig: vi.fn(),
  updateServerLatencyTargets: vi.fn(),
}))

vi.mock('../../../useSSE', () => ({
  useSSE: (_url: string, _enabled: boolean, onMsg: (msg: SSEMessage) => void) => {
    sseHandler = onMsg
    return { connected: true }
  },
}))

const richServer: Server = {
  id: 1,
  name: 'PCCW',
  address: 'hkpccw.example.com',
  remark: '',
  region: 'HK',
  online: true,
  last_seen: '2026-12-22T03:00:00Z',
  hostname: 'pccw-hk',
  os: 'Alpine Linux v3.24',
  arch: 'amd64',
  kernel: '6.8.0-124-generic',
  public_ip: '58.152.228.189',
  public_ipv6: '',
  cpu_model: 'Intel(R) N100',
  cpu_cores: 1,
  virtualization: 'KVM',
  network_interfaces: ['eth0', 'ens3'],
  default_interface: 'eth0',
  agent_version: 'v1.2.0',
  singbox_installed: true,
  singbox_version: '1.14.10',
  singbox_active: true,
  uptime: 11 * 86400 + 21 * 3600,
  load1: 0.05,
  mem_used: 33 * 1024 * 1024,
  mem_total: 128 * 1024 * 1024,
  host_metrics_available: true,
  cpu_percent: 2.0,
  swap_used: 0,
  swap_total: 0,
  disk_used: 96 * 1024 * 1024,
  disk_total: 1024 * 1024 * 1024,
  singbox_uptime: 4 * 86400 + 3600,
  nic_active_interface: 'eth0',
  nic_rx_rate: 66,
  nic_tx_rate: 403,
  nic_cycle_rx: 642 * 1024 * 1024,
  nic_cycle_tx: 930 * 1024 * 1024,
  nic_cycle_used: 1572 * 1024 * 1024,
  nic_cycle_start: '2026-12-01T00:00:00Z',
  nic_cycle_next_reset: '2027-01-01T00:00:00Z',
  nic_interface: '',
  nic_traffic_quota: 0,
  nic_billing_mode: 'both',
  final_outbound: 'direct',
  traffic_reset_day: 1,
  config_mode: 'managed',
  agent_url: 'https://panel.example.com',
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-12-22T03:00:00Z',
}

const sampleLatency: ServerLatencySeries = {
  range: '1d',
  step_seconds: 600,
  start: '2026-12-21T03:00:00Z',
  end: '2026-12-22T03:00:00Z',
  targets: [
    {
      id: 1,
      name: '上海移动',
      type: 'tcping',
      host: '1.2.3.4',
      port: 80,
      interval_seconds: 60,
      enabled: true,
      server_enabled: true,
      latest_ms: 250,
      avg_ms: 248,
      loss_rate: 0.2,
      points: [
        { time: '2026-12-22T02:00:00Z', avg_ms: 245, loss_rate: 0, total: 10, success: 10 },
        { time: '2026-12-22T02:10:00Z', avg_ms: 250, loss_rate: 0.2, total: 10, success: 9 },
      ],
    },
  ],
}

const sampleTraffic: TrafficSeries = {
  available: true,
  range: '24h',
  step_seconds: 3600,
  traffic_reset_day: 1,
  updated_at: '2026-12-22T03:00:00Z',
  upload: 210 * 1024,
  download: 540 * 1024,
  upload_rate: 0,
  download_rate: 0,
  tcp_connections: 2,
  udp_connections: 0,
  points: [
    { time: '2026-12-22T01:00:00Z', upload: 100 * 1024, download: 200 * 1024, upload_rate: 0, download_rate: 0, tcp_connections: 1, udp_connections: 0 },
    { time: '2026-12-22T02:00:00Z', upload: 110 * 1024, download: 340 * 1024, upload_rate: 0, download_rate: 0, tcp_connections: 1, udp_connections: 0 },
  ],
  ports: [
    { inbound_id: 1, tag: 'SS', port: 10080, type: 'shadowsocks', upload: 210 * 1024, download: 540 * 1024, points: [] },
  ],
}

beforeEach(() => {
  vi.resetAllMocks()
  sseHandler = null
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.mocked(getServerLatency).mockResolvedValue(sampleLatency)
  vi.mocked(getServerTraffic).mockResolvedValue(sampleTraffic)
  vi.mocked(updateServerNetworkConfig).mockResolvedValue(richServer)
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderOverview(server: Server, onServerUpdated = vi.fn()) {
  return render(
    <MemoryRouter>
      <TooltipProvider>
        <ServerOverviewTab
          server={server}
          busy=""
          onEditConfig={vi.fn()}
          onRestart={vi.fn()}
          onInstallSingbox={vi.fn()}
          onServerUpdated={onServerUpdated}
        />
      </TooltipProvider>
    </MemoryRouter>,
  )
}

describe('ServerOverviewTab', () => {
  it('renders host KPIs, specs, NIC billing, node info, latency chart, and port traffic', async () => {
    renderOverview(richServer)

    expect(screen.getByText('2.0%')).toBeTruthy()
    expect(screen.getByText('1 vCPU')).toBeTruthy()
    expect(screen.getByText('未启用')).toBeTruthy()
    expect(screen.getByText('Intel(R) N100 (1 核)')).toBeTruthy()
    expect(screen.getByText('Alpine Linux v3.24')).toBeTruthy()
    expect(screen.getByText('KVM')).toBeTruthy()
    expect(screen.getByText('eth0')).toBeTruthy()
    expect(screen.getByText('双向')).toBeTruthy()
    expect(screen.getByText('1.14.10')).toBeTruthy()
    expect(screen.getByText('58.152.228.189')).toBeTruthy()

    await screen.findByText('上海移动')
    expect(screen.getByText('250 ms')).toBeTruthy()
    expect(screen.getByText('0.2%')).toBeTruthy()

    await screen.findByText('SS')
    expect(screen.getByText('shadowsocks')).toBeTruthy()
  })

  it('updates live CPU and NIC rates from SSE host events', async () => {
    renderOverview(richServer)
    expect(sseHandler).toBeTruthy()

    act(() => {
      sseHandler!({
        kind: 'host',
        ts: Date.now(),
        data: {
          ts: Math.floor(Date.now() / 1000),
          cpu_percent: 42.5,
          load1: 0.88,
          mem_used: 64 * 1024 * 1024,
          mem_total: 128 * 1024 * 1024,
          swap_used: 0,
          swap_total: 0,
          disk_used: 128 * 1024 * 1024,
          disk_total: 1024 * 1024 * 1024,
          uptime: 12 * 86400,
          singbox_uptime: 5 * 86400,
          singbox_active: true,
          nic_interface: 'eth0',
          nic_rx_rate: 2048,
          nic_tx_rate: 4096,
        },
      })
    })

    expect(screen.getByText('42.5%')).toBeTruthy()
    expect(screen.getByText('负载 0.88')).toBeTruthy()
    expect(screen.getByText('↑ 4.00 KB/s')).toBeTruthy()
    expect(screen.getByText('↓ 2.00 KB/s')).toBeTruthy()
  })

  it('degrades gracefully for older agents without extended host metrics', async () => {
    vi.mocked(getServerLatency).mockResolvedValue({ ...sampleLatency, targets: [] })
    const legacy: Server = {
      ...richServer,
      host_metrics_available: false,
      cpu_percent: undefined,
      cpu_model: '',
      cpu_cores: 0,
      virtualization: '',
      disk_total: 0,
      singbox_uptime: 0,
    }
    renderOverview(legacy)
    expect(screen.queryByText('未启用')).toBeNull()
    await screen.findByText('尚未配置延迟监测目标')
  })

  it('opens network settings modal and saves updated configuration', async () => {
    const onUpdated = vi.fn()
    renderOverview(richServer, onUpdated)

    fireEvent.click(screen.getByRole('button', { name: '网络与流量设置' }))
    await screen.findByText('网络与流量设置')
    fireEvent.click(screen.getByRole('button', { name: '保存' }))

    await waitFor(() => expect(updateServerNetworkConfig).toHaveBeenCalledWith(1, expect.objectContaining({
      nic_billing_mode: 'both',
      traffic_reset_day: 1,
    })))
    expect(onUpdated).toHaveBeenCalledWith(richServer)
  })
})
