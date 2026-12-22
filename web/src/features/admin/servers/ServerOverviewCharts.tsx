import { memo, useEffect, useMemo, useRef, useState } from 'react'
import type { LatencyRange, LatencyTargetSeries, TrafficPoint, TrafficRange } from '../../../types'
import { formatBytes } from '../../../util'

// Low-saturation, WCAG-friendly series palette used strictly to distinguish
// multiple probe lines on the latency monitoring chart.
const LATENCY_COLORS = [
  '#3b82f6', // muted blue
  '#10b981', // muted emerald
  '#f59e0b', // muted amber
  '#8b5cf6', // muted violet
  '#ec4899', // muted rose
  '#06b6d4', // muted cyan
]

export function latencySeriesColor(index: number): string {
  return LATENCY_COLORS[index % LATENCY_COLORS.length]
}

function useElementWidth(ref: React.RefObject<HTMLDivElement | null>, fallback = 480): number {
  const [width, setWidth] = useState(fallback)
  useEffect(() => {
    const el = ref.current
    if (!el || typeof ResizeObserver === 'undefined') return
    const update = () => {
      const next = Math.round(el.getBoundingClientRect().width)
      if (next > 120) setWidth(next)
    }
    update()
    const ro = new ResizeObserver(update)
    ro.observe(el)
    return () => ro.disconnect()
  }, [ref])
  return width
}

function formatAxisTime(iso: string, range: LatencyRange | TrafficRange): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  if (range === '1d' || range === '24h') {
    return d.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false })
  }
  return d.toLocaleDateString('zh-CN', { month: '2-digit', day: '2-digit' })
}

function formatTooltipTime(iso: string, range: LatencyRange | TrafficRange): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  if (range === '1d' || range === '24h') {
    return d.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false })
  }
  return d.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false })
}

function axisBytesShort(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '0 B'
  if (n < 1024) return `${Math.round(n)} B`
  const units = ['KB', 'MB', 'GB', 'TB', 'PB']
  let v = n / 1024
  let u = 0
  while (v >= 1024 && u < units.length - 1) {
    v /= 1024
    u += 1
  }
  return `${v < 10 ? v.toFixed(1) : Math.round(v)} ${units[u]}`
}

// ---------- Multi-line Latency Chart ----------

