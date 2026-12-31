import { type ButtonHTMLAttributes, Component, type ReactNode, useEffect, useId, useRef, useState } from 'react'
import { type Loaded, useAction } from './lib/api'
import { Link, navigate } from './lib/router'

export type Tone = 'good' | 'warning' | 'serious' | 'critical' | 'info' | 'neutral'

// Every state has its own shape as well as its own color.
const shapes: Record<Tone, ReactNode> = {
  good: (
    <path
      d="M2.5 6.5l2.500 2.500 4.500-5.500"
      fill="none"
      stroke="currentColor"
      strokeWidth="2"
      strokeLinecap="round"
      strokeLinejoin="round"
    />
  ),
  warning: <path d="M6 1.500l5 9H1z" fill="currentColor" />,
  serious: <path d="M6 1l5 5-5 5-5-5z" fill="currentColor" />,
  critical: <path d="M4 1h4l3 3v4l-3 3H4L1 8V4z" fill="currentColor" />,
  info: <circle cx="6" cy="6" r="4" fill="currentColor" />,
  neutral: <circle cx="6" cy="6" r="3.500" fill="none" stroke="currentColor" strokeWidth="2" />,
}

export function Badge({ tone = 'neutral', title, children }: { tone?: Tone; title?: string; children: ReactNode }) {
  return (
    <span className={`badge ${tone}`} title={title}>
      <svg viewBox="0 0 12 12" aria-hidden="true">
        {shapes[tone]}
      </svg>
      {children}
    </span>
  )
}

export function Button({
  tone,
  small,
  className = '',
  ...rest
}: ButtonHTMLAttributes<HTMLButtonElement> & { tone?: 'primary' | 'danger' | 'quiet'; small?: boolean }) {
  return <button type="button" {...rest} className={`button ${tone ?? ''} ${small ? 'small' : ''} ${className}`} />
}

export function Page({ title, lead, actions, children }: { title: string; lead?: ReactNode; actions?: ReactNode; children: ReactNode }) {
  useEffect(() => {
    document.title = `${title} · Agent Governance`
  }, [title])
  return (
    <main className="page">
      <header className="page-head">
        <div>
          <h1>{title}</h1>
          {lead && <p className="lead">{lead}</p>}
        </div>
        {actions && <div className="row">{actions}</div>}
      </header>
      {children}
    </main>
  )
}

export function Card({
  title,
  note,
  actions,
  flush,
  className = '',
  children,
}: {
  title?: ReactNode
  note?: ReactNode
  actions?: ReactNode
  flush?: boolean
  className?: string
  children: ReactNode
}) {
  return (
    <section className={`card ${flush ? 'flush' : ''} ${className}`}>
      {(title || actions) && (
        <header className="card-head">
          <div>
            {title && <h2>{title}</h2>}
            {note && <p className="note">{note}</p>}
          </div>
          {actions && <div className="row">{actions}</div>}
        </header>
      )}
      {children}
    </section>
  )
}

export function Empty({ children }: { children: ReactNode }) {
  return <p className="empty">{children}</p>
}

export function Problem({ children }: { children: ReactNode }) {
  return children ? (
    <p className="problem" role="alert">
      <svg viewBox="0 0 12 12" aria-hidden="true">
        {shapes.critical}
      </svg>
      <span>{children}</span>
    </p>
  ) : null
}

// Boundary shows the fault of a page in its place, so that the rest of the
// dashboard, and with it the emergency stop, stays usable.
export class Boundary extends Component<{ children: ReactNode }, { fault?: Error }> {
  override state: { fault?: Error } = {}

  static getDerivedStateFromError(fault: Error) {
    return { fault }
  }

  override render() {
    const { fault } = this.state
    if (!fault) return this.props.children
    return (
      <Page title="This page cannot be shown">
        <Problem>{fault.message}</Problem>
        <div>
          <Button onClick={() => location.reload()}>Load it again</Button>
        </div>
      </Page>
    )
  }
}

// Load shows the data of a request, its error, or that it is under way. While
// new data loads, the old data stays in place.
export function Load<T>({ state, children }: { state: Loaded<T>; children: (data: T) => ReactNode }) {
  if (state.data === undefined) {
    return state.error ? <Problem>{state.error}</Problem> : <p className="empty">Loading…</p>
  }
  return (
    <>
      <Problem>{state.error}</Problem>
      {children(state.data)}
    </>
  )
}

export function Field({ label, hint, children }: { label: string; hint?: ReactNode; children: (id: string) => ReactNode }) {
  const id = useId()
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      {children(id)}
      {hint && <small>{hint}</small>}
    </div>
  )
}

