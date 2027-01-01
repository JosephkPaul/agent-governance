import { useState } from 'react'
import { HealthBadge, LicenceBadge, LifecycleBadge } from '../labels'
import { del, post, put, useAction, useApi } from '../lib/api'
import { ago, count, money, percent, person, shortModel, words } from '../lib/format'
import { useQuery } from '../lib/router'
import type { BackendRow, Lifecycle, Model, Card as ModelCard } from '../lib/types'
import { useMe } from '../session'
import { Ask, Button, Card, Check, Choice, Dialog, Facts, Load, Page, Problem, Switcher, Table, Text } from '../ui'

interface Catalogue {
  models: Model[]
  upgrades: { from: string; to: string; gain: number }[]
}

const views = [
  ['', 'In use'],
  ['catalogue', 'Catalogue'],
  ['servers', 'Servers'],
] as const

export function Models() {
  const { can } = useMe()
  const [view, setView] = useQuery('view')
  const [open, setOpen] = useQuery('model')
  const catalogue = useApi<Catalogue>('/models', 60)
  const { busy, error, run } = useAction()
  const shown = catalogue.data?.models.find((m) => m.id === open)
  return (
    <Page
      title="Models"
      lead="Open models that your agents may use, what else exists, and where the models run."
      actions={
        can('operator') &&
        view !== 'servers' && (
          <Button disabled={busy} onClick={() => run(() => post('/models/sync').then(catalogue.reload))}>
            {busy ? 'Updating…' : 'Update the catalogue'}
          </Button>
        )
      }
    >
      <Problem>{error}</Problem>
      <div>
        <Switcher label="View" value={view as (typeof views)[number][0]} options={views} onChange={setView} />
      </div>
      {view === 'servers' ? (
        <Servers onChange={catalogue.reload} />
      ) : (
        <Load state={catalogue}>
          {(data) => (view === 'catalogue' ? <Everything data={data} onOpen={setOpen} /> : <InUse data={data} onOpen={setOpen} />)}
        </Load>
      )}
      {shown && (
        <Details
          model={shown}
          upgrade={catalogue.data?.upgrades.find((u) => u.from === open)?.to}
          onClose={() => setOpen('')}
          onChange={catalogue.reload}
        />
      )}
    </Page>
  )
}

const contextOf = (card: ModelCard) => (card.context ? count(card.context) : '')

function NameButton({ model, onOpen }: { model: Model; onOpen: (id: string) => void }) {
  return (
    <button type="button" className="as-link" onClick={() => onOpen(model.id)}>
      {model.card.name}
    </button>
  )
}

function InUse({ data, onOpen }: { data: Catalogue; onOpen: (id: string) => void }) {
  const rows = data.models.filter(
    (m) => m.servers.length > 0 || (m.lifecycle !== 'available' && m.lifecycle !== 'blocked') || m.usage.calls > 0,
  )
  const next = new Map(data.upgrades.map((u) => [u.from, u.to]))
  return (
    <Card flush>
      <Table
        rows={rows}
        id={(m) => m.id}
        empty="No model is in use yet. Connect a model server, and its models appear here."
        start={{ by: 5, down: true }}
        columns={[
          { head: 'Model', cell: (m) => <NameButton model={m} onOpen={onOpen} />, sort: (m) => m.card.name },
          { head: 'State', cell: (m) => <LifecycleBadge value={m.lifecycle} />, sort: (m) => m.lifecycle },
          { head: 'Licence', cell: (m) => <LicenceBadge value={m.class} />, sort: (m) => m.class },
          { head: 'Servers', cell: (m) => m.servers.join(', ') || <span className="quiet">none</span> },
          { head: 'Calls, 30 days', cell: (m) => count(m.usage.calls), sort: (m) => m.usage.calls, right: true },
          { head: 'Cost, 30 days', cell: (m) => money(m.usage.cost_usd), sort: (m) => m.usage.cost_usd, right: true },
          {
            head: 'Successor',
            cell: (m) => {
              const to = next.get(m.id)
              return (
                to && (
                  <button type="button" className="as-link" onClick={() => onOpen(to)}>
                    {shortModel(to)}
                  </button>
                )
              )
            },
          },
        ]}
      />
    </Card>
  )
}

