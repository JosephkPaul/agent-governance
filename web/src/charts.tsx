import { type PointerEvent, type ReactNode, type RefObject, useLayoutEffect, useRef, useState } from 'react'
import { dayLabel, duration, percent, shortModel, words } from './lib/format'
import { Link } from './lib/router'
import type { Cell, Group, Span } from './lib/types'
import { Button, Card, Table } from './ui'

interface Tip {
  x: number
  y: number
  content: ReactNode
}

// useTip positions one tooltip inside a chart.
function useTip() {
  const frame = useRef<HTMLDivElement>(null)
  const [tip, setTip] = useState<Tip | null>(null)
  const show = (event: { clientX: number; clientY: number }, content: ReactNode) => {
    const box = frame.current?.getBoundingClientRect()
    if (box) setTip({ x: event.clientX - box.left, y: event.clientY - box.top, content })
  }
  const width = frame.current?.clientWidth ?? 0
  const layer = tip && (
    <div className={`tip ${tip.x > width / 2 ? 'left' : ''}`} style={{ left: tip.x, top: tip.y }}>
      {tip.content}
    </div>
  )
  return { frame, show, hide: () => setTip(null), layer }
}

// useWidth measures an element, so that a drawing fits and its text keeps its
// size.
function useWidth(ref: RefObject<HTMLElement | null>): number {
  const [width, setWidth] = useState(0)
  useLayoutEffect(() => {
    const element = ref.current
    if (!element) return
    setWidth(element.clientWidth)
    const observer = new ResizeObserver(() => setWidth(element.clientWidth))
    observer.observe(element)
    return () => observer.disconnect()
  }, [ref])
  return width
}

// ChartCard is a card whose chart can also be read as a table.
export function ChartCard({ title, note, chart, table }: { title: string; note?: ReactNode; chart: ReactNode; table: ReactNode }) {
  const [asTable, setAsTable] = useState(false)
  return (
    <Card
      title={title}
      note={note}
      actions={
        <Button small tone="quiet" aria-pressed={asTable} onClick={() => setAsTable(!asTable)}>
          {asTable ? 'Chart' : 'Table'}
        </Button>
      }
    >
      {asTable ? table : chart}
    </Card>
  )
}

function ticks(max: number): number[] {
  if (max <= 0) return [0]
  const rough = max / 3
  const size = 10 ** Math.floor(Math.log10(rough))
  const step = [1, 2, 2.5, 5, 10].map((n) => n * size).find((n) => n >= rough) ?? rough
  const out = []
  for (let v = 0; v < max + step * 0.999; v += step) out.push(v)
  return out
}

// Days shows one value per day as columns.
export function Days({
  data,
  value,
  format,
  name,
}: {
  data: Group[]
  value: (g: Group) => number
  format: (n: number) => string
  name: string
}) {
  const { frame, show, hide, layer } = useTip()
  const [active, setActive] = useState(-1)
  const width = useWidth(frame)
  const [height, left, bottom] = [200, 52, 22]
  const values = data.map(value)
  const scale = ticks(Math.max(...values))
  const top = scale[scale.length - 1] || 1
  const plot = height - bottom - 8
  const band = Math.max(width - left, 1) / data.length
  const bar = Math.min(24, Math.max(band - 2, 1))
  const y = (v: number) => 8 + plot * (1 - v / top)
  const every = Math.ceil(data.length / Math.max(2, Math.floor((width - left) / 90)))
  const point = (event: PointerEvent<SVGSVGElement>) => {
    const box = event.currentTarget.getBoundingClientRect()
    const i = Math.floor((event.clientX - box.left - left) / band)
    if (i < 0 || i >= data.length) return leave()
    setActive(i)
    show(
      event,
      <>
        <strong>{format(values[i])}</strong>
        <span>{dayLabel(data[i].key)}</span>
      </>,
    )
  }
  const leave = () => {
    setActive(-1)
    hide()
  }
  return (
    <div className="chart" ref={frame}>
      <svg height={height} role="img" aria-label={`${name} per day`} onPointerMove={point} onPointerLeave={leave}>
        {scale.map((v) => (
          <g key={v}>
            <line x1={left} x2={width} y1={y(v)} y2={y(v)} className={v === 0 ? 'axis' : 'grid'} />
            <text x={left - 8} y={y(v) + 4} textAnchor="end">
              {format(v)}
            </text>
          </g>
        ))}
        {data.map((d, i) => {
          const [x, h] = [left + i * band + (band - bar) / 2, plot * (values[i] / top)]
          const r = Math.min(4, h, bar / 2)
          return (
            <g key={d.key}>
              {h > 0 && (
                <path
                  className={active >= 0 && active !== i ? 'mark dim' : 'mark'}
                  d={`M${x} ${y(0)}v${-(h - r)}q0 ${-r} ${r} ${-r}h${bar - 2 * r}q${r} 0 ${r} ${r}v${h - r}z`}
                />
              )}
              {i % every === (data.length - 1) % every && (
                <text
                  x={left + (i + 0.5) * band}
                  y={height - 4}
                  textAnchor={i === data.length - 1 ? 'end' : 'middle'}
                  dx={i === data.length - 1 ? band / 2 : 0}
                >
                  {dayLabel(d.key)}
                </text>
              )}
            </g>
          )
        })}
      </svg>
      {layer}
    </div>
  )
}