export function Text({
  label,
  hint,
  value,
  onChange,
  lines,
  type = 'text',
  mono,
  ...rest
}: {
  label: string
  hint?: ReactNode
  value: string
  onChange: (value: string) => void
  lines?: number
  type?: string
  mono?: boolean
  required?: boolean
  placeholder?: string
  autoComplete?: string
  autoFocus?: boolean
}) {
  return (
    <Field label={label} hint={hint}>
      {(id) =>
        lines ? (
          <textarea
            {...rest}
            id={id}
            rows={lines}
            className={mono ? 'mono' : ''}
            value={value}
            onChange={(e) => onChange(e.target.value)}
          />
        ) : (
          <input {...rest} id={id} type={type} className={mono ? 'mono' : ''} value={value} onChange={(e) => onChange(e.target.value)} />
        )
      }
    </Field>
  )
}

export function Choice<T extends string>({
  label,
  hint,
  value,
  options,
  onChange,
}: {
  label: string
  hint?: ReactNode
  value: T
  options: readonly (readonly [T, string])[]
  onChange: (value: T) => void
}) {
  return (
    <Field label={label} hint={hint}>
      {(id) => (
        <select id={id} value={value} onChange={(e) => onChange(e.target.value as T)}>
          {options.map(([key, text]) => (
            <option key={key} value={key}>
              {text}
            </option>
          ))}
        </select>
      )}
    </Field>
  )
}

export function Check({
  label,
  hint,
  value,
  onChange,
}: {
  label: string
  hint?: string
  value: boolean
  onChange: (value: boolean) => void
}) {
  return (
    <label className="check">
      <input type="checkbox" checked={value} onChange={(e) => onChange(e.target.checked)} />
      <span>
        {label}
        {hint && <small>{hint}</small>}
      </span>
    </label>
  )
}

// Switcher picks one of a few views or values.
export function Switcher<T extends string>({
  label,
  value,
  options,
  onChange,
}: {
  label: string
  value: T
  options: readonly (readonly [T, ReactNode])[]
  onChange: (value: T) => void
}) {
  return (
    <fieldset className="switcher">
      <legend>{label}</legend>
      {options.map(([key, text]) => (
        <button key={key} type="button" aria-pressed={key === value} onClick={() => onChange(key)}>
          {text}
        </button>
      ))}
    </fieldset>
  )
}

export function Dialog({ title, wide, onClose, children }: { title: string; wide?: boolean; onClose: () => void; children: ReactNode }) {
  const ref = useRef<HTMLDialogElement>(null)
  const id = useId()
  useEffect(() => {
    const dialog = ref.current
    if (!dialog || dialog.open) return
    dialog.showModal()
    // A form starts in its first field, everything else at its title.
    const start = dialog.querySelector<HTMLElement>('header + form :is(input, select, textarea)') ?? dialog.querySelector('h2')
    start?.focus()
  }, [])
  return (
    <dialog
      ref={ref}
      className={wide ? 'wide' : ''}
      aria-labelledby={id}
      onCancel={(event) => {
        event.preventDefault()
        onClose()
      }}
    >
      <header>
        <h2 id={id} tabIndex={-1}>
          {title}
        </h2>
        <Button tone="quiet" small aria-label="Close" onClick={onClose}>
          ✕
        </Button>
      </header>
      {children}
    </dialog>
  )
}

// Ask is a button that asks for confirmation and a reason before it does
// something.
export function Ask({
  label,
  title,
  text,
  confirm = label,
  tone,
  small,
  reason,
  optional,
  disabled,
  action,
}: {
  label: ReactNode
  title: string
  text?: ReactNode
  confirm?: ReactNode
  tone?: 'primary' | 'danger' | 'quiet'
  small?: boolean
  reason?: string
  optional?: boolean
  disabled?: boolean
  action: (reason: string) => Promise<unknown>
}) {
  const [open, setOpen] = useState(false)
  const [why, setWhy] = useState('')
  const { busy, error, run, setError } = useAction()
  const close = () => {
    setOpen(false)
    setWhy('')
    setError('')
  }
  return (
    <>
      <Button tone={tone} small={small} disabled={disabled} onClick={() => setOpen(true)}>
        {label}
      </Button>
      {open && (
        <Dialog title={title} onClose={close}>
          <form
            onSubmit={async (event) => {
              event.preventDefault()
              if (await run(() => action(why.trim()))) close()
            }}
          >
            {text && <div className="prose">{text}</div>}
            {reason && <Text label={reason} value={why} onChange={setWhy} lines={3} required={!optional} autoFocus />}
            <Problem>{error}</Problem>
            <footer className="row end">
              <Button onClick={close}>Cancel</Button>
              <Button
                type="submit"
                tone={tone === 'danger' ? 'danger' : 'primary'}
                disabled={busy || (!!reason && !optional && !why.trim())}
              >
                {confirm}
              </Button>
            </footer>
          </form>
        </Dialog>
      )}
    </>
  )
}

export interface Column<T> {
  head: string
  cell: (row: T) => ReactNode
  sort?: (row: T) => number | string
  right?: boolean
  wide?: boolean
}