function Everything({ data, onOpen }: { data: Catalogue; onOpen: (id: string) => void }) {
  const [search, setSearch] = useQuery('q')
  const [licence, setLicence] = useQuery('licence', 'free')
  const [kind, setKind] = useQuery('kind', 'chat')
  const words = search.toLowerCase().split(/\s+/).filter(Boolean)
  const rows = data.models.filter((m) => {
    const text = `${m.id} ${m.card.name} ${m.card.license ?? ''}`.toLowerCase()
    return (
      m.card.kind === kind &&
      (licence === 'all' || (licence === 'free' ? m.class === 'open_source' || m.class === 'permissive' : m.class === licence)) &&
      words.every((w) => text.includes(w))
    )
  })
  return (
    <>
      <div className="filters">
        <Text label="Search" type="search" value={search} onChange={setSearch} placeholder="Name, lab, or licence" />
        <Choice
          label="Licence"
          value={licence}
          onChange={setLicence}
          options={[
            ['free', 'Open source and permissive'],
            ['open_source', 'Open source only'],
            ['restricted', 'Restricted'],
            ['unknown', 'Unknown'],
            ['all', 'All'],
          ]}
        />
        <Choice
          label="Kind"
          value={kind}
          onChange={setKind}
          options={[
            ['chat', 'Chat models'],
            ['embedding', 'Embedding models'],
          ]}
        />
      </div>
      <Card flush>
        <Table
          rows={rows}
          id={(m) => m.id}
          empty="No model matches."
          start={{ by: 2, down: true }}
          columns={[
            { head: 'Model', cell: (m) => <NameButton model={m} onOpen={onOpen} />, sort: (m) => m.card.name },
            { head: 'Lab', cell: (m) => m.lab, sort: (m) => m.lab },
            { head: 'Released', cell: (m) => m.card.released, sort: (m) => m.card.released ?? '', right: true },
            { head: 'Licence', cell: (m) => <LicenceBadge value={m.class} />, sort: (m) => m.class },
            { head: 'State', cell: (m) => <LifecycleBadge value={m.lifecycle} />, sort: (m) => m.lifecycle },
            { head: 'Context', cell: (m) => contextOf(m.card), sort: (m) => m.card.context ?? 0, right: true },
            { head: 'Skill', cell: (m) => (skill(m) ? percent(skill(m)) : ''), sort: skill, right: true },
            {
              head: 'Price in / out',
              cell: (m) => m.card.price && `${money(m.card.price.in)} / ${money(m.card.price.out)}`,
              sort: (m) => m.card.price?.out ?? 0,
              right: true,
            },
          ]}
        />
      </Card>
      <p className="note">
        Skill is the expected success on ordinary tasks, estimated from published results. Once your agents use a model, their own results
        count instead. Prices are reference prices for a million tokens. The catalogue comes from models.dev.
      </p>
    </>
  )
}

// skill averages what published results say about a model.
function skill(m: Model): number {
  const all = m.card.benchmarks?.length ? Object.values(m.skill) : []
  return all.length ? all.reduce((n, v) => n + v, 0) / all.length : 0
}

const decisions: Record<Lifecycle, [to: Lifecycle, label: string][]> = {
  available: [
    ['trial', 'Put on trial'],
    ['approved', 'Approve'],
    ['blocked', 'Block'],
  ],
  trial: [
    ['approved', 'Approve'],
    ['available', 'End the trial'],
    ['blocked', 'Block'],
  ],
  approved: [
    ['deprecated', 'Replace step by step'],
    ['blocked', 'Block'],
  ],
  deprecated: [
    ['approved', 'Approve again'],
    ['blocked', 'Block'],
  ],
  blocked: [['available', 'Remove the block']],
}

