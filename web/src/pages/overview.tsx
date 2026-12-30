import type { ReactNode } from 'react'
import { type Bar, ChartCard, Days, GroupTable, Meter, Ranked } from '../charts'
import { HealthBadge, SeverityBadge } from '../labels'
import { useApi } from '../lib/api'
import { ago, count, dayLabel, money, percent, shortModel, words } from '../lib/format'
import { Link, useQuery } from '../lib/router'
import type { Group, Overview, Usage } from '../lib/types'
import { useMe } from '../session'
import { Card, Empty, Facts, Load, Page, Switcher, Table } from '../ui'
import { advice } from './findings'

const ranges = [
  ['7', '7 days'],
  ['30', '30 days'],
  ['90', '90 days'],
] as const

type Range = (typeof ranges)[number][0]

export function OverviewPage() {
  const { overview } = useMe()
  const [days, setDays] = useQuery('days', '30')
  const other = useApi<Overview>(days === '30' ? null : `/overview?days=${days}`, 15)
  const state = days === '30' ? overview : other
  return (
    <Page
      title="Overview"
      lead="What your agents do, what they cost, and what needs a decision."
      actions={<Switcher label="Period" value={days as Range} options={ranges} onChange={setDays} />}
    >
      <Load state={state}>
        {(data) => (
          <div className={`stack ${state.loading ? 'stale' : ''}`}>
            <Tiles data={data} />
            <div className="columns">
              <div className="beside">
                <Attention data={data} />
                <Servers data={data} />
              </div>
              <div>
                <CostPerDay usage={data.usage} />
                <div className="halves">
                  <Rankings usage={data.usage} />
                  <Savings usage={data.usage} />
                </div>
              </div>
            </div>
          </div>
        )}
      </Load>
    </Page>
  )
}

function Tile({ label, value, href, children }: { label: string; value: string; href: string; children: ReactNode }) {
  return (
    <Link className="card tile" href={href}>
      <span>{label}</span>
      <strong>{value}</strong>
      <small>{children}</small>
    </Link>
  )
}

function Tiles({ data }: { data: Overview }) {
  const { coverage, usage } = data
  const waiting = [
    [data.approvals, 'call', 'calls'],
    [data.requests, 'agent', 'agents'],
    [data.reviews, 'tool', 'tools'],
  ] as const
  const saved = usage.savings.cached_usd + usage.savings.shortened_usd
  return (
    <div className="tiles">
      <Tile label="Agents under control" value={percent(coverage.share)} href="/agents">
        <Meter value={coverage.share} label="Share of known agents that are under control" />
        {coverage.governed} of {coverage.known} known agents
        {coverage.unregistered > 0 && `, ${coverage.unregistered} not registered`}
      </Tile>
      <Tile label={`Cost in ${usage.days} days`} value={money(usage.total.cost_usd)} href="/budgets">
        {change(usage.total.cost_usd, usage.previous.cost_usd, usage.days)}
      </Tile>
      <Tile label="Saved on requests" value={money(saved)} href="/routing">
        {usage.total.cost_usd + saved > 0 && `${percent(saved / (usage.total.cost_usd + saved))} less than without caching and shortening`}
      </Tile>
      <Tile
        label="Waiting for you"
        value={count(waiting.reduce((n, [w]) => n + w, 0))}
        href={data.approvals ? '/approvals' : data.requests ? '/agents' : '/tools'}
      >
        {waiting
          .filter(([n]) => n > 0)
          .map(([n, one, many]) => `${n} ${n === 1 ? one : many}`)
          .join(', ') || 'Nothing to decide'}
      </Tile>
      <Tile label="Running now" value={count(data.running)} href="/sessions">
        {count(usage.total.calls)} model calls and {count(usage.total.tool_calls)} tool calls in {usage.days} days
      </Tile>
    </div>
  )
}

function change(now: number, before: number, days: number): string {
  if (before <= 0) return `Nothing in the ${days} days before`
  const share = now / before - 1
  if (Math.abs(share) < 0.01) return `As much as in the ${days} days before`
  return `${percent(Math.abs(share))} ${share > 0 ? 'more' : 'less'} than in the ${days} days before`
}