export interface Bar {
  key: string
  label: ReactNode
  value: number
  detail?: ReactNode
  href?: string
}

// Ranked compares values with horizontal bars, the largest first.
export function Ranked({ rows, format, limit = 8 }: { rows: Bar[]; format: (n: number) => string; limit?: number }) {
  const { frame, show, hide, layer } = useTip()
  const shown = rows.length > limit ? rows.slice(0, limit - 1) : rows
  const rest = rows.slice(shown.length)
  const all: Bar[] = rest.length
    ? [...shown, { key: 'rest', label: `${rest.length} others`, value: rest.reduce((n, r) => n + r.value, 0) }]
    : shown
  const max = Math.max(...all.map((r) => r.value), 1e-12)
  return (
    <div className="chart ranked" ref={frame}>
      {all.map((r) => (
        <div key={r.key} className="ranked-row" onPointerMove={(e) => r.detail && show(e, r.detail)} onPointerLeave={hide}>
          <span className="ranked-label">{r.href ? <Link href={r.href}>{r.label}</Link> : r.label}</span>
          <span className="ranked-track">
            <span className="ranked-bar" style={{ width: `${(100 * r.value) / max}%` }} />
            <span className="ranked-value">{format(r.value)}</span>
          </span>
        </div>
      ))}
      {layer}
    </div>
  )
}

export function Meter({ value, label, tone = 'accent' }: { value: number; label: string; tone?: 'accent' | 'warning' | 'critical' }) {
  const share = Math.min(Math.max(value, 0), 1)
  return (
    // biome-ignore lint/a11y/useSemanticElements: browsers do not let a page style a native meter
    <div
      className={`meter ${tone}`}
      role="meter"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={Math.round(100 * share)}
    >
      <span style={{ width: `${100 * share}%` }} />
    </div>
  )
}

// The steps of the sequential ramp, from 40 to 100 percent success.
const steps = 8
const stepOf = (success: number) => Math.min(steps - 1, Math.max(0, Math.floor(((success - 0.4) / 0.6) * steps)))

const cellDetail = (c: Cell) => (
  <>
    <strong>{c.sessions > 0 ? `${percent(c.success)} solved` : `${percent(c.expected)} expected`}</strong>
    <span>
      {shortModel(c.model_id)}, {words(c.task).toLowerCase()}
    </span>
    {c.sessions > 0 && (
      <span>
        {c.sessions} checked outcomes, likely between {percent(c.low)} and {percent(c.high)}
      </span>
    )}
    <span>The router works with {percent(c.expected)}</span>
  </>
)

