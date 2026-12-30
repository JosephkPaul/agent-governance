import { useState } from 'react'
import { Meter } from '../charts'
import { del, post, useAction, useApi } from '../lib/api'
import { count, dateTime, money, percent, words } from '../lib/format'
import type { AgentRow, Budget } from '../lib/types'
import { useMe } from '../session'
import { Ask, Badge, Button, Card, Choice, Dialog, Facts, Load, Page, Problem, Text } from '../ui'

const periods: Record<string, string> = { day: 'every day', month: 'every month', total: 'in total' }

function titleOf(b: Budget): string {
  switch (b.scope) {
    case 'organisation':
      return 'The whole organisation'
    case 'team':
      return `Team ${b.name}`
    case 'session':
      return b.scope_id ? `Every session of ${b.name}` : 'Every session'
  }
  return b.name
}

export function Budgets() {
  const { can } = useMe()
  const state = useApi<Budget[]>('/budgets', 15)
  const [adding, setAdding] = useState(false)
  return (
    <Page
      title="Budgets"
      lead="From 80 % of a budget the router looks more at the cost. At 100 % the gateway refuses new calls until the period ends."
      actions={
        can('admin') && (
          <Button tone="primary" onClick={() => setAdding(true)}>
            Set a budget
          </Button>
        )
      }
    >
      <Load state={state}>
        {(all) =>
          all.length === 0 ? (
            <Card>
              <p className="empty">No budget is set, so spending has no limit.</p>
            </Card>
          ) : (
            <div className="halves">
              {all.map((b) => (
                <Entry key={b.id} budget={b} onChange={state.reload} />
              ))}
            </div>
          )
        }
      </Load>
      {adding && (
        <BudgetForm
          onClose={() => setAdding(false)}
          onDone={() => {
            setAdding(false)
            state.reload()
          }}
        />
      )}
    </Page>
  )
}

function Entry({ budget: b, onChange }: { budget: Budget; onChange: () => void }) {
  const { can } = useMe()
  const each = b.scope === 'session'
  const used = Math.max(b.limit_usd ? b.usage.used_usd / b.limit_usd : 0, b.limit_tokens ? b.usage.used_tokens / b.limit_tokens : 0)
  return (
    <Card
      title={titleOf(b)}
      note={
        [b.limit_usd && money(b.limit_usd), b.limit_tokens && `${count(b.limit_tokens)} tokens`].filter(Boolean).join(' and ') +
        (each ? ' each' : ` ${periods[b.period]}`)
      }
      actions={
        can('admin') && (
          <Ask
            small
            tone="quiet"
            label="Remove"
            title={`Remove the budget: ${titleOf(b)}`}
            text={<p>Spending is then limited only by the other budgets.</p>}
            action={() => del(`/budgets/${b.id}`).then(onChange)}
          />
        )
      }
    >
      {each ? (
        <p className="quiet">Counted for each session on its own.</p>
      ) : (
        <div className="stack">
          <div className="row apart">
            <strong>{percent(used)} used</strong>
            {used >= 1 ? <Badge tone="critical">Nothing left</Badge> : used >= 0.8 ? <Badge tone="warning">Nearly used</Badge> : null}
          </div>
          <Meter value={used} tone={used >= 1 ? 'critical' : used >= 0.8 ? 'warning' : 'accent'} label={`${titleOf(b)}, share used`} />
          <Facts
            items={[
              !!b.limit_usd && ['Spent', money(b.usage.used_usd)],
              !!b.limit_tokens && ['Tokens', count(b.usage.used_tokens)],
              b.usage.held_usd >= 0.01 && ['Reserved for running calls', money(b.usage.held_usd)],
              !!b.resets_at && ['Starts again', dateTime(b.resets_at)],
            ]}
          />
        </div>
      )}
    </Card>
  )
}

function BudgetForm({ onClose, onDone }: { onClose: () => void; onDone: () => void }) {
  const agents = useApi<AgentRow[]>('/agents')
  const [form, setForm] = useState({ scope: 'organisation', scope_id: '', period: 'month', usd: '', tokens: '' })
  const { busy, error, run } = useAction()
  const set = (key: keyof typeof form) => (value: string) => setForm((old) => ({ ...old, [key]: value }))
  const teams = [...new Set((agents.data ?? []).map((a) => a.spec.team).filter(Boolean))].sort()
  const names = (agents.data ?? []).map((a) => [a.id, a.spec.name] as const)
  return (
    <Dialog title="Set a budget" onClose={onClose}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          run(() =>
            post('/budgets', {
              scope: form.scope,
              scope_id: form.scope_id,
              period: form.scope === 'session' ? '' : form.period,
              limit_usd: Number(form.usd) || 0,
              limit_tokens: Math.round(Number(form.tokens) || 0),
            }).then(onDone),
          )
        }}
      >
        <Choice
          label="For"
          value={form.scope}
          onChange={(scope) => setForm((old) => ({ ...old, scope, scope_id: '' }))}
          options={[
            ['organisation', 'The whole organisation'],
            ['team', 'A team'],
            ['agent', 'An agent'],
            ['session', 'Every single session'],
          ]}
        />
        {form.scope === 'team' && (
          <Choice
            label="Team"
            value={form.scope_id}
            onChange={set('scope_id')}
            options={[['', 'Choose one'], ...teams.map((t) => [t, t] as const)]}
          />
        )}
        {form.scope === 'agent' && (
          <Choice label="Agent" value={form.scope_id} onChange={set('scope_id')} options={[['', 'Choose one'], ...names]} />
        )}
        {form.scope === 'session' && (
          <Choice label="Of" value={form.scope_id} onChange={set('scope_id')} options={[['', 'All agents'], ...names]} />
        )}
        {form.scope !== 'session' && (
          <Choice
            label="Period"
            value={form.period}
            onChange={set('period')}
            options={Object.keys(periods).map((p) => [p, words(p)] as const)}
          />
        )}
        <div className="pair">
          <Text label="Limit in US dollars" type="number" value={form.usd} onChange={set('usd')} />
          <Text
            label="Limit in tokens"
            type="number"
            value={form.tokens}
            onChange={set('tokens')}
            hint="Useful for models on your own hardware."
          />
        </div>
        <p className="quiet">A budget for the same thing and the same period replaces the old one.</p>
        <Problem>{error}</Problem>
        <footer className="row end">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" tone="primary" disabled={busy || (!Number(form.usd) && !Number(form.tokens))}>
            Save
          </Button>
        </footer>
      </form>
    </Dialog>
  )
}
