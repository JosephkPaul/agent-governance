import { ChartCard, Matrix, Ranges } from '../charts'
import { reasons } from '../labels'
import { useApi } from '../lib/api'
import { ago, count, money, percent, shortModel, words } from '../lib/format'
import { useQuery } from '../lib/router'
import type { Advice, Cell, Routing } from '../lib/types'
import { Badge, Card, Empty, Load, Page, Switcher, Table, type Tone } from '../ui'

const ranges = [
  ['30', '30 days'],
  ['90', '90 days'],
  ['365', '1 year'],
] as const

export function RoutingPage() {
  const [days, setDays] = useQuery('days', '30')
  const [task, setTask] = useQuery('task')
  const state = useApi<Routing>(`/routing?days=${days}`, 60)
  return (
    <Page
      title="Routing"
      lead="Which model solves which kind of task, learned from the results of your own agents."
      actions={<Switcher label="Period" value={days as (typeof ranges)[number][0]} options={ranges} onChange={setDays} />}
    >
      <Load state={state}>
        {({ analysis, decisions }) => {
          const chosen = analysis.cells.some((c) => c.task === task) ? task : (analysis.cells[0]?.task ?? '')
          const cells = analysis.cells.filter((c) => c.task === chosen)
          if (analysis.cells.length === 0) {
            return (
              <Card>
                <Empty>As soon as agents have finished some work, this page shows which model is best for what.</Empty>
              </Card>
            )
          }
          return (
            <div className={`stack ${state.loading ? 'stale' : ''}`}>
              <AdviceList advice={analysis.advice} />
              <ChartCard
                title="Solved tasks by model"
                note="The number below each rate counts the sessions behind it. A gray field shows what the router expects of a model that has no results yet."
                chart={<Matrix cells={analysis.cells} task={chosen} onTask={setTask} />}
                table={<CellTable cells={analysis.cells} withTask />}
              />
              {chosen && (
                <div className="halves">
                  <ChartCard
                    title={`${words(chosen)}: how sure are the rates?`}
                    note="The dot is the rate of solved tasks. The line shows where the true rate lies with a probability of 95 %."
                    chart={cells.some((c) => c.sessions > 0) ? <Ranges cells={cells} /> : <Empty>No results for this task yet.</Empty>}
                    table={<CellTable cells={cells} />}
                  />
                  <Card flush title={`${words(chosen)}: what does a solved task cost?`} note="A cheap model that fails often is not cheap.">
                    <CellTable cells={cells.filter((c) => c.sessions > 0)} />
                  </Card>
                </div>
              )}
              <Card flush title="Latest decisions">
                <Table
                  rows={decisions}
                  id={(d) => d.id}
                  href={(d) => `/sessions/${d.session_id}`}
                  columns={[
                    { head: 'Agent', cell: (d) => d.agent },
                    { head: 'Task', cell: (d) => words(d.task) },
                    {
                      head: 'Model',
                      cell: (d) => (
                        <>
                          {shortModel(d.model_id)}
                          {d.previous && d.previous !== d.model_id && <small> after {shortModel(d.previous)}</small>}
                        </>
                      ),
                    },
                    { head: 'Why', cell: (d) => reasons[d.reason] ?? d.reason },
                    { head: 'When', cell: (d) => ago(d.at) },
                  ]}
                />
              </Card>
            </div>
          )
        }}
      </Load>
    </Page>
  )
}

const kinds: Record<Advice['kind'], [Tone, string]> = {
  better: ['good', 'Better'],
  cheaper: ['good', 'Cheaper'],
  promising: ['info', 'Promising'],
  wait: ['neutral', 'Too early'],
}

function AdviceList({ advice }: { advice: Advice[] }) {
  if (advice.length === 0) return null
  return (
    <Card
      title="What the results suggest"
      note="The router takes them into account by itself. Name a model for a task in the configuration only if you want to decide it yourself."
    >
      <ul className="list">
        {advice.map((a) => (
          <li key={a.task + a.kind + a.model_id}>
            <div className="row">
              <Badge tone={kinds[a.kind][0]}>{kinds[a.kind][1]}</Badge>
              <strong>{words(a.task)}</strong>
            </div>
            <p>{a.text}</p>
          </li>
        ))}
      </ul>
    </Card>
  )
}

const perSolved = (c: Cell) => (c.success > 0 ? c.cost_per_solved : Number.POSITIVE_INFINITY)

function CellTable({ cells, withTask }: { cells: Cell[]; withTask?: boolean }) {
  return (
    <Table
      rows={cells}
      id={(c) => c.task + c.model_id}
      empty="No results yet."
      columns={[
        ...(withTask ? [{ head: 'Task', cell: (c: Cell) => words(c.task), sort: (c: Cell) => c.task }] : []),
        { head: 'Model', cell: (c) => shortModel(c.model_id), sort: (c) => c.model_id },
        { head: 'Solved', cell: (c) => (c.sessions ? percent(c.success) : ''), sort: (c) => c.success, right: true },
        { head: 'Sessions', cell: (c) => count(c.sessions), sort: (c) => c.sessions, right: true },
        {
          head: 'Per solved task',
          cell: (c) => c.sessions > 0 && (c.success > 0 ? money(c.cost_per_solved) : 'none solved'),
          sort: perSolved,
          right: true,
        },
        { head: 'Steps', cell: (c) => (c.sessions ? c.steps.toFixed(1) : ''), sort: (c) => c.steps, right: true },
      ]}
    />
  )
}