export const LatencyChart = memo(function LatencyChart({
  targets,
  hiddenIds,
  range,
}: {
  targets: LatencyTargetSeries[]
  hiddenIds: Set<number>
  range: LatencyRange
}) {
  const containerRef = useRef<HTMLDivElement>(null)
  const width = useElementWidth(containerRef, 480)
  const [hoverIdx, setHoverIdx] = useState<number | null>(null)

  const height = 196
  const padL = 48
  const padR = 14
  const padT = 12
  const padB = 26
  const plotW = Math.max(80, width - padL - padR)
  const plotH = height - padT - padB

  const visibleSeries = useMemo(
    () => targets.map((t, i) => ({ target: t, color: latencySeriesColor(i) })).filter((s) => !hiddenIds.has(s.target.id)),
    [targets, hiddenIds],
  )

  const { timestamps, maxY, yTicks, xTicks } = useMemo(() => {
    const timeSet = new Set<string>()
    let maxVal = 0
    for (const s of visibleSeries) {
      for (const p of s.target.points) {
        timeSet.add(p.time)
        if (p.avg_ms !== null && p.avg_ms > maxVal) maxVal = p.avg_ms
      }
    }
    const ts = Array.from(timeSet).sort((a, b) => new Date(a).getTime() - new Date(b).getTime())
    const niceMax = maxVal <= 0 ? 100 : Math.ceil((maxVal * 1.15) / 10) * 10
    const ticksY = [0, 1, 2, 3].map((i) => Math.round((niceMax * i) / 3))
    const tickCountX = width < 380 ? 4 : 5
    const ticksX: number[] = []
    if (ts.length > 0) {
      if (ts.length <= tickCountX) {
        for (let i = 0; i < ts.length; i++) ticksX.push(i)
      } else {
        for (let i = 0; i < tickCountX; i++) {
          ticksX.push(Math.round((i * (ts.length - 1)) / (tickCountX - 1)))
        }
      }
    }
    return { timestamps: ts, maxY: niceMax, yTicks: ticksY, xTicks: ticksX }
  }, [visibleSeries, width])

  const pointMaps = useMemo(() => {
    return visibleSeries.map((s) => {
      const m = new Map<string, { avg_ms: number | null; loss_rate: number }>()
      for (const p of s.target.points) m.set(p.time, { avg_ms: p.avg_ms, loss_rate: p.loss_rate })
      return m
    })
  }, [visibleSeries])

  if (timestamps.length === 0) {
    return <div className="so-empty-box">暂无探测样本，等待 Agent 上报数据</div>
  }

  const xAt = (idx: number) =>
    timestamps.length <= 1 ? padL + plotW / 2 : padL + (idx / (timestamps.length - 1)) * plotW
  const yAt = (ms: number) => padT + plotH - (Math.max(0, Math.min(ms, maxY)) / maxY) * plotH

  const handleMove = (e: React.PointerEvent<SVGSVGElement>) => {
    const rect = e.currentTarget.getBoundingClientRect()
    const relX = e.clientX - rect.left - padL
    if (relX < 0 || relX > plotW) {
      setHoverIdx(null)
      return
    }
    const ratio = relX / plotW
    const idx = Math.max(0, Math.min(timestamps.length - 1, Math.round(ratio * (timestamps.length - 1))))
    setHoverIdx(idx)
  }

  const hoverTime = hoverIdx !== null ? timestamps[hoverIdx] : null
  const hoverX = hoverIdx !== null ? xAt(hoverIdx) : 0
  const tooltipW = 166
  const tooltipH = 26 + visibleSeries.length * 18
  const tooltipX = hoverX + tooltipW + 14 > width - padR ? Math.max(padL, hoverX - tooltipW - 10) : hoverX + 10

  return (
    <div className="so-chart-box" ref={containerRef}>
      <svg
        viewBox={`0 0 ${width} ${height}`}
        role="img"
        aria-label="延迟监测折线图"
        onPointerMove={handleMove}
        onPointerLeave={() => setHoverIdx(null)}
      >
        {yTicks.map((val) => {
          const y = yAt(val)
          return (
            <g key={val}>
              <line className="so-chart-grid" x1={padL} x2={width - padR} y1={y} y2={y} />
              <text className="so-chart-axis" x={padL - 8} y={y + 4} textAnchor="end">
                {val} ms
              </text>
            </g>
          )
        })}

        {xTicks.map((idx) => (
          <text key={idx} className="so-chart-axis" x={xAt(idx)} y={height - 6} textAnchor="middle">
            {formatAxisTime(timestamps[idx], range)}
          </text>
        ))}

        {visibleSeries.map((s, sIdx) => {
          const map = pointMaps[sIdx]
          // Split segments on null/100%-loss gaps so disconnected periods don't bridge falsely.
          const segments: string[] = []
          let current = ''
          timestamps.forEach((ts, idx) => {
            const pt = map.get(ts)
            if (pt && pt.avg_ms !== null) {
              const x = xAt(idx).toFixed(1)
              const y = yAt(pt.avg_ms).toFixed(1)
              current += current ? ` L ${x} ${y}` : `M ${x} ${y}`
            } else if (current) {
              segments.push(current)
              current = ''
            }
          })
          if (current) segments.push(current)
          return (
            <g key={s.target.id}>
              {segments.map((d, segIdx) => (
                <path key={segIdx} className="so-chart-line" stroke={s.color} d={d} />
              ))}
              {timestamps.length === 1 && (() => {
                const pt = map.get(timestamps[0])
                if (!pt || pt.avg_ms === null) return null
                return <circle cx={xAt(0)} cy={yAt(pt.avg_ms)} r={3.5} fill={s.color} />
              })()}
            </g>
          )
        })}

        {hoverIdx !== null && hoverTime && (
          <g>
            <line className="so-chart-crosshair" x1={hoverX} x2={hoverX} y1={padT} y2={padT + plotH} />
            {visibleSeries.map((s, sIdx) => {
              const pt = pointMaps[sIdx].get(hoverTime)
              if (!pt || pt.avg_ms === null) return null
              return <circle key={s.target.id} cx={hoverX} cy={yAt(pt.avg_ms)} r={3.5} fill={s.color} stroke="var(--console-container)" strokeWidth={1.5} />
            })}
            <rect className="so-chart-tooltip" x={tooltipX} y={padT} width={tooltipW} height={tooltipH} rx={6} />
            <text className="so-chart-tooltip-time" x={tooltipX + 10} y={padT + 16}>
              {formatTooltipTime(hoverTime, range)}
            </text>
            {visibleSeries.map((s, sIdx) => {
              const pt = pointMaps[sIdx].get(hoverTime)
              const y = padT + 34 + sIdx * 18
              const valText = !pt
                ? '—'
                : pt.avg_ms === null
                  ? `丢包 ${pt.loss_rate.toFixed(0)}%`
                  : pt.loss_rate > 0
                    ? `${Math.round(pt.avg_ms)} ms · ${pt.loss_rate}%`
                    : `${Math.round(pt.avg_ms)} ms`
              return (
                <g key={s.target.id}>
                  <circle cx={tooltipX + 13} cy={y - 4} r={3} fill={s.color} />
                  <text className="so-chart-tooltip-val" x={tooltipX + 22} y={y}>
                    {s.target.name.slice(0, 7)} {valText}
                  </text>
                </g>
              )
            })}
          </g>
        )}
      </svg>
    </div>
  )
})

// ---------- Monochrome Historical Usage Bar Chart ----------

