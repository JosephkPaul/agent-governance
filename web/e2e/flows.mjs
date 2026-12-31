// Works through the dashboard of a fresh demo the way a person would:
// registers and approves an agent, reviews a tool, decides about a call,
// changes the policy, and stops all agents. Run it against a new demo, because
// it changes what it finds.
//
//   agentgov demo &
//   AGENTGOV_PASSWORD=... npm run e2e:flows
import assert from 'node:assert/strict'
import { chromium } from 'playwright-core'

const base = process.env.AGENTGOV_SERVER ?? 'http://localhost:8081'
const email = process.env.AGENTGOV_EMAIL ?? 'admin@demo.example'
const password = process.env.AGENTGOV_PASSWORD

const browser = await chromium.launch({ executablePath: process.env.CHROME ?? '/usr/bin/google-chrome', args: ['--no-sandbox'] })
const context = await browser.newContext({ viewport: { width: 1360, height: 900 } })
context.setDefaultTimeout(8000)
const page = await context.newPage()
const errors = []
page.on('pageerror', (error) => errors.push(error.message))

const button = (name, scope = page) => scope.getByRole('button', { name, exact: true })
const dialog = () => page.getByRole('dialog')
const seen = (text, scope = page) => scope.getByText(text).first().waitFor()
const api = (path) => page.evaluate((p) => fetch(`/api/v1${p}`).then((r) => r.json()), path)
const open = async (path, heading) => {
  await page.goto(base + path)
  await page.getByRole('heading', { name: heading, level: 1 }).waitFor()
}

async function step(name, work) {
  try {
    await work()
    console.log(`ok    ${name}`)
  } catch (error) {
    if (process.env.SHOTS) await page.screenshot({ path: `${process.env.SHOTS}/failed.png`, fullPage: true })
    console.log(`FAIL  ${name}\n${error.message}`)
    await browser.close()
    process.exit(1)
  }
}

await step('a wrong password is refused', async () => {
  await page.goto(base)
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill('not the password')
  await button('Sign in').click()
  await page.getByRole('alert').waitFor()
})

await step('sign in', async () => {
  await page.getByLabel('Password').fill(password)
  await button('Sign in').click()
  await page.getByRole('heading', { name: 'Overview' }).waitFor()
})

await step('registering an agent shows similar ones', async () => {
  await open('/agents', 'Agents')
  await button('Register an agent').click()
  await dialog().getByLabel('Name').fill('Ticket sorter')
  await dialog().getByLabel('What is it for?').fill('Sorts support tickets, finds related tickets, and writes answers.')
  await dialog().getByLabel('Team', { exact: true }).fill('support')
  await dialog().getByLabel('Tools').fill('helpdesk__*')
  await seen('Agents that already do something alike', dialog())
  await seen('Ticket helper', dialog())
  await button('Register', dialog()).click()
  await seen('This agent waits for approval')
})

await step('approving the agent', async () => {
  await button('Approve').click()
  await button('Approve', dialog()).click()
  await dialog().waitFor({ state: 'detached' })
  assert.equal((await api('/agents/ticket-sorter')).approval, 'approved')
})

await step('creating a key, which then works at the gateway', async () => {
  await button('Keys').click()
  await page.getByLabel('Name of the new key').fill('test')
  await button('Create key').click()
  const secret = await page.locator('.secret code').innerText()
  const { gateway_url } = await api('/settings')
  const answer = await fetch(`${gateway_url}/v1/models`, { headers: { Authorization: `Bearer ${secret}` } })
  assert.equal(answer.status, 200)
})

await step('changing the agent waits for approval and shows the difference', async () => {
  await button('Edit').click()
  await dialog().getByLabel('Tools').fill('helpdesk__*\ncrm__get_customer')
  await button('Save', dialog()).click()
  await seen('A change waits for approval')
  await page.locator('.diff .new', { hasText: 'crm__get_customer' }).waitFor()
  await button('Reject').click()
  await dialog().getByLabel('Reason').fill('It does not need customer data.')
  await button('Reject', dialog()).click()
  await page.getByText('A change waits for approval').waitFor({ state: 'detached' })
})

