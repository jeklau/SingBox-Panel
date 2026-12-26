import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { SubscriptionLinks, SUBSCRIPTION_PROFILE_NAME } from './SubscriptionLinks'
import { copyToClipboard } from '../../util'

vi.mock('../../util', async (importOriginal) => ({
  ...await importOriginal<typeof import('../../util')>(),
  copyToClipboard: vi.fn(),
}))

const BASE_URL = 'https://panel.example/sub/token-123'

beforeEach(() => {
  vi.clearAllMocks()
  vi.mocked(copyToClipboard).mockResolvedValue(undefined)
})

afterEach(() => {
  cleanup()
})

describe('SubscriptionLinks', () => {
  it('renders all 5 client cards including sing-box and disables them when url is empty', () => {
    const { rerender } = render(<SubscriptionLinks url="" />)
    const labels = ['Surge', 'ClashMeta', 'ClashMeta 内置规则', 'Shadowrocket', 'sing-box']
    for (const label of labels) {
      const button = screen.getByRole('button', { name: `查看 ${label} 订阅` }) as HTMLButtonElement
      expect(button.disabled).toBe(true)
      const logo = button.querySelector('img')!
      expect(logo.getAttribute('width')).toBe('28')
      expect(logo.getAttribute('height')).toBe('28')
      expect(logo.draggable).toBe(false)
    }

    rerender(<SubscriptionLinks url={BASE_URL} />)
    for (const label of labels) {
      expect((screen.getByRole('button', { name: `查看 ${label} 订阅` }) as HTMLButtonElement).disabled).toBe(false)
    }
  })

  it.each([
    ['Surge', 'surge'],
    ['ClashMeta', 'clash'],
  ])('opens raw-only QR modal for node-list client %s without import switch or open-in-app action', async (label, target) => {
    render(<SubscriptionLinks url={BASE_URL} />)
    fireEvent.click(screen.getByRole('button', { name: `查看 ${label} 订阅` }))

    const dialog = screen.getByRole('dialog', { name: label })
    const expectedUrl = `${BASE_URL}?target=${target}`

    expect(within(dialog).getByRole('img', { name: `${label} 订阅链接二维码` })).toBeTruthy()
    expect(within(dialog).getByText(expectedUrl)).toBeTruthy()
    expect(within(dialog).queryByRole('group', { name: '二维码内容格式' })).toBeNull()
    expect(within(dialog).queryByRole('link', { name: '在客户端打开' })).toBeNull()

    fireEvent.click(within(dialog).getByRole('button', { name: '复制链接' }))
    await waitFor(() => expect(copyToClipboard).toHaveBeenCalledWith(expectedUrl))

    fireEvent.click(within(dialog.querySelector('footer')!).getByRole('button', { name: '关闭' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
  })

  it.each([
    [
      'ClashMeta 内置规则',
      'clash&preset=builtin',
      (raw: string) => `clash://install-config?url=${encodeURIComponent(raw)}&name=${encodeURIComponent(SUBSCRIPTION_PROFILE_NAME)}`,
    ],
    [
      'Shadowrocket',
      'shadowrocket',
      (raw: string) => `shadowrocket://add/sub://${btoa(raw)}?remark=${encodeURIComponent(SUBSCRIPTION_PROFILE_NAME)}`,
    ],
    [
      'sing-box',
      'sing-box',
      (raw: string) => `sing-box://import-remote-profile?url=${encodeURIComponent(raw)}#${encodeURIComponent(SUBSCRIPTION_PROFILE_NAME)}`,
    ],
  ])('supports default raw URL, import scheme switch, and open-in-client link for %s', async (label, target, expectedImport) => {
    render(<SubscriptionLinks url={BASE_URL} />)
    fireEvent.click(screen.getByRole('button', { name: `查看 ${label} 订阅` }))

    const dialog = screen.getByRole('dialog', { name: label })
    const rawUrl = `${BASE_URL}?target=${target}`
    const importUrl = expectedImport(rawUrl)

    // Defaults to raw HTTPS URL while exposing the direct open-in-client action.
    expect(within(dialog).getByRole('img', { name: `${label} 订阅链接二维码` })).toBeTruthy()
    expect(within(dialog).getByText(rawUrl)).toBeTruthy()
    const openLink = within(dialog).getByRole('link', { name: '在客户端打开' })
    expect(openLink.getAttribute('href')).toBe(importUrl)

    fireEvent.click(within(dialog).getByRole('button', { name: '复制链接' }))
    await waitFor(() => expect(copyToClipboard).toHaveBeenLastCalledWith(rawUrl))

    // Switching to 客户端导入 updates the QR code, preview text, and copy action together.
    fireEvent.click(within(dialog).getByRole('radio', { name: '客户端导入' }))
    expect(within(dialog).getByRole('img', { name: `${label} 客户端导入二维码` })).toBeTruthy()
    expect(within(dialog).getByText(importUrl)).toBeTruthy()

    fireEvent.click(within(dialog).getByRole('button', { name: '复制导入链接' }))
    await waitFor(() => expect(copyToClipboard).toHaveBeenLastCalledWith(importUrl))

    // Reopening resets mode back to default 订阅链接.
    fireEvent.click(within(dialog.querySelector('footer')!).getByRole('button', { name: '关闭' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    fireEvent.click(screen.getByRole('button', { name: `查看 ${label} 订阅` }))
    const reopened = screen.getByRole('dialog', { name: label })
    expect(within(reopened).getByText(rawUrl)).toBeTruthy()
  })

  it('shows pending unsaved-changes notice and stays synced when url updates', () => {
    const { rerender } = render(<SubscriptionLinks url={BASE_URL} pending />)
    fireEvent.click(screen.getByRole('button', { name: '查看 sing-box 订阅' }))

    const dialog = screen.getByRole('dialog', { name: 'sing-box' })
    expect(within(dialog).getByRole('alert').textContent).toContain('未保存的节点更改')
    expect(within(dialog).getByText(`${BASE_URL}?target=sing-box`)).toBeTruthy()

    const rotated = 'https://panel.example/sub/rotated-456'
    rerender(<SubscriptionLinks url={rotated} pending={false} />)
    expect(within(dialog).queryByRole('alert')).toBeNull()
    expect(within(dialog).getByText(`${rotated}?target=sing-box`)).toBeTruthy()
    expect(within(dialog).getByRole('link', { name: '在客户端打开' }).getAttribute('href')).toBe(
      `sing-box://import-remote-profile?url=${encodeURIComponent(`${rotated}?target=sing-box`)}#${encodeURIComponent(SUBSCRIPTION_PROFILE_NAME)}`,
    )
  })

  it('keeps the modal open and copy button retryable when clipboard write fails', async () => {
    vi.mocked(copyToClipboard).mockRejectedValueOnce(new Error('denied'))
    render(<SubscriptionLinks url={BASE_URL} />)
    fireEvent.click(screen.getByRole('button', { name: '查看 Surge 订阅' }))

    const dialog = screen.getByRole('dialog', { name: 'Surge' })
    const copyButton = within(dialog).getByRole('button', { name: '复制链接' }) as HTMLButtonElement
    fireEvent.click(copyButton)

    await waitFor(() => expect(copyToClipboard).toHaveBeenCalledTimes(1))
    expect(copyButton.disabled).toBe(false)
    expect(within(dialog).getByText(`${BASE_URL}?target=surge`)).toBeTruthy()
  })
})
