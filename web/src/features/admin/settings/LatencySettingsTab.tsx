import { useCallback, useEffect, useState } from 'react'
import { Pencil, Plus, Trash2 } from 'lucide-react'
import { Button, Input, InputNumber, Modal, Popconfirm, Select, Switch, Table, message } from '../../../ui'
import { MODAL_MD } from '../../../ui/modal'
import {
  createLatencyTarget,
  deleteLatencyTarget,
  errMsg,
  isCanceledRequest,
  listLatencyTargets,
  updateLatencyTarget,
} from '../../../api'
import type { LatencyProbeType, LatencyTarget } from '../../../types'
import { RequestState } from '../../../components/RequestState'
import { Status } from '../../../ui/Page'
import '../../../styles/server-overview.css'

const PROBE_TYPE_OPTIONS: { value: LatencyProbeType; label: string }[] = [
  { value: 'tcping', label: 'TCPing（推荐，无需 root 权限）' },
  { value: 'icmp', label: 'ICMP Ping' },
]

const INTERVAL_OPTIONS = [
  { value: 30, label: '每 30 秒' },
  { value: 60, label: '每 1 分钟（推荐）' },
  { value: 120, label: '每 2 分钟' },
  { value: 300, label: '每 5 分钟' },
]

export function LatencySettingsTab({
  reloadSignal = 0,
}: {
  reloadSignal?: number
}) {
  const [targets, setTargets] = useState<LatencyTarget[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [modalOpen, setModalOpen] = useState(false)
  const [editing, setEditing] = useState<LatencyTarget | null>(null)

  const [name, setName] = useState('')
  const [probeType, setProbeType] = useState<LatencyProbeType>('tcping')
  const [host, setHost] = useState('')
  const [port, setPort] = useState<number>(80)
  const [intervalSeconds, setIntervalSeconds] = useState<number>(60)
  const [enabled, setEnabled] = useState(true)
  const [saving, setSaving] = useState(false)

  const load = useCallback(async (signal?: AbortSignal) => {
    setLoading(true)
    setError(null)
    try {
      const list = await listLatencyTargets(signal)
      if (!signal?.aborted) setTargets(list)
    } catch (e) {
      if (!isCanceledRequest(e) && !signal?.aborted) setError(errMsg(e))
    } finally {
      if (!signal?.aborted) setLoading(false)
    }
  }, [])

  useEffect(() => {
    const controller = new AbortController()
    void load(controller.signal)
    return () => controller.abort()
  }, [load, reloadSignal])

  const openCreate = () => {
    setEditing(null)
    setName('')
    setProbeType('tcping')
    setHost('')
    setPort(80)
    setIntervalSeconds(60)
    setEnabled(true)
    setModalOpen(true)
  }

  const openEdit = (t: LatencyTarget) => {
    setEditing(t)
    setName(t.name)
    setProbeType(t.type)
    setHost(t.host)
    setPort(t.port || 80)
    setIntervalSeconds(t.interval_seconds || 60)
    setEnabled(t.enabled)
    setModalOpen(true)
  }

  const handleSave = async () => {
    const trimmedName = name.trim()
    const trimmedHost = host.trim()
    if (!trimmedName) {
      message.error('请填写目标名称')
      return
    }
    if (!trimmedHost) {
      message.error('请填写目标地址（IP 或域名）')
      return
    }
    if (probeType === 'tcping' && (!port || port < 1 || port > 65535)) {
      message.error('TCPing 端口必须在 1–65535 之间')
      return
    }
    setSaving(true)
    try {
      const body = {
        name: trimmedName,
        type: probeType,
        host: trimmedHost,
        port: probeType === 'tcping' ? Math.round(port) : 0,
        interval_seconds: intervalSeconds,
        enabled,
      }
      if (editing) {
        await updateLatencyTarget(editing.id, body)
        message.success('延迟监测目标已更新')
      } else {
        await createLatencyTarget(body)
        message.success('延迟监测目标已添加')
      }
      setModalOpen(false)
      void load()
    } catch (e) {
      message.error(errMsg(e))
    } finally {
      setSaving(false)
    }
  }

  const handleToggleEnabled = async (t: LatencyTarget, nextEnabled: boolean) => {
    try {
      await updateLatencyTarget(t.id, {
        name: t.name,
        type: t.type,
        host: t.host,
        port: t.port,
        interval_seconds: t.interval_seconds,
        enabled: nextEnabled,
      })
      setTargets((prev) => prev.map((item) => (item.id === t.id ? { ...item, enabled: nextEnabled } : item)))
    } catch (e) {
      message.error(errMsg(e))
    }
  }

  const handleDelete = async (t: LatencyTarget) => {
    try {
      await deleteLatencyTarget(t.id)
      message.success(`已删除「${t.name}」`)
      setTargets((prev) => prev.filter((item) => item.id !== t.id))
    } catch (e) {
      message.error(errMsg(e))
    }
  }

  return (
    <RequestState loading={loading && targets.length === 0} error={error} hasData onRetry={() => void load()}>
      <div className="ui-card settings-card">
        <div className="settings-row">
          <div className="settings-row-main">
            <b>全局延迟监测目标</b>
            <span className="settings-row-meta">
              所有在线服务器默认探测以下目标；可在单台服务器概览页的「延迟监测」设置中按需关闭个别目标。
            </span>
          </div>
          <Button type="primary" icon={<Plus />} onClick={openCreate}>
            新增目标
          </Button>
        </div>

        <Table
          rowKey="id"
          scroll={{ x: 640 }}
          dataSource={targets}
          locale={{ emptyText: '暂无监测目标，点击右上角「新增目标」添加三网或自定义节点探针' }}
          columns={[
            {
              title: '名称',
              dataIndex: 'name',
              render: (v: string) => <span className="sd-strong">{v}</span>,
            },
            {
              title: '方式',
              dataIndex: 'type',
              width: 110,
              render: (v: LatencyProbeType) => <span className="ui-tag">{v === 'icmp' ? 'ICMP' : 'TCPing'}</span>,
            },
            {
              title: '目标地址',
              render: (_: unknown, t: LatencyTarget) => (
                <span className="mono">{t.type === 'tcping' ? `${t.host}:${t.port}` : t.host}</span>
              ),
            },
            {
              title: '频率',
              dataIndex: 'interval_seconds',
              width: 100,
              render: (v: number) => <span className="muted">每 {v || 60}s</span>,
            },
            {
              title: '状态',
              dataIndex: 'enabled',
              width: 110,
              render: (v: boolean, t: LatencyTarget) => (
                <span style={{ display: 'inline-flex', alignItems: 'center', gap: 8 }}>
                  <Switch
                    checked={v}
                    aria-label={`启用 ${t.name}`}
                    onChange={(checked) => void handleToggleEnabled(t, checked)}
                  />
                  <Status tone={v ? 'ok' : 'off'}>{v ? '启用' : '停用'}</Status>
                </span>
              ),
            },
            {
              title: '',
              width: 88,
              align: 'right' as const,
              render: (_: unknown, t: LatencyTarget) => (
                <span className="ui-row-actions">
                  <Button
                    size="small"
                    type="text"
                    icon={<Pencil />}
                    aria-label={`编辑 ${t.name}`}
                    onClick={() => openEdit(t)}
                  />
                  <Popconfirm
                    title={`删除监测目标「${t.name}」？`}
                    description="该目标的历史延迟记录也会一并清除。"
                    okText="删除"
                    cancelText="取消"
                    okButtonProps={{ danger: true }}
                    onConfirm={() => void handleDelete(t)}
                  >
                    <Button size="small" type="text" icon={<Trash2 />} aria-label={`删除 ${t.name}`} />
                  </Popconfirm>
                </span>
              ),
            },
          ]}
        />
      </div>

      <Modal
        open={modalOpen}
        width={MODAL_MD}
        title={editing ? '编辑延迟监测目标' : '新增延迟监测目标'}
        okText="保存"
        cancelText="取消"
        confirmLoading={saving}
        onOk={() => void handleSave()}
        onCancel={() => setModalOpen(false)}
      >
        <div className="so-modal-form">
          <div className="so-field">
            <label htmlFor="lt-name">目标名称</label>
            <Input
              id="lt-name"
              placeholder="例如：上海电信 / 上海移动 / 東京"
              maxLength={48}
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
          </div>

          <div className="so-modal-row">
            <div className="so-field">
              <label htmlFor="lt-type">探测方式</label>
              <Select
                id="lt-type"
                value={probeType}
                onChange={(v) => setProbeType(v as LatencyProbeType)}
                options={PROBE_TYPE_OPTIONS}
              />
            </div>

            <div className="so-field">
              <label htmlFor="lt-interval">探测频率</label>
              <Select
                id="lt-interval"
                value={intervalSeconds}
                onChange={(v) => setIntervalSeconds(Number(v))}
                options={INTERVAL_OPTIONS}
              />
            </div>
          </div>

          <div className={probeType === 'tcping' ? 'so-modal-row' : undefined}>
            <div className="so-field">
              <label htmlFor="lt-host">目标地址</label>
              <Input
                id="lt-host"
                placeholder="IP 或域名，例如 202.96.209.133"
                value={host}
                onChange={(e) => setHost(e.target.value)}
              />
            </div>

            {probeType === 'tcping' && (
              <div className="so-field">
                <label htmlFor="lt-port">TCP 端口</label>
                <InputNumber
                  id="lt-port"
                  min={1}
                  max={65535}
                  precision={0}
                  value={port}
                  onChange={(v) => setPort(typeof v === 'number' ? v : 80)}
                />
              </div>
            )}
          </div>

          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', paddingTop: 4 }}>
            <span style={{ fontSize: 13 }}>全局启用此监测目标</span>
            <Switch checked={enabled} aria-label="全局启用此监测目标" onChange={setEnabled} />
          </div>
        </div>
      </Modal>
    </RequestState>
  )
}
