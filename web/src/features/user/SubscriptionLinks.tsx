import { useEffect, useRef, useState } from 'react'
import { Check, Copy, ExternalLink, QrCode } from 'lucide-react'
import { QRCodeSVG } from 'qrcode.react'
import { Alert, Button, Modal, Segmented, message } from '../../ui'
import { MODAL_SM } from '../../ui/modal'
import { copyToClipboard } from '../../util'
import singboxLogo from '../../assets/logo.svg'
import '../../styles/settings-user.css'

export const SUBSCRIPTION_PROFILE_NAME = 'SingBox Panel'

export type SubscriptionClientKind = 'surge' | 'clashmeta' | 'clashmeta-rules' | 'shadowrocket' | 'sing-box'
export type SubscriptionQrMode = 'url' | 'import'

type SubscriptionClient = {
  kind: SubscriptionClientKind
  label: string
  logoSrc: string
  target: string
  buildImportUrl?: (rawUrl: string) => string
}

function encodeBase64Utf8(value: string): string {
  const bytes = new TextEncoder().encode(value)
  let binary = ''
  for (const b of bytes) binary += String.fromCharCode(b)
  return btoa(binary)
}

export function buildSubscriptionUrl(baseUrl: string, target: string): string {
  const sep = baseUrl.includes('?') ? '&' : '?'
  return `${baseUrl}${sep}target=${target}`
}

const CLIENTS: SubscriptionClient[] = [
  {
    kind: 'surge',
    label: 'Surge',
    logoSrc: '/logos/surge.png?v=20260906-2',
    target: 'surge',
  },
  {
    kind: 'clashmeta',
    label: 'ClashMeta',
    logoSrc: '/logos/clashmeta.png?v=20260906-2',
    target: 'clash',
  },
  // Full mihomo config with the built-in 10 policy groups and routing rules.
  {
    kind: 'clashmeta-rules',
    label: 'ClashMeta 内置规则',
    logoSrc: '/logos/clashmeta.png?v=20260906-2',
    target: 'clash&preset=builtin',
    buildImportUrl: (rawUrl) =>
      `clash://install-config?url=${encodeURIComponent(rawUrl)}&name=${encodeURIComponent(SUBSCRIPTION_PROFILE_NAME)}`,
  },
  {
    kind: 'shadowrocket',
    label: 'Shadowrocket',
    logoSrc: '/logos/shadowrocket.png?v=20260906-2',
    target: 'shadowrocket',
    buildImportUrl: (rawUrl) =>
      `shadowrocket://add/sub://${encodeBase64Utf8(rawUrl)}?remark=${encodeURIComponent(SUBSCRIPTION_PROFILE_NAME)}`,
  },
  {
    kind: 'sing-box',
    label: 'sing-box',
    logoSrc: singboxLogo,
    target: 'sing-box',
    buildImportUrl: (rawUrl) =>
      `sing-box://import-remote-profile?url=${encodeURIComponent(rawUrl)}#${encodeURIComponent(SUBSCRIPTION_PROFILE_NAME)}`,
  },
]

const QR_MODE_OPTIONS: { label: string; value: SubscriptionQrMode }[] = [
  { label: '订阅链接', value: 'url' },
  { label: '客户端导入', value: 'import' },
]