// Table sorts by a click on a column and leads to a page by a click on a row.
export function Table<T>({
  columns,
  rows,
  id,
  href,
  empty = 'Nothing here.',
  limit = 100,
  start,
}: {
  columns: Column<T>[]
  rows: T[]
  id: (row: T) => string
  href?: (row: T) => string
  empty?: ReactNode
  limit?: number
  start?: { by: number; down: boolean }
}) {
  const [order, setOrder] = useState(start)
  const [shown, setShown] = useState(limit)
  if (rows.length === 0) return <Empty>{empty}</Empty>
  const by = order && columns[order.by]?.sort
  const sorted = by
    ? rows.toSorted((a, b) => {
        const [x, y] = [by(a), by(b)]
        const n = typeof x === 'number' && typeof y === 'number' ? x - y : String(x).localeCompare(String(y))
        return order.down ? -n : n
      })
    : rows
  return (
    <div className="scroll">
      <table>
        <thead>
          <tr>
            {columns.map((c, i) => (
              <th
                key={c.head}
                className={`${c.right ? 'right' : ''} ${c.wide ? 'wide' : ''}`}
                aria-sort={order?.by === i ? (order.down ? 'descending' : 'ascending') : undefined}
              >
                {c.sort ? (
                  <button type="button" onClick={() => setOrder({ by: i, down: order?.by === i ? !order.down : !!c.right })}>
                    {c.head}
                    <span aria-hidden="true">{order?.by === i ? (order.down ? ' ↓' : ' ↑') : ''}</span>
                  </button>
                ) : (
                  c.head
                )}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {sorted.slice(0, shown).map((row) => (
            <tr
              key={id(row)}
              className={href ? 'link' : ''}
              onClick={
                href &&
                ((event) => {
                  if (!(event.target as Element).closest('a, button, input, select, dialog')) navigate(href(row))
                })
              }
            >
              {columns.map((c, i) => (
                <td key={c.head} className={`${c.right ? 'right' : ''} ${c.wide ? 'wide' : ''}`}>
                  {href && i === 0 ? <Link href={href(row)}>{c.cell(row)}</Link> : c.cell(row)}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
      {rows.length > shown && (
        <p className="more">
          <Button small onClick={() => setShown(shown + limit * 2)}>
            Show more
          </Button>{' '}
          {shown} of {rows.length}
        </p>
      )}
    </div>
  )
}

export function Json({ value }: { value: unknown }) {
  return <pre className="code">{JSON.stringify(value, null, 2)}</pre>
}

// Facts is a list of names and values.
export function Facts({ items }: { items: (readonly [string, ReactNode] | false | undefined)[] }) {
  return (
    <dl className="facts">
      {items.map(
        (item) =>
          item && (
            <div key={item[0]}>
              <dt>{item[0]}</dt>
              <dd>{item[1] || <span className="quiet">not set</span>}</dd>
            </div>
          ),
      )}
    </dl>
  )
}

export function Secret({ value, children }: { value: string; children: ReactNode }) {
  const [copied, setCopied] = useState(false)
  return (
    <div className="secret">
      <p>{children}</p>
      <div className="row">
        <code>{value}</code>
        {/* Browsers offer the clipboard only over HTTPS and on this machine. */}
        {navigator.clipboard && (
          <Button
            small
            onClick={async () => {
              await navigator.clipboard.writeText(value)
              setCopied(true)
            }}
          >
            {copied ? 'Copied' : 'Copy'}
          </Button>
        )}
      </div>
    </div>
  )
}

type Line = { kind: 'same' | 'old' | 'new'; text: string }

// diff compares two texts line by line with a longest common subsequence.
export function diff(before: string, after: string): Line[] {
  const [a, b] = [before.split('\n'), after.split('\n')]
  const common = Array.from({ length: a.length + 1 }, () => new Uint16Array(b.length + 1))
  for (let i = a.length - 1; i >= 0; i--)
    for (let j = b.length - 1; j >= 0; j--)
      common[i][j] = a[i] === b[j] ? common[i + 1][j + 1] + 1 : Math.max(common[i + 1][j], common[i][j + 1])
  const out: Line[] = []
  let [i, j] = [0, 0]
  while (i < a.length || j < b.length) {
    if (i < a.length && j < b.length && a[i] === b[j]) {
      out.push({ kind: 'same', text: a[i++] })
      j++
    } else if (j >= b.length || (i < a.length && common[i + 1][j] >= common[i][j + 1])) out.push({ kind: 'old', text: a[i++] })
    else out.push({ kind: 'new', text: b[j++] })
  }
  return out
}

export function Diff({ before, after }: { before: string; after: string }) {
  return (
    <pre className="code diff">
      {diff(before, after).map((line, i) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: the lines of a comparison never move
        <span key={i} className={line.kind}>
          {line.kind === 'same' ? '  ' : line.kind === 'old' ? '− ' : '+ '}
          {line.text}
          {'\n'}
        </span>
      ))}
    </pre>
  )
}