// Matrix shows how well each model does on each kind of task.
export function Matrix({ cells, task, onTask }: { cells: Cell[]; task: string; onTask: (task: string) => void }) {
  const { frame, show, hide, layer } = useTip()
  const tasks = [...new Set(cells.map((c) => c.task))]
  const total = (id: string) => cells.reduce((n, c) => n + (c.model_id === id ? c.sessions : 0), 0)
  const models = [...new Set(cells.map((c) => c.model_id))].sort((a, b) => total(b) - total(a) || a.localeCompare(b))
  return (
    <div className="chart" ref={frame}>
      <div className="scroll">
        <table className="matrix">
          <thead>
            <tr>
              <th>Task</th>
              {models.map((m) => (
                <th key={m} title={m}>
                  {shortModel(m)}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {tasks.map((t) => {
              const row = models.map((m) => cells.find((c) => c.task === t && c.model_id === m))
              const best = Math.max(...row.map((c) => (c?.enough ? c.adjusted : 0)))
              return (
                <tr key={t} aria-selected={t === task}>
                  <th>
                    <button type="button" onClick={() => onTask(t)}>
                      {words(t)}
                    </button>
                  </th>
                  {row.map((c, i) => (
                    <td key={models[i]}>
                      {c && (
                        <button
                          type="button"
                          className={c.sessions > 0 ? `heat step-${stepOf(c.success)}` : 'heat guess'}
                          onPointerMove={(e) => show(e, cellDetail(c))}
                          onPointerLeave={hide}
                          onFocus={(e) => {
                            const box = e.currentTarget.getBoundingClientRect()
                            show({ clientX: box.left + box.width / 2, clientY: box.bottom }, cellDetail(c))
                          }}
                          onBlur={hide}
                          onClick={() => onTask(t)}
                        >
                          {c.sessions > 0 ? percent(c.success) : `~${percent(c.expected)}`}
                          <small>
                            {c.sessions > 0 ? c.sessions : 'no data'}
                            {c.enough && c.adjusted === best ? ' · best' : ''}
                          </small>
                        </button>
                      )}
                    </td>
                  ))}
                </tr>
              )
            })}
          </tbody>
        </table>
      </div>
      {layer}
    </div>
  )
}

// Ranges compares the success rates of models with their uncertainty.
export function Ranges({ cells }: { cells: Cell[] }) {
  const { frame, show, hide, layer } = useTip()
  const rows = cells.filter((c) => c.sessions > 0).toSorted((a, b) => b.adjusted - a.adjusted)
  const at = (v: number) => `${100 * v}%`
  return (
    <div className="chart ranges" ref={frame}>
      {rows.map((c) => (
        <div key={c.model_id} className="range-row" onPointerMove={(e) => show(e, cellDetail(c))} onPointerLeave={hide}>
          <span className="ranked-label" title={c.model_id}>
            {shortModel(c.model_id)}
          </span>
          <span className="range-track">
            <span className="range-line" style={{ left: at(c.low), width: at(c.high - c.low) }} />
            <span className="range-dot" style={{ left: at(c.success) }} />
          </span>
          <span className="range-value">{percent(c.success)}</span>
        </div>
      ))}
      <div className="range-row range-axis" aria-hidden="true">
        <span />
        <span className="range-scale">
          {[0, 25, 50, 75, 100].map((n) => (
            <span key={n} style={{ left: `${n}%` }}>
              {n}%
            </span>
          ))}
        </span>
        <span />
      </div>
      {layer}
    </div>
  )
}

const kinds: Record<Span['kind'], string> = { model: 'Model', tool: 'Tool', agent: 'Agent', step: 'Step', other: 'Other' }

// Waterfall shows the calls of a session on a common time line. Long pauses
// between calls are cut, because agents often wait for hours.
export function Waterfall({ spans, active, onSelect }: { spans: Span[]; active?: string; onSelect: (span: Span) => void }) {
  const { frame, show, hide, layer } = useTip()
  const pause = 1500
  let clock = 0
  let end = 0
  let skipped = 0
  const rows = spans.map((span) => {
    const start = new Date(span.started_at).getTime()
    if (end === 0) end = start
    const gap = start - end
    if (gap > pause) skipped += gap - pause
    const from = start - skipped
    end = Math.max(end, start + span.duration_ms)
    clock = Math.max(clock, end - skipped)
    return { span, from, gap }
  })
  const first = rows[0]?.from ?? 0
  const total = Math.max(clock - first, 1)
  const used = [...new Set(spans.map((s) => (s.kind === 'model' || s.kind === 'tool' ? s.kind : 'step')))]
  return (
    <div className="chart waterfall" ref={frame}>
      <ul className="legend">
        {used.map((k) => (
          <li key={k}>
            <i className={`swatch ${k}`} />
            {k === 'step' ? 'Other steps' : `${kinds[k]} calls`}
          </li>
        ))}
      </ul>
      {rows.map(({ span, from, gap }) => {
        const kind = span.kind === 'model' || span.kind === 'tool' ? span.kind : 'step'
        const label = span.tool || (span.model_id ? shortModel(span.model_id) : span.name)
        const detail = (
          <>
            <strong>{duration(span.duration_ms)}</strong>
            <span>
              {kinds[span.kind]}: {label}
            </span>
            {span.status !== 'ok' && (
              <span>
                {words(span.status)}: {span.message}
              </span>
            )}
          </>
        )
        return (
          <div key={span.span_id}>
            {gap > pause && <p className="gap">{duration(gap)} without a call</p>}
            <button
              type="button"
              className="span"
              aria-pressed={span.span_id === active}
              onClick={() => onSelect(span)}
              onPointerMove={(e) => show(e, detail)}
              onPointerLeave={hide}
            >
              <span className="span-label">
                {span.status !== 'ok' && <b className="span-bad">{span.status === 'refused' ? 'Refused' : 'Failed'}</b>}
                {label}
              </span>
              <span className="span-track">
                <span
                  className={`span-bar ${kind}`}
                  style={{ left: `${(100 * (from - first)) / total}%`, width: `max(3px, ${(100 * span.duration_ms) / total}%)` }}
                />
              </span>
              <span className="span-time">{duration(span.duration_ms)}</span>
            </button>
          </div>
        )
      })}
      {layer}
    </div>
  )
}

// GroupTable is the table view of a ranked chart.
export function GroupTable({ rows, name, format }: { rows: Bar[]; name: string; format: (n: number) => string }) {
  return (
    <Table
      rows={rows}
      id={(r) => r.key}
      columns={[
        { head: name, cell: (r) => r.label },
        { head: 'Value', cell: (r) => format(r.value), sort: (r) => r.value, right: true },
      ]}
    />
  )
}