function Details({ model: m, upgrade, onClose, onChange }: { model: Model; upgrade?: string; onClose: () => void; onChange: () => void }) {
  const { can } = useMe()
  const { card } = m
  const abilities = [card.tools && 'tools', card.reasoning && 'reasoning', ...(card.inputs ?? []).filter((i) => i !== 'text')].filter(
    Boolean,
  )
  return (
    <Dialog wide title={card.name} onClose={onClose}>
      <div className="stack">
        <div className="row">
          <LifecycleBadge value={m.lifecycle} />
          <LicenceBadge value={m.class} />
          <span className="mono">{m.id}</span>
        </div>
        <Facts
          items={[
            ['Licence', card.license],
            ['Released', card.released],
            ['Context', card.context && `${count(card.context)} tokens`],
            ['Longest answer', card.max_output && `${count(card.max_output)} tokens`],
            ['Can handle', abilities.join(', ') || 'text'],
            [
              'Reference price',
              card.price && `${money(card.price.in)} in, ${money(card.price.cached)} cached, ${money(card.price.out)} out`,
            ],
            [
              'Weights',
              card.weights && (
                <a key="w" href={card.weights} target="_blank" rel="noreferrer">
                  {card.weights.replace(/^https?:\/\//, '')}
                </a>
              ),
            ],
            ['Runs on', m.servers.join(', ')],
            !!m.decided_by && ['Decided by', `${person(m.decided_by)}${m.note ? `: ${m.note}` : ''}`],
            !!upgrade && ['Has a successor', upgrade],
          ]}
        />
        {skill(m) > 0 && (
          <div>
            <h3>Expected success from published results</h3>
            <p>
              {Object.entries(m.skill)
                .map(([name, value]) => `${words(name)} ${percent(value)}`)
                .join(', ')}
            </p>
          </div>
        )}
        {!!card.benchmarks?.length && (
          <details>
            <summary>{card.benchmarks.length} published results</summary>
            <Table
              rows={card.benchmarks}
              id={(b) => b.name + b.score}
              columns={[
                { head: 'Test', cell: (b) => b.name },
                { head: 'Score', cell: (b) => b.score, right: true },
              ]}
            />
          </details>
        )}
        {can('approver') && (
          <div className="row">
            {decisions[m.lifecycle].map(([to, label]) => (
              <Ask
                key={to}
                tone={to === 'blocked' ? 'danger' : to === 'approved' ? 'primary' : undefined}
                label={label}
                title={`${label}: ${card.name}`}
                text={
                  (m.class === 'restricted' || m.class === 'unknown') &&
                  to !== 'blocked' && (
                    <p>
                      The licence of this model is {m.class === 'unknown' ? 'not known' : 'restricted'}. The default policy refuses it even
                      after an approval.
                    </p>
                  )
                }
                reason="Note"
                optional
                action={(note) => post('/models/decide', { id: m.id, state: to, note }).then(onChange)}
              />
            ))}
          </div>
        )}
      </div>
    </Dialog>
  )
}

function Servers({ onChange }: { onChange: () => void }) {
  const { can } = useMe()
  const state = useApi<BackendRow[]>('/backends', 15)
  const [editing, setEditing] = useState<BackendRow | 'new'>()
  const { busy, error, run } = useAction()
  const changed = () => {
    state.reload()
    onChange()
  }
  return (
    <>
      <div className="row">
        {can('admin') && (
          <Button tone="primary" onClick={() => setEditing('new')}>
            Connect a server
          </Button>
        )}
        {can('operator') && (
          <Button disabled={busy} onClick={() => run(() => post('/backends/refresh').then(changed))}>
            Look for models now
          </Button>
        )}
      </div>
      <Problem>{error}</Problem>
      <Load state={state}>
        {(all) =>
          all.length === 0 ? (
            <Card>
              <p className="empty">Connect Ollama, vLLM, SGLang, llama.cpp, or any other server with an OpenAI-compatible address.</p>
            </Card>
          ) : (
            all.map((b) => (
              <Card
                key={b.id}
                flush
                title={b.name}
                note={b.base_url}
                actions={
                  <>
                    <HealthBadge healthy={b.healthy} enabled={b.enabled} detail={b.status_detail} />
                    {can('admin') && b.managed_by !== 'config' && (
                      <Button small onClick={() => setEditing(b)}>
                        Edit
                      </Button>
                    )}
                  </>
                }
              >
                <div className="inset">
                  <Facts
                    items={[
                      ['Runs on', b.self_hosted ? 'Your own hardware' : 'A provider'],
                      ['Checked', ago(b.checked_at)],
                      ['Calls at the same time', b.max_concurrency ? count(b.max_concurrency) : 'no limit'],
                      ['Managed in', b.managed_by === 'config' ? 'the configuration file' : 'this dashboard'],
                      !!b.status_detail && ['Problem', b.status_detail],
                    ]}
                  />
                </div>
                <Table
                  rows={b.deployments}
                  id={(d) => d.id}
                  empty="This server offers no model yet."
                  columns={[
                    {
                      head: 'Model on the server',
                      cell: (d) => <span className="mono">{d.upstream_name}</span>,
                      sort: (d) => d.upstream_name,
                    },
                    {
                      head: 'Recognised as',
                      cell: (d) => (
                        <>
                          {d.model_id}
                          {(d.no_tools || d.no_images) && (
                            <div className="quiet">
                              {[d.no_tools && 'cannot call tools', d.no_images && 'cannot read pictures'].filter(Boolean).join(' and ')} on
                              this server
                            </div>
                          )}
                        </>
                      ),
                      sort: (d) => d.model_id,
                    },
                    {
                      head: 'Context',
                      cell: (d) => (d.context_window ? count(d.context_window) : 'unknown'),
                      sort: (d) => d.context_window,
                      right: true,
                    },
                    {
                      head: 'Price in / out',
                      cell: (d) =>
                        d.price_source !== 'none' ? `${money(d.price.in)} / ${money(d.price.out)}` : b.self_hosted ? 'free' : 'unknown',
                      right: true,
                    },
                  ]}
                />
              </Card>
            ))
          )
        }
      </Load>
      {editing && (
        <ServerForm
          server={editing === 'new' ? undefined : editing}
          onClose={() => setEditing(undefined)}
          onDone={() => {
            setEditing(undefined)
            changed()
          }}
        />
      )}
    </>
  )
}

function ServerForm({ server, onClose, onDone }: { server?: BackendRow; onClose: () => void; onDone: () => void }) {
  const [form, setForm] = useState({
    name: server?.name ?? '',
    kind: server?.kind ?? 'ollama',
    base_url: server?.base_url ?? 'http://localhost:11434',
    api_key: '',
    self_hosted: server?.self_hosted ?? true,
    enabled: server?.enabled ?? true,
    max_concurrency: String(server?.max_concurrency || ''),
  })
  const { busy, error, run } = useAction()
  const set = <K extends keyof typeof form>(key: K, value: (typeof form)[K]) => setForm((old) => ({ ...old, [key]: value }))
  const save = () => {
    const body = {
      ...form,
      api_key: form.api_key || (server ? null : ''),
      max_concurrency: Number(form.max_concurrency) || 0,
      apis: server?.apis ?? [],
    }
    return (server ? put(`/backends/${server.id}`, body) : post('/backends', body)).then(onDone)
  }
  return (
    <Dialog title={server ? `Edit ${server.name}` : 'Connect a model server'} onClose={onClose}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          run(save)
        }}
      >
        <Text label="Name" value={form.name} onChange={(v) => set('name', v)} required autoFocus />
        <Choice
          label="Kind"
          value={form.kind}
          options={[
            ['ollama', 'Ollama'],
            ['openai', 'OpenAI-compatible, such as vLLM, SGLang, llama.cpp, or a provider'],
          ]}
          onChange={(v) => set('kind', v)}
        />
        <Text label="Address" value={form.base_url} onChange={(v) => set('base_url', v)} required hint="Without /v1." />
        <Text
          label="API key"
          type="password"
          value={form.api_key}
          onChange={(v) => set('api_key', v)}
          autoComplete="off"
          hint={server?.has_key ? 'A key is stored. Leave this empty to keep it.' : 'Only if the server needs one. It is stored encrypted.'}
        />
        <Text
          label="Calls at the same time"
          type="number"
          value={form.max_concurrency}
          onChange={(v) => set('max_concurrency', v)}
          hint="Empty for no limit."
        />
        <Check
          label="Runs on our own hardware"
          hint="Agents with confidential data may only use such servers."
          value={form.self_hosted}
          onChange={(v) => set('self_hosted', v)}
        />
        <Check label="Switched on" value={form.enabled} onChange={(v) => set('enabled', v)} />
        <Problem>{error}</Problem>
        <footer className="row apart">
          {server ? (
            <Ask
              tone="danger"
              label="Delete"
              title={`Delete ${server.name}`}
              text={<p>Running answers end. Sessions move to another server that has the model, or to another model.</p>}
              action={() => del(`/backends/${server.id}`).then(onDone)}
            />
          ) : (
            <span />
          )}
          <div className="row">
            <Button onClick={onClose}>Cancel</Button>
            <Button type="submit" tone="primary" disabled={busy}>
              {busy ? 'Connecting…' : 'Save'}
            </Button>
          </div>
        </footer>
      </form>
    </Dialog>
  )
}