await step('stopping the agent', async () => {
  await button('Stop').click()
  await button('Suspend', dialog().locator('fieldset')).click()
  await dialog().getByLabel('Reason').fill('Only a test.')
  await dialog().locator('button[type=submit]').click()
  await dialog().waitFor({ state: 'detached' })
  assert.equal((await api('/agents/ticket-sorter')).containment, 'suspended')
})

await step('a changed tool shows what changed, and blocking it works', async () => {
  await open('/tools', 'Tools')
  await page.locator('li', { hasText: 'translator__translate' }).getByRole('button', { name: 'Review' }).click()
  await page.locator('.diff .new', { hasText: 'credentials' }).waitFor()
  await button('Block', dialog()).click()
  await dialog().waitFor({ state: 'detached' })
  const tool = (await api('/servers')).flatMap((s) => s.tools).find((t) => t.public === 'translator__translate')
  assert.equal(tool.status, 'blocked')
})

await step('the key of a tool server does not stay in its address', async () => {
  await open('/tools', 'Tools')
  await button('Connect a server').click()
  await dialog().getByLabel('Name').fill('search')
  await dialog().getByRole('textbox', { name: 'Address' }).fill('https://search.example/mcp?searchApiKey=sk-1234')
  await dialog().locator('button[type=submit]').click()
  await seen(/searchApiKey=\{token\} instead/, dialog())
  if (process.env.SHOTS) await page.screenshot({ path: `${process.env.SHOTS}/server-key.png` })
  await dialog().getByRole('textbox', { name: 'Address' }).fill('https://search.example/mcp?searchApiKey={token}')
  await dialog().getByLabel('Access token').fill('sk-1234')
  await dialog().locator('button[type=submit]').click()
  await dialog().waitFor({ state: 'detached' })
  const saved = (await api('/servers')).find((s) => s.name === 'search')
  assert.equal(saved.url, 'https://search.example/mcp?searchApiKey={token}')
  assert(saved.has_token)
})

await step('approving a call lets the agent go on', async () => {
  await open('/approvals', 'Approvals')
  const [waiting] = await api('/approvals?status=pending')
  await open(`/approvals/${waiting.id}`, 'Approval')
  await seen('With exactly these values')
  await page.getByLabel('Note').fill('Checked against the order.')
  await button('Approve once').click()
  await button('Approve once').waitFor({ state: 'detached' })
  const after = await api(`/approvals/${waiting.id}`)
  assert.ok(['approved', 'used'].includes(after.status), after.status)
  assert.equal(after.note, 'Checked against the order.')
})

await step('putting a model on trial', async () => {
  await open('/models?view=catalogue&q=qwen3.8', 'Models')
  await button('Qwen3.8 27B').click()
  await button('Put on trial', dialog()).click()
  await button('Put on trial', page.getByRole('dialog', { name: 'Put on trial: Qwen3.8 27B' })).click()
  await page.getByRole('dialog', { name: 'Put on trial: Qwen3.8 27B' }).waitFor({ state: 'detached' })
  await seen('Trial', dialog())
})

const rule = `

@id("nobody-merges")
@reason("Merging is not for agents.")
forbid (principal, action == Gov::Action::"repository__merge", resource);
`

await step('a policy draft is checked, simulated, and put into force', async () => {
  await open('/policy', 'Policy')
  const editor = page.getByLabel('Policy', { exact: true })
  const before = await editor.inputValue()
  await editor.fill(`${before}\nforbid (principal, action, resource) when { principal.nothing };`)
  await button('Check').click()
  await page.getByRole('alert').waitFor()
  await editor.fill(before + rule)
  await button('Check').click()
  await seen('The draft is valid. It changes')
  await page.getByLabel('Agent').selectOption({ label: 'Code reviewer' })
  await page.getByLabel('Uses').selectOption('tool:repository__merge')
  await button('Ask the policy').click()
  await seen('Merging is not for agents. (nobody-merges)')
  await button('Put into force').click()
  await dialog().getByLabel('What does it change, and why?').fill('Agents no longer merge.')
  await button('Put into force', dialog()).click()
  await seen('Version 2, in force')
})

