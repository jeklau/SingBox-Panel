import { useEffect, useState } from 'react'
import { Button, InputNumber, Modal, Select, message } from '../../../ui'
import { MODAL_MD } from '../../../ui/modal'
import { errMsg, updateServerNetworkConfig } from '../../../api'
import type { NICBillingMode, Server } from '../../../types'

const GB = 1024 ** 3
const TB = 1024 ** 4

const BILLING_OPTIONS: { value: NICBillingMode; label: string }[] = [
  { value: 'both', label: '双向（上传 + 下载）' },
  { value: 'tx', label: '仅出站（上传）' },
  { value: 'rx', label: '仅入站（下载）' },
  { value: 'max', label: '单向取大（取上传/下载较大值）' },
]

function splitQuota(bytes: number | undefined): { value: number | null; unit: 'GB' | 'TB' } {
  if (!bytes || bytes <= 0) return { value: null, unit: 'GB' }
  if (bytes >= TB && bytes % (TB / 10) === 0) {
    return { value: Number((bytes / TB).toFixed(2)), unit: 'TB' }
  }
  return { value: Number((bytes / GB).toFixed(2)), unit: 'GB' }
}

export function NetworkSettingsModal({
  open,
  server,
  onCancel,
  onSaved,
}: {
  open: boolean
  server: Server
  onCancel: () => void
  onSaved: (next: Server) => void
}) {
  const [nicInterface, setNicInterface] = useState('')
  const [quotaValue, setQuotaValue] = useState<number | null>(null)
  const [quotaUnit, setQuotaUnit] = useState<'GB' | 'TB'>('GB')
  const [resetDay, setResetDay] = useState<number>(1)
  const [billingMode, setBillingMode] = useState<NICBillingMode>('both')
  const [offsetTxGB, setOffsetTxGB] = useState<number | null>(null)
  const [offsetRxGB, setOffsetRxGB] = useState<number | null>(null)
  const [resetOffset, setResetOffset] = useState(false)
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    if (!open) return
    setNicInterface(server.nic_interface || '')
    const q = splitQuota(server.nic_traffic_quota)
    setQuotaValue(q.value)
    setQuotaUnit(q.unit)
    setResetDay(server.traffic_reset_day || 1)
    setBillingMode((server.nic_billing_mode as NICBillingMode) || 'both')
    const sameCycle =
      Boolean(server.nic_offset_cycle_start) &&
      Boolean(server.nic_cycle_start) &&
      new Date(server.nic_offset_cycle_start!).getTime() === new Date(server.nic_cycle_start!).getTime()
    setOffsetTxGB(sameCycle && server.nic_offset_tx ? Number((server.nic_offset_tx / GB).toFixed(2)) : null)
    setOffsetRxGB(sameCycle && server.nic_offset_rx ? Number((server.nic_offset_rx / GB).toFixed(2)) : null)
    setResetOffset(false)
  }, [open, server])

  const detectedDefault = server.default_interface || server.nic_active_interface || ''
  const ifaceList = Array.from(
    new Set([
      ...(server.network_interfaces ?? []),
      ...(server.nic_interface ? [server.nic_interface] : []),
      ...(detectedDefault ? [detectedDefault] : []),
    ]),
  ).filter(Boolean)

  const ifaceOptions = [
    { value: '__auto__', label: detectedDefault ? `自动检测（默认 ${detectedDefault}）` : '自动检测（默认路由网卡）' },
    ...ifaceList.map((name) => ({ value: name, label: name })),
  ]

  const handleSave = async () => {
    setSaving(true)
    try {
      const quotaBytes =
        quotaValue && quotaValue > 0
          ? Math.round(quotaValue * (quotaUnit === 'TB' ? TB : GB))
          : 0
      const payload: Parameters<typeof updateServerNetworkConfig>[1] = {
        nic_interface: nicInterface,
        nic_traffic_quota: quotaBytes,
        traffic_reset_day: Math.min(31, Math.max(1, Math.round(resetDay || 1))),
        nic_billing_mode: billingMode,
      }
      if (resetOffset) {
        payload.reset_offset = true
      } else if (offsetTxGB !== null || offsetRxGB !== null) {
        payload.nic_offset_tx = Math.max(0, Math.round((offsetTxGB || 0) * GB))
        payload.nic_offset_rx = Math.max(0, Math.round((offsetRxGB || 0) * GB))
      }
      const updated = await updateServerNetworkConfig(server.id, payload)
      message.success('网络与流量设置已保存')
      onSaved(updated)
      onCancel()
    } catch (error) {
      message.error(errMsg(error))
    } finally {
      setSaving(false)
    }
  }

  return (
    <Modal
      open={open}
      width={MODAL_MD}
      title="网络与流量设置"
      okText="保存"
      cancelText="取消"
      confirmLoading={saving}
      onOk={() => void handleSave()}
      onCancel={onCancel}
    >
      <div className="so-modal-form">
        <div className="so-field">
          <label htmlFor="so-nic-select">监听网卡</label>
          <Select
            id="so-nic-select"
            value={nicInterface || '__auto__'}
            onChange={(v) => setNicInterface(v === '__auto__' ? '' : String(v))}
            options={ifaceOptions}
          />
          <span className="so-field-hint">统计主机整机网络速率与当月流量配额，独立于 sing-box 代理端口统计。</span>
        </div>

        <div className="so-modal-row">
          <div className="so-field">
            <label htmlFor="so-quota-input">月流量上限</label>
            <div className="so-quota-group">
              <InputNumber
                id="so-quota-input"
                min={0}
                step={10}
                placeholder="不限"
                value={quotaValue}
                onChange={(v) => setQuotaValue(typeof v === 'number' ? v : null)}
              />
              <Select
                aria-label="流量单位"
                value={quotaUnit}
                onChange={(v) => setQuotaUnit(v as 'GB' | 'TB')}
                options={[
                  { value: 'GB', label: 'GB' },
                  { value: 'TB', label: 'TB' },
                ]}
              />
            </div>
            <span className="so-field-hint">留空或填 0 表示不限，超限仅做页面预警提醒。</span>
          </div>

          <div className="so-field">
            <label htmlFor="so-reset-day">每月重置日（UTC）</label>
            <InputNumber
              id="so-reset-day"
              min={1}
              max={31}
              precision={0}
              value={resetDay}
              onChange={(v) => setResetDay(typeof v === 'number' ? v : 1)}
            />
            <span className="so-field-hint">同步作用于服务器流量统计重置周期（1–31 日）。</span>
          </div>
        </div>

        <div className="so-field">
          <label htmlFor="so-billing-mode">统计方式</label>
          <Select
            id="so-billing-mode"
            value={billingMode}
            onChange={(v) => setBillingMode(v as NICBillingMode)}
            options={BILLING_OPTIONS}
          />
        </div>

        <div className="so-modal-row">
          <div className="so-field">
            <label htmlFor="so-offset-tx">当月出站校准偏移（GB）</label>
            <InputNumber
              id="so-offset-tx"
              min={0}
              step={1}
              placeholder="0"
              value={resetOffset ? 0 : offsetTxGB}
              onChange={(v) => {
                setResetOffset(false)
                setOffsetTxGB(typeof v === 'number' ? v : null)
              }}
            />
          </div>
          <div className="so-field">
            <label htmlFor="so-offset-rx">当月入站校准偏移（GB）</label>
            <InputNumber
              id="so-offset-rx"
              min={0}
              step={1}
              placeholder="0"
              value={resetOffset ? 0 : offsetRxGB}
              onChange={(v) => {
                setResetOffset(false)
                setOffsetRxGB(typeof v === 'number' ? v : null)
              }}
            />
          </div>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12 }}>
          <span className="so-field-hint">用于月中接入面板时补录已用流量，到达下次重置日后自动清零。</span>
          <Button
            size="small"
            type="text"
            onClick={() => {
              setResetOffset(true)
              setOffsetTxGB(0)
              setOffsetRxGB(0)
            }}
          >
            清空校准
          </Button>
        </div>
      </div>
    </Modal>
  )
}