export const UsageBarChart = memo(function UsageBarChart({
  points,
  range,
}: {
  points: TrafficPoint[]
  range: TrafficRange
}) {
  const containerRef = useRef<HTMLDivElement>(null)
  const width = useElementWidth(containerRef, 480)
  const [hoverIdx, setHoverIdx] = useState<number | null>(null)

  const height = 196
  const padL = 54
  const padR = 14
  const padT = 12
  const padB = 26
  const plotW = Math.max(80, width - padL - padR)
  const plotH = height - padT - padB

  const { maxTotal, yTicks, xTicks } = useMemo(() => {
    let maxVal = 0
    for (const p of points) {
      const t = (p.upload || 0) + (p.download || 0)
      if (t > maxVal) maxVal = t
    }
    const niceMax = maxVal <= 0 ? 1024 : maxVal * 1.12
    const ticksY = [0, 1, 2, 3].map((i) => (niceMax * i) / 3)
    const tickCountX = width < 380 ? 4 : 5
    const ticksX: number[] = []
    if (points.length > 0) {
      if (points.length <= tickCountX) {
        for (let i = 0; i < points.length; i++) ticksX.push(i)
      } else {
        for (let i = 0; i < tickCountX; i++) {
          ticksX.push(Math.round((i * (points.length - 1)) / (tickCountX - 1)))
        }
      }
    }
    return { maxTotal: niceMax, yTicks: ticksY, xTicks: ticksX }
  }, [points, width])

  if (points.length === 0) {
    return <div className="so-empty-box">暂无历史用量数据</div>
  }

  const slotW = plotW / points.length
  const barW = Math.max(3, Math.min(18, slotW * 0.56))
  const centerAt = (idx: number) => padL + slotW * idx + slotW / 2
  const yAt = (v: number) => padT + plotH - (Math.max(0, Math.min(v, maxTotal)) / maxTotal) * plotH

  const handleMove = (e: React.PointerEvent<SVGSVGElement>) => {
    const rect = e.currentTarget.getBoundingClientRect()
    const relX = e.clientX - rect.left - padL
    if (relX < 0 || relX > plotW) {
      setHoverIdx(null)
      return
    }
    const idx = Math.max(0, Math.min(points.length - 1, Math.floor(relX / slotW)))
    setHoverIdx(idx)
  }

  const hoverPoint = hoverIdx !== null ? points[hoverIdx] : null
  const hoverX = hoverIdx !== null ? centerAt(hoverIdx) : 0
  const tooltipW = 162
  const tooltipH = 62
  const tooltipX = hoverX + tooltipW + 14 > width - padR ? Math.max(padL, hoverX - tooltipW - 10) : hoverX + 10

  return (
    <div className="so-chart-box" ref={containerRef}>
      <svg
        viewBox={`0 0 ${width} ${height}`}
        role="img"
        aria-label="历史用量柱状图"
        onPointerMove={handleMove}
        onPointerLeave={() => setHoverIdx(null)}
      >
        {yTicks.map((val, i) => {
          const y = yAt(val)
          return (
            <g key={i}>
              <line className="so-chart-grid" x1={padL} x2={width - padR} y1={y} y2={y} />
              <text className="so-chart-axis" x={padL - 8} y={y + 4} textAnchor="end">
                {axisBytesShort(val)}
              </text>
            </g>
          )
        })}

        {xTicks.map((idx) => (
          <text key={idx} className="so-chart-axis" x={centerAt(idx)} y={height - 6} textAnchor="middle">
            {formatAxisTime(points[idx].time, range)}
          </text>
        ))}

        {points.map((p, idx) => {
          const total = (p.upload || 0) + (p.download || 0)
          if (total <= 0) return null
          const yTop = yAt(total)
          const barH = Math.max(2, padT + plotH - yTop)
          const x = centerAt(idx) - barW / 2
          return (
            <rect
              key={p.time + idx}
              className={`so-chart-bar${hoverIdx === idx ? ' is-active' : ''}`}
              x={x}
              y={yTop}
              width={barW}
              height={barH}
              rx={2}
            />
          )
        })}

        {hoverIdx !== null && hoverPoint && (
          <g>
            <line className="so-chart-crosshair" x1={hoverX} x2={hoverX} y1={padT} y2={padT + plotH} />
            <rect className="so-chart-tooltip" x={tooltipX} y={padT} width={tooltipW} height={tooltipH} rx={6} />
            <text className="so-chart-tooltip-time" x={tooltipX + 10} y={padT + 16}>
              {formatTooltipTime(hoverPoint.time, range)}
            </text>
            <text className="so-chart-tooltip-val" x={tooltipX + 10} y={padT + 35}>
              总计 {formatBytes((hoverPoint.upload || 0) + (hoverPoint.download || 0))}
            </text>
            <text className="so-chart-tooltip-time" x={tooltipX + 10} y={padT + 51}>
              ↑ {formatBytes(hoverPoint.upload || 0)} · ↓ {formatBytes(hoverPoint.download || 0)}
            </text>
          </g>
        )}
      </svg>
    </div>
  )
})
