// Opens every page and form of a running platform in Chrome, at the width of a
// desktop and of a phone, and fails when one logs an error, misses a file, is
// wider than the screen, or has a button that is too small for its text.
//
//   agentgov demo &
//   AGENTGOV_PASSWORD=... npm run e2e
//
// With SHOTS=directory it also saves a picture of every page, in light and
// dark colors. Names of pages as arguments limit the check to these.
import { mkdir } from 'node:fs/promises'
import { chromium } from 'playwright-core'

const base = process.env.AGENTGOV_SERVER ?? 'http://localhost:8081'
const email = process.env.AGENTGOV_EMAIL ?? 'admin@demo.example'
const password = process.env.AGENTGOV_PASSWORD
const shots = process.env.SHOTS
const only = process.argv.slice(2)

const sizes = { desktop: { width: 1360, height: 900 }, phone: { width: 390, height: 844 } }
const pages = {
  overview: '/',
  agents: '/agents',
  findings: '/findings',
  approvals: '/approvals',
  models: '/models',
  catalogue: '/models?view=catalogue',
  'model-servers': '/models?view=servers',
  routing: '/routing',
  sessions: '/sessions',
  tools: '/tools',
  policy: '/policy',
  budgets: '/budgets',
  audit: '/audit',
  settings: '/settings',
}

async function visit(browser, size, colorScheme) {
  const context = await browser.newContext({ viewport: sizes[size], colorScheme })
  const page = await context.newPage()
  const problems = []
  let where = 'sign-in'
  const report = (text) => problems.push(`${size}, ${colorScheme}, ${where}: ${text}`)
  page.on('console', (message) => message.type() === 'error' && where !== 'sign-in' && report(message.text()))
  page.on('pageerror', (error) => report(error.message))
  page.on('response', (response) => response.status() >= 400 && where !== 'sign-in' && report(`${response.status()} ${response.url()}`))

  await page.goto(base)
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill(password)
  await page.getByRole('button', { name: 'Sign in' }).click()
  await page.getByRole('heading', { name: 'Overview' }).waitFor()

  const get = (path) => page.evaluate((path) => fetch(`/api/v1${path}`).then((r) => r.json()), path)
  const first = async (path) => (await get(path))[0]?.id
  const [agent, session, approval] = [await first('/agents'), await first('/sessions'), await first('/approvals')]
  const tool = (await get('/servers')).flatMap((s) => s.tools).sort((a, b) => Boolean(b.proposed_hash) - Boolean(a.proposed_hash))[0]?.id
  const model = (await get('/models')).models.sort((a, b) => (b.usage?.calls ?? 0) - (a.usage?.calls ?? 0))[0]?.id
  const details = {
    ...(agent && {
      agent: `/agents/${agent}`,
      'agent-permissions': `/agents/${agent}?view=permissions`,
      'agent-keys': `/agents/${agent}?view=keys`,
      'agent-history': `/agents/${agent}?view=history`,
    }),
    ...(session && { session: `/sessions/${session}` }),
    ...(approval && { approval: `/approvals/${approval}` }),
    'register-form': '/agents?register=new',
    ...(tool && { 'tool-form': `/tools?tool=${encodeURIComponent(tool)}` }),
    ...(model && { 'model-form': `/models?model=${encodeURIComponent(model)}` }),
  }
  for (const [name, path] of Object.entries({ ...pages, ...details })) {
    if (only.length && !only.includes(name)) continue
    where = name
    await page.goto(base + path)
    await page.locator('main h1').waitFor()
    await page.waitForLoadState('networkidle')
    const wide = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    if (wide > 0) report(`the page is ${wide} pixels wider than the screen`)
    const cut = await page.evaluate(() =>
      [...document.querySelectorAll('.button')].filter((b) => b.scrollWidth > b.clientWidth).map((b) => b.textContent),
    )
    if (cut.length) report(`too small for their text: ${cut.join(', ')}`)
    const form = await page.locator('dialog[open]').count()
    if (name.endsWith('-form') && !form) report('no form opened')
    if (shots) await page.screenshot({ path: `${shots}/${name}-${size}-${colorScheme}.png`, fullPage: !form })
  }
  await context.close()
  return problems
}

if (shots) await mkdir(shots, { recursive: true })
const browser = await chromium.launch({ executablePath: process.env.CHROME ?? '/usr/bin/google-chrome', args: ['--no-sandbox'] })
const runs = Object.keys(sizes).flatMap((size) => (shots ? ['light', 'dark'] : ['light']).map((scheme) => visit(browser, size, scheme)))
const problems = (await Promise.all(runs)).flat()
await browser.close()

for (const problem of problems) console.error(problem)
console.log(problems.length ? `${problems.length} problems` : 'Every page works.')
process.exit(problems.length ? 1 : 0)