function CostPerDay({ usage }: { usage: Usage }) {
  return (
    <ChartCard
      title="Cost per day"
      chart={<Days data={usage.daily} value={(d) => d.cost_usd} format={money} name="Cost" />}
      table={
        <Table
          rows={usage.daily.toReversed()}
          id={(d) => d.key}
          columns={[
            { head: 'Day', cell: (d) => dayLabel(d.key), sort: (d) => d.key },
            { head: 'Cost', cell: (d) => money(d.cost_usd), sort: (d) => d.cost_usd, right: true },
            { head: 'Model calls', cell: (d) => count(d.calls), sort: (d) => d.calls, right: true },
            { head: 'Tool calls', cell: (d) => count(d.tool_calls), sort: (d) => d.tool_calls, right: true },
            { head: 'Refused', cell: (d) => count(d.denied), sort: (d) => d.denied, right: true },
          ]}
        />
      }
    />
  )
}

function Attention({ data }: { data: Overview }) {
  const total = Object.values(data.findings).reduce((n, v) => n + v, 0)
  return (
    <Card title="Needs attention" actions={<Link href="/findings">All {total} findings</Link>}>
      {data.urgent.length === 0 ? (
        <p className="good-news">No open findings.</p>
      ) : (
        <ul className="list">
          {data.urgent.map((f) => (
            <li key={f.id}>
              <div>
                <SeverityBadge value={f.severity} />
              </div>
              <Link href={advice(f).href}>{f.title}</Link>
            </li>
          ))}
        </ul>
      )}
    </Card>
  )
}

function Servers({ data }: { data: Overview }) {
  return (
    <Card title="Model servers">
      {data.backends.length === 0 && (
        <p>
          No model server is connected yet. <Link href="/models?view=servers">Connect one</Link>
        </p>
      )}
      <ul className="list">
        {data.backends.map((b) => (
          <li key={b.id}>
            <div className="row apart">
              <Link href="/models?view=servers">{b.name}</Link>
              <HealthBadge healthy={b.healthy} enabled={b.enabled} detail={b.status_detail} />
            </div>
            <small>
              {b.self_hosted ? 'Your hardware' : 'A provider'}, checked {ago(b.checked_at)}
            </small>
          </li>
        ))}
      </ul>
    </Card>
  )
}

export function costBars(groups: Group[], name: (g: Group) => string, href?: (g: Group) => string): Bar[] {
  return groups.map((g) => ({
    key: g.key,
    label: name(g),
    value: g.cost_usd,
    href: href?.(g),
    detail: (
      <>
        <strong>{money(g.cost_usd)}</strong>
        <span>{name(g)}</span>
        <span>
          {count(g.calls)} calls, {count(g.tokens_in + g.tokens_out)} tokens
        </span>
      </>
    ),
  }))
}

function Rankings({ usage }: { usage: Usage }) {
  const charts: [string, string, Bar[]][] = [
    [
      'Cost by agent',
      'Agent',
      costBars(
        usage.agents,
        (g) => g.name || g.key,
        (g) => `/agents/${g.key}`,
      ),
    ],
    [
      'Cost by model',
      'Model',
      costBars(
        usage.models,
        (g) => shortModel(g.key),
        (g) => `/sessions?model=${encodeURIComponent(g.key)}`,
      ),
    ],
    [
      'Cost by task',
      'Task',
      costBars(
        usage.tasks,
        (g) => words(g.key || 'unknown'),
        (g) => `/routing?task=${g.key}`,
      ),
    ],
  ]
  return charts.map(([title, name, rows]) => (
    <ChartCard
      key={title}
      title={title}
      chart={rows.length ? <Ranked rows={rows} format={money} /> : <Empty>No calls yet.</Empty>}
      table={<GroupTable rows={rows} name={name} format={money} />}
    />
  ))
}

function Savings({ usage }: { usage: Usage }) {
  const { savings: s } = usage
  return (
    <Card title="Where savings come from" note={`In the last ${usage.days} days.`}>
      <Facts
        items={[
          ['Reused from prompt caches', money(s.cached_usd)],
          ['Shorter requests', `${money(s.shortened_usd)} (${count(usage.total.tokens_saved)} tokens not sent)`],
          !!s.reference && [
            'Choice of model, estimated',
            `${money(s.routed_usd)} ${s.routed_usd < 0 ? 'more' : 'less'} than if ${shortModel(s.reference)} had done all the work`.replace(
              '−',
              '',
            ),
          ],
        ]}
      />
    </Card>
  )
}
