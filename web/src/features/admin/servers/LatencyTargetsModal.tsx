import { useEffect, useState } from 'react'
import { Button, Modal, Switch, message } from '../../../ui'
import { MODAL_MD } from '../../../ui/modal'
import { errMsg, updateServerLatencyTargets } from '../../../api'
import type { LatencyTargetSeries } from '../../../types'

export function LatencyTargetsModal({
  open,
  serverId,
  targets,
  onCancel,
  onSaved,
  onOpenGlobalSettings,
}: {
  open: boolean
  serverId: number
  targets: LatencyTargetSeries[]
  onCancel: () => void
  onSaved: () => void
  onOpenGlobalSettings: () => void
}) {
  const [disabledIds, setDisabledIds] = useState<Set<number>>(new Set())
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    if (!open) return
    const next = new Set<number>()
    for (const t of targets) {
      if (!t.server_enabled) next.add(t.id)
    }
    setDisabledIds(next)
  }, [open, targets])

  const toggleTarget = (id: number, enabled: boolean) => {
    setDisabledIds((prev) => {
      const next = new Set(prev)
      if (enabled) next.delete(id)
      else next.add(id)
      return next
    })
  }

  const handleSave = async () => {
    setSaving(true)
    try {
      await updateServerLatencyTargets(serverId, Array.from(disabledIds))
      message.success('节点延迟监测目标已更新')
      onSaved()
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
      title="节点延迟监测目标"
      okText="保存"
      cancelText="取消"
      confirmLoading={saving}
      onOk={() => void handleSave()}
      onCancel={onCancel}
    >
      <div className="so-modal-form">
        <span className="so-field-hint">
          控制该服务器需要探测哪些全局目标。新增或编辑目标请前往全局设置。
        </span>

        {targets.length === 0 ? (
          <div className="so-empty-box" style={{ minHeight: 110 }}>
            <span>尚未配置全局延迟监测目标</span>
          </div>
        ) : (
          <div className="so-target-list">
            {targets.map((t) => {
              const enabled = !disabledIds.has(t.id)
              const addr = t.type === 'tcping' ? `${t.host}:${t.port}` : t.host
              return (
                <div className="so-target-row" key={t.id}>
                  <div className="so-target-meta">
                    <span className="so-target-name">{t.name}</span>
                    <span className="so-target-addr mono">
                      {t.type.toUpperCase()} · {addr} · 每 {t.interval_seconds}s
                    </span>
                  </div>
                  <Switch
                    checked={enabled}
                    aria-label={`在本机启用 ${t.name}`}
                    onChange={(checked) => toggleTarget(t.id, checked)}
                  />
                </div>
              )
            })}
          </div>
        )}

        <div style={{ display: 'flex', justifyContent: 'flex-start' }}>
          <Button
            onClick={() => {
              onCancel()
              onOpenGlobalSettings()
            }}
          >
            管理全局监测目标
          </Button>
        </div>
      </div>
    </Modal>
  )
}