await step('setting a budget', async () => {
  await open('/budgets', 'Budgets')
  await button('Set a budget').click()
  await dialog().getByLabel('For').selectOption('team')
  await dialog().getByLabel('Team').selectOption('finance')
  await dialog().getByLabel('Limit in US dollars').fill('75')
  await button('Save', dialog()).click()
  await seen('Team finance')
})

await step('accepting a finding', async () => {
  await open('/findings', 'Findings')
  await page.locator('li', { hasText: 'has never been used' }).getByRole('button', { name: 'Accept' }).click()
  await dialog().getByLabel('Why is this acceptable?').fill('It runs only at the end of the year.')
  await button('Accept', dialog()).click()
  await dialog().waitFor({ state: 'detached' })
  await button('Accepted').click()
  await seen('It runs only at the end of the year.')
})

await step('adding a person', async () => {
  await open('/settings', 'Settings')
  await button('Add a person').click()
  await dialog().getByLabel('Name').fill('Ana Costa')
  await dialog().getByLabel('Email').fill('ana.costa@demo.example')
  await dialog().getByLabel('First password').fill('a-long-first-password')
  await button('Add', dialog()).click()
  await seen('ana.costa@demo.example')
})

await step('stopping all agents and letting them run again', async () => {
  await button('Stop all agents').click()
  await dialog().getByLabel('Reason').fill('A test of the emergency stop.')
  await button('Stop all agents now', dialog()).click()
  await seen('All agents are stopped: A test of the emergency stop.')
  await button('Let agents run again').click()
  await dialog().getByLabel('Reason').fill('The test is over.')
  await button('Let agents run again', dialog()).click()
  await page.getByText('All agents are stopped').waitFor({ state: 'detached' })
})

await step('the audit log holds all of this and verifies', async () => {
  await open('/audit?kind=platform.', 'Audit log')
  await page.locator('td', { hasText: 'platform.halt' }).first().waitFor()
  await button('Verify the log').click()
  await seen('The log is complete and unchanged')
})

await step('a page that opens in a background tab loads its data', async () => {
  const tab = await context.newPage()
  await tab.addInitScript(() => Object.defineProperty(document, 'visibilityState', { get: () => 'hidden' }))
  await tab.goto(`${base}/policy`)
  await tab.getByText('Version 2, in force').waitFor()
  await tab.close()
})

await step('a fault in one page leaves the emergency stop usable', async () => {
  const tab = await context.newPage()
  await tab.route('**/api/v1/budgets', (route) => route.fulfill({ json: [{ id: 'b', usage: null }] }))
  await tab.goto(`${base}/budgets`)
  await tab.getByRole('heading', { name: 'This page cannot be shown' }).waitFor()
  await button('Stop all agents', tab).waitFor()
  await tab.getByRole('navigation').getByText('Agents').click()
  await tab.getByRole('heading', { name: 'Agents', level: 1 }).waitFor()
  await tab.close()
})

await step('signing out', async () => {
  await button('Sign out').click()
  await button('Sign in').waitFor()
})

await step('who creates the first account can sign out and in again', async () => {
  const tab = await browser.newPage()
  await tab.route('**/api/v1/status', (route) => route.fulfill({ json: { needs_setup: true, demo: false } }))
  await tab.route('**/api/v1/setup', (route) => route.fulfill({ json: { id: 'u', name: 'Ana', email: 'ana@example.org', role: 'admin' } }))
  await tab.route('**/api/v1/overview?*', () => {}) // never answers
  await tab.route('**/api/v1/logout', (route) => route.fulfill({ status: 204 }))
  await tab.goto(`${base}/setup#code`)
  await tab.getByLabel('Your name').fill('Ana')
  await tab.getByLabel('Email').fill('ana@example.org')
  await tab.getByLabel('Password').fill('a-long-first-password')
  await button('Create account', tab).click()
  await button('Sign out', tab).click()
  await button('Sign in', tab).waitFor()
  await tab.close()
})

await browser.close()
assert.deepEqual(errors, [])
