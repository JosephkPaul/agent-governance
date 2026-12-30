// Takes the pictures of the documentation from a running demo:
//
//   agentgov demo &
//   AGENTGOV_PASSWORD=... npm run pictures
//
// Start it at least half a minute after the demo, when a session has changed
// its model and a call waits for approval.
import { mkdir } from 'node:fs/promises'
import { fileURLToPath } from 'node:url'
import { chromium } from 'playwright-core'

const base = process.env.AGENTGOV_SERVER ?? 'http://localhost:8081'
const directory = fileURLToPath(new URL('../../docs/images/', import.meta.url))
const desktop = { viewport: { width: 1360, height: 860 }, deviceScaleFactor: 1.5 }
const phone = { viewport: { width: 390, height: 860 }, deviceScaleFactor: 1.5 }

await mkdir(directory, { recursive: true })
const browser = await chromium.launch({ executablePath: process.env.CHROME ?? '/usr/bin/google-chrome', args: ['--no-sandbox'] })
const user = await browser.newContext()
const signedIn = await user.request.post(`${base}/api/v1/login`, {
  data: { email: 'admin@demo.example', password: process.env.AGENTGOV_PASSWORD },
})
if (!signedIn.ok()) throw new Error(`cannot sign in: ${signedIn.status()}`)
const sessions = await (await user.request.get(`${base}/api/v1/sessions?task=code_debug&limit=100`)).json()
const handedOver = sessions.find((s) => s.switches > 0 && s.outcome_tier)
if (!handedOver) throw new Error('no session of the demo has changed its model yet')

const pictures = [
  ['overview', '/', desktop],
  ['routing', '/routing', desktop],
  ['findings', '/findings', desktop],
  ['session', `/sessions/${handedOver.id}`, desktop],
  ['approval', '/approvals', phone],
]
const storageState = await user.storageState()
for (const colorScheme of ['light', 'dark']) {
  for (const [name, path, screen] of pictures) {
    const context = await browser.newContext({ ...screen, colorScheme, storageState })
    const page = await context.newPage()
    await page.goto(base + path)
    await page.locator('main h1').waitFor()
    await page.waitForLoadState('networkidle')
    await page.screenshot({ path: `${directory}${name}-${colorScheme}.png` })
    await context.close()
  }
}
await browser.close()
