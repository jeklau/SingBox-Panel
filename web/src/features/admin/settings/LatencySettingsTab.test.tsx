import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  createLatencyTarget,
  deleteLatencyTarget,
  listLatencyTargets,
  updateLatencyTarget,
} from '../../../api'
import type { LatencyTarget } from '../../../types'
import { LatencySettingsTab } from './LatencySettingsTab'

vi.mock('../../../api', async (importOriginal) => ({
  ...await importOriginal<typeof import('../../../api')>(),
  listLatencyTargets: vi.fn(),
  createLatencyTarget: vi.fn(),
  updateLatencyTarget: vi.fn(),
  deleteLatencyTarget: vi.fn(),
}))

const sampleTarget: LatencyTarget = {
  id: 1,
  name: '上海电信',
  type: 'tcping',
  host: '202.96.209.133',
  port: 53,
  interval_seconds: 60,
  enabled: true,
  sort_order: 0,
}

beforeEach(() => {
  vi.resetAllMocks()
  vi.mocked(listLatencyTargets).mockResolvedValue([sampleTarget])
  vi.mocked(createLatencyTarget).mockResolvedValue({ ...sampleTarget, id: 2, name: '上海联通' })
  vi.mocked(updateLatencyTarget).mockResolvedValue(sampleTarget)
  vi.mocked(deleteLatencyTarget).mockResolvedValue({ ok: true })
})

afterEach(() => {
  cleanup()
})

describe('LatencySettingsTab', () => {
  it('lists global targets and creates a new tcping target', async () => {
    render(<LatencySettingsTab />)

    await screen.findByText('上海电信')
    expect(screen.getByText('202.96.209.133:53')).toBeTruthy()

    fireEvent.click(screen.getByRole('button', { name: '新增目标' }))
    fireEvent.change(screen.getByLabelText('目标名称'), { target: { value: '上海联通' } })
    fireEvent.change(screen.getByLabelText('目标地址'), { target: { value: '210.22.70.3' } })
    fireEvent.click(screen.getByRole('button', { name: '保存' }))

    await waitFor(() =>
      expect(createLatencyTarget).toHaveBeenCalledWith(
        expect.objectContaining({
          name: '上海联通',
          type: 'tcping',
          host: '210.22.70.3',
          port: 80,
          interval_seconds: 60,
          enabled: true,
        }),
      ),
    )
  })

  it('toggles target enabled state', async () => {
    render(<LatencySettingsTab />)
    await screen.findByText('上海电信')
    fireEvent.click(screen.getByRole('switch', { name: '启用 上海电信' }))
    await waitFor(() =>
      expect(updateLatencyTarget).toHaveBeenCalledWith(
        1,
        expect.objectContaining({ enabled: false }),
      ),
    )
  })
})
