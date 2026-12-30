import { useEffect, useState } from 'react'
import { post, put, useAction } from '../lib/api'
import { percent, words } from '../lib/format'
import type { Agent, Spec } from '../lib/types'
import { Button, Check, Choice, Field, Problem, Text } from '../ui'

export const tasks = [
  'code_edit',
  'code_debug',
  'code_review',
  'tool_action',
  'web_research',
  'data_analysis',
  'documents',
  'writing',
  'question',
  'planning',
] as const

const classes: [string, string][] = [
  ['public', 'Anybody may see it'],
  ['internal', 'For people of the organisation'],
  ['confidential', 'For a few people, such as customer data'],
  ['restricted', 'Regulated or very sensitive'],
]

export const blank: Spec = {
  name: '',
  purpose: '',
  sponsor: '',
  owner: '',
  team: '',
  environment: 'production',
  risk_tier: 'medium',
  data_classes: ['internal'],
  models: [],
  tools: [],
  default_task: '',
  framework: '',
  repository: '',
}

const lines = (text: string) =>
  text
    .split(/[\n,]/)
    .map((line) => line.trim())
    .filter(Boolean)

interface Similar {
  agent: Agent
  score: number
}

// AgentForm edits a registration. Before a new agent is saved it shows agents
// that already do something alike.
export function AgentForm({
  start,
  id,
  submit,
  onSave,
  onClose,
}: {
  start: Spec
  id?: string
  submit: string
  onSave: (spec: Spec) => unknown
  onClose: () => void
}) {
  const [spec, setSpec] = useState(start)
  const [models, setModels] = useState(start.models.join('\n'))
  const [tools, setTools] = useState(start.tools.join('\n'))
  const [similar, setSimilar] = useState<Similar[]>([])
  const { busy, error, run } = useAction()
  const set = <K extends keyof Spec>(key: K, value: Spec[K]) => setSpec((old) => ({ ...old, [key]: value }))
  const text = (key: 'name' | 'purpose' | 'sponsor' | 'owner' | 'team' | 'framework' | 'repository') => ({
    value: spec[key],
    onChange: (value: string) => set(key, value),
  })

  useEffect(() => {
    if (id || spec.purpose.trim().length < 10) return
    const timer = setTimeout(() => {
      post<Similar[]>('/agents/similar', { ...spec, models: lines(models), tools: lines(tools) }).then(setSimilar, () => setSimilar([]))
    }, 500)
    return () => clearTimeout(timer)
  }, [id, spec, models, tools])

  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        run(async () => {
          const next = { ...spec, models: lines(models), tools: lines(tools) }
          if (id) await put(`/agents/${id}`, next)
          await onSave(next)
        })
      }}
    >
      <Text label="Name" {...text('name')} required autoFocus />
      <Text
        label="What is it for?"
        {...text('purpose')}
        lines={2}
        required
        hint="One or two sentences. People and the search for duplicates rely on them."
      />
      {similar.length > 0 && (
        <div className="hint-box">
          <strong>Agents that already do something alike</strong>
          <ul>
            {similar.map(({ agent, score }) => (
              <li key={agent.id}>
                <a href={`/agents/${agent.slug}`} target="_blank" rel="noreferrer">
                  {agent.spec.name}
                </a>{' '}
                ({percent(score)} alike): {agent.spec.purpose}
              </li>
            ))}
          </ul>
        </div>
      )}
      <div className="pair">
        <Text
          label="Who answers for it?"
          type="email"
          {...text('sponsor')}
          required
          hint="The person who is responsible for what it does."
        />
        <Text label="Technical contact" type="email" {...text('owner')} required />
        <Text label="Team" {...text('team')} required />
      </div>
      <div className="pair">
        <Choice
          label="Environment"
          value={spec.environment}
          options={['development', 'staging', 'production'].map((v) => [v, words(v)] as const)}
          onChange={(v) => set('environment', v)}
        />
        <Choice
          label="Risk"
          value={spec.risk_tier}
          options={['low', 'medium', 'high'].map((v) => [v, words(v)] as const)}
          onChange={(v) => set('risk_tier', v)}
          hint="With high risk, a person approves every change that the agent makes."
        />
        <Choice
          label="Usual task"
          value={spec.default_task}
          options={[['', 'Recognised from each request'], ...tasks.map((v) => [v, words(v)] as const)]}
          onChange={(v) => set('default_task', v)}
          hint="The router chooses better when it knows the task."
        />
      </div>
      <Field label="Data that it handles">
        {() => (
          <div className="pair">
            {classes.map(([key, hint]) => (
              <Check
                key={key}
                label={words(key)}
                hint={hint}
                value={spec.data_classes.includes(key)}
                onChange={(on) => set('data_classes', on ? [...spec.data_classes, key] : spec.data_classes.filter((c) => c !== key))}
              />
            ))}
          </div>
        )}
      </Field>
      <div className="pair">
        <Text
          label="Tools"
          value={tools}
          onChange={setTools}
          lines={4}
          mono
          placeholder={'github__get_*\ntickets__add_comment'}
          hint="One per line, * stands for anything. Empty means no tools."
        />
        <Text
          label="Models"
          value={models}
          onChange={setModels}
          lines={4}
          mono
          placeholder="alibaba/*"
          hint="One per line. Empty means every approved model, and the router chooses."
        />
      </div>
      <div className="pair">
        <Text label="Framework" {...text('framework')} />
        <Text label="Repository" {...text('repository')} />
      </div>
      <Problem>{error}</Problem>
      <footer className="row end">
        <Button onClick={onClose}>Cancel</Button>
        <Button type="submit" tone="primary" disabled={busy}>
          {submit}
        </Button>
      </footer>
    </form>
  )
}