export function SubscriptionLinks({ url, pending = false }: { url: string; pending?: boolean }) {
  const [activeKind, setActiveKind] = useState<SubscriptionClientKind | null>(null)
  const [mode, setMode] = useState<SubscriptionQrMode>('url')
  const [copied, setCopied] = useState(false)
  const copyTimer = useRef<ReturnType<typeof setTimeout>>()

  const resetCopyState = () => {
    clearTimeout(copyTimer.current)
    setCopied(false)
  }

  useEffect(() => () => clearTimeout(copyTimer.current), [])
  useEffect(() => {
    resetCopyState()
  }, [url])

  const activeClient = url && activeKind ? CLIENTS.find((c) => c.kind === activeKind) ?? null : null
  const rawUrl = activeClient ? buildSubscriptionUrl(url, activeClient.target) : ''
  const importUrl = activeClient?.buildImportUrl ? activeClient.buildImportUrl(rawUrl) : null
  const activeMode: SubscriptionQrMode = importUrl ? mode : 'url'
  const displayValue = activeMode === 'import' && importUrl ? importUrl : rawUrl

  const openClient = (kind: SubscriptionClientKind) => {
    setActiveKind(kind)
    setMode('url')
    resetCopyState()
  }

  const closeModal = () => {
    setActiveKind(null)
    resetCopyState()
  }

  const changeMode = (next: SubscriptionQrMode) => {
    setMode(next)
    resetCopyState()
  }

  const copyActiveValue = async () => {
    if (!activeClient || !displayValue) return
    try {
      await copyToClipboard(displayValue)
      setCopied(true)
      clearTimeout(copyTimer.current)
      copyTimer.current = setTimeout(() => setCopied(false), 1500)
      const kindText = activeMode === 'import' ? '导入链接' : '订阅链接'
      message.success(`已复制 ${activeClient.label} ${kindText}${pending ? '，请保存节点更改后再更新订阅' : ''}`)
    } catch {
      message.error('复制失败，请手动复制上方链接')
    }
  }

  const qrHint = !importUrl
    ? '扫码获取节点列表订阅链接，或复制下方链接填入客户端配置'
    : activeMode === 'import'
      ? '使用手机系统相机扫码，或点击下方「在客户端打开」直接导入'
      : '使用客户端内置扫码添加订阅，或复制下方链接手动导入'

  return (
    <>
      <div className="sub-clients">
        {CLIENTS.map((client) => (
          <button
            key={client.kind}
            type="button"
            className="sub-client"
            disabled={!url}
            onClick={() => openClient(client.kind)}
            aria-label={`查看 ${client.label} 订阅`}
          >
            <span className="sub-client-logo" aria-hidden="true">
              <img src={client.logoSrc} alt="" width={28} height={28} draggable={false} />
            </span>
            <span className="sub-client-name">{client.label}</span>
            <span className="sub-client-action" aria-hidden="true">
              <QrCode />
            </span>
          </button>
        ))}
      </div>

      <Modal
        open={!!activeClient}
        title={activeClient && (
          <span className="sub-modal-title">
            <span className="sub-modal-logo" aria-hidden="true">
              <img src={activeClient.logoSrc} alt="" width={20} height={20} draggable={false} />
            </span>
            <span>{activeClient.label}</span>
          </span>
        )}
        width={MODAL_SM}
        onCancel={closeModal}
        footer={activeClient && (
          <>
            <Button onClick={closeModal}>关闭</Button>
            {importUrl && (
              <Button
                href={importUrl}
                icon={<ExternalLink aria-hidden="true" />}
                className="ui-btn-default no-underline"
              >
                在客户端打开
              </Button>
            )}
            <Button
              type="primary"
              icon={copied ? <Check aria-hidden="true" /> : <Copy aria-hidden="true" />}
              onClick={() => void copyActiveValue()}
            >
              {copied ? '已复制' : activeMode === 'import' ? '复制导入链接' : '复制链接'}
            </Button>
          </>
        )}
      >
        {activeClient && (
          <div className="sub-detail">
            {pending && (
              <Alert
                type="warning"
                showIcon
                className="sub-pending-alert"
                message="当前有未保存的节点更改，请先保存后再扫码或更新订阅。"
              />
            )}
            {importUrl && (
              <div className="sub-qr-mode">
                <Segmented<SubscriptionQrMode>
                  aria-label="二维码内容格式"
                  value={activeMode}
                  onChange={changeMode}
                  options={QR_MODE_OPTIONS}
                />
              </div>
            )}
            <div className="sub-qr">
              <div className="sub-qr-box">
                <QRCodeSVG
                  value={displayValue}
                  size={200}
                  level="M"
                  role="img"
                  title={`${activeClient.label} ${activeMode === 'import' ? '客户端导入' : '订阅链接'}二维码`}
                />
              </div>
              <p className="sub-qr-hint">{qrHint}</p>
            </div>
            <div className="sub-link">
              <span className="sub-link-text mono">{displayValue}</span>
            </div>
          </div>
        )}
      </Modal>
    </>
  )
}
