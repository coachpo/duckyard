import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { chromium, firefox, webkit } from 'playwright'
import { createServer } from 'vite'

const host = {
  id: 'host_1', name: 'Test host', connectionStatus: 'online',
  runtimeStatus: 'ready', managementStatus: 'active',
  labels: { ['w'.repeat(64)]: 'test', rack: 'left' },
  resources: { cpuCores: 4, cpuPercent: 10, memoryUsed: 1024, memoryTotal: 2048, diskAvailable: 2048, diskTotal: 4096 },
}
const instance = {
  id: 'a'.repeat(63), packageId: 'fixture', packageVersion: '1.0.0',
  hostId: host.id, deploymentId: 'dep_1', composeProject: 'dy-1',
  deploymentGeneration: 1, desiredState: 'running', observedState: 'running',
  health: 'healthy', currentReleaseId: 'rel_1', revision: 1,
  config: { TITLE: 'demo', COUNT: 1 },
  configFields: [{ key: 'TITLE', type: 'string', label: 'Title' }, { key: 'COUNT', type: 'integer', label: 'Count' }],
  operationId: 'op_1', operationStatus: 'succeeded', updatedAt: '2026-11-25T10:00:00Z',
}
const operation = {
  id: 'op_1', type: 'install', instanceId: instance.id, hostId: host.id,
  deploymentGeneration: 1, status: 'succeeded', phase: 'succeeded',
  createdAt: instance.updatedAt,
}
const app = {
  apiVersion: 'homelab.dev/v1', kind: 'App',
  metadata: { id: 'fixture', name: 'W'.repeat(90), version: '1.0.0' },
  spec: { runtime: { type: 'docker-compose', file: 'compose.yaml' }, config: instance.configFields },
}
const token = { token: 'enroll_browser_test', expiresAt: '2026-11-25T10:15:00Z' }
const responses = {
  '/session': { user: 'admin' },
  '/hosts': [host],
  [`/hosts/${host.id}`]: host,
  [`/hosts/${host.id}/instances`]: [instance],
  '/apps': [app],
  '/instances': [instance],
  [`/instances/${instance.id}`]: instance,
  [`/instances/${instance.id}/stats`]: {},
  [`/instances/${instance.id}/logs`]: [],
  '/operations/op_1': operation,
  '/operations/op_1/events': [],
}
const root = fileURLToPath(new URL('..', import.meta.url))

let browser
let server
let baseURL
before(async () => {
  const engines = { chromium, firefox, webkit }
  browser = await engines[process.env.DUCKYARD_BROWSER ?? 'chromium'].launch()
  server = await createServer({ root, server: { host: '127.0.0.1', ws: false, strictPort: true } })
  await server.listen(0)
  baseURL = `http://127.0.0.1:${server.httpServer.address().port}`
})

after(async () => {
  await browser?.close()
  await server?.close()
})

function browserTest(name, run) {
  test(name, { timeout: 10_000 }, async (t) => {
    const context = await browser.newContext({ viewport: { width: 320, height: 720 } })
    t.after(() => context.close())
    const page = await context.newPage()
    page.setDefaultTimeout(2500)
    const handlers = new Map()
    await page.route('**/api/v1/**', async (route) => {
      const path = new URL(route.request().url()).pathname.slice('/api/v1'.length)
      const handler = handlers.get(`${route.request().method()} ${path}`)
      if (handler) return handler(route)
      if (route.request().method() === 'GET' && Object.hasOwn(responses, path)) {
        return route.fulfill({ json: responses[path] })
      }
      return route.fulfill({ status: 404, json: { detail: 'Fixture route not found' } })
    })
    await run({
      page, handlers,
      open: (route) => page.goto(`${baseURL}/#/${route}`),
    })
  })
}

function deferred() {
  let resolve
  const promise = new Promise((done) => { resolve = done })
  return { promise, resolve }
}

const isFocused = (locator) => locator.evaluate((element) => element === document.activeElement)

browserTest('Escape and Cancel restore focus to the dialog opener', async ({ page, open }) => {
  await open('hosts')
  const opener = page.getByRole('button', { name: 'Register host' })
  const dialog = page.getByRole('dialog')
  for (const dismiss of [() => page.keyboard.press('Escape'), () => page.getByRole('button', { name: 'Cancel' }).press('Enter')]) {
    await opener.press('Enter')
    await dialog.waitFor({ state: 'visible' })
    await dismiss()
    await dialog.waitFor({ state: 'hidden' })
    assert.equal(await isFocused(opener), true)
  }
})

browserTest('mobile navigation moves focus to the new page and the selected page', async ({ page, open }) => {
  await open('apps')
  const tab = browser.browserType() === webkit && process.platform === 'darwin' ? 'Alt+Tab' : 'Tab'
  for (const name of ['Catalog', 'Catalog']) {
    await page.getByRole('button', { name: 'Open navigation' }).press('Enter')
    await page.keyboard.press(tab)
    assert.equal(await isFocused(page.getByRole('link', { name: 'Duckyard' })), true)
    await page.keyboard.press(tab)
    await page.keyboard.press(tab)
    const link = page.getByRole('navigation').getByRole('link', { name })
    assert.equal(await isFocused(link), true)
    await page.keyboard.press('Enter')
    await page.getByRole('heading', { name, exact: true }).waitFor()
    await page.getByRole('button', { name: 'Open navigation' }).waitFor()
    assert.equal(await isFocused(page.getByRole('main')), true)
  }
})

browserTest('registration keeps the submitting name and focuses the generated token', async ({ page, open, handlers }) => {
  const posted = deferred()
  const respond = deferred()
  await page.addInitScript(() => {
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText: async (text) => { window.copiedToken = text } },
    })
  })
  handlers.set('POST /hosts/enrollment-tokens', async (route) => {
    posted.resolve(route.request().postDataJSON())
    await respond.promise
    await route.fulfill({ status: 201, json: token })
  })
  await open('hosts')
  await page.getByRole('button', { name: 'Register host' }).press('Enter')
  const input = page.getByLabel('Host name')
  await input.fill(' alpha ')
  await input.press('Enter')
  assert.deepEqual(await posted.promise, { name: 'alpha' })
  try {
    assert.equal(await input.isEditable(), false)
  } finally {
    respond.resolve()
  }
  const result = page.getByLabel('One-time enrollment token')
  await result.waitFor()
  assert.equal(await result.inputValue(), token.token)
  assert.equal(await isFocused(result), true)
  assert.match(await page.getByRole('dialog').innerText(), /on alpha\./)
  await page.getByRole('button', { name: 'Copy token' }).press('Enter')
  const feedback = page.getByRole('status').filter({ hasText: 'Copied' })
  await feedback.waitFor()
  assert.equal(await page.evaluate(() => window.copiedToken), token.token)
})

browserTest('whitespace-only label edits omit the label map from a Host update', async ({ page, open, handlers }) => {
  const posted = deferred()
  handlers.set(`PATCH /hosts/${host.id}`, (route) => {
    posted.resolve(route.request().postDataJSON())
    return route.fulfill({ json: host })
  })
  await open(`hosts/${host.id}`)
  await page.getByRole('button', { name: 'Edit host' }).click()
  await page.getByLabel('Management state').selectOption('maintenance')
  await page.getByLabel('Labels', { exact: true }).fill(JSON.stringify({ rack: 'left', ['w'.repeat(64)]: 'test' }))
  await page.getByRole('button', { name: 'Save host' }).click()
  assert.deepEqual(await posted.promise, { managementStatus: 'maintenance' })
})

browserTest('valid long package names, instance IDs, and Host label keys fit at 320px', async ({ page, open }) => {
  const widths = []
  for (const [route, heading] of [
    ['catalog', app.metadata.name],
    ['operations/op_1', 'Install operation'],
    [`hosts/${host.id}`, host.name],
  ]) {
    await open(route)
    await page.getByRole('heading', { name: heading, exact: true }).waitFor()
    await page.evaluate(() => document.fonts.ready)
    widths.push([route, await page.evaluate(() => document.documentElement.scrollWidth)])
  }
  assert.deepEqual(widths.map(([route, width]) => [route, width <= 320]), widths.map(([route]) => [route, true]), JSON.stringify(widths))
})

browserTest('pasting multiline configuration into a focused text field keeps editing at the paste position', async ({ page, open }) => {
  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Configuration', exact: true }).click()
  const input = page.getByLabel('Title', { exact: true })
  await input.focus()
  await input.evaluate((element) => {
    element.setSelectionRange(1, 3)
    const clipboardData = new DataTransfer()
    clipboardData.setData('text/plain', 'first\r\nsecond')
    const paste = new ClipboardEvent('paste', { bubbles: true, cancelable: true })
    // Firefox does not expose constructor-provided clipboard data on synthetic events.
    Object.defineProperty(paste, 'clipboardData', { value: clipboardData })
    element.dispatchEvent(paste)
  })
  const textarea = page.locator('textarea')
  await textarea.waitFor()
  assert.equal(await isFocused(textarea), true)
  await page.keyboard.type('!')
  assert.equal(await textarea.inputValue(), 'dfirst\nsecond!o')
})

browserTest('a failed operation detail request does not lock a completed instance', async ({ page, open, handlers }) => {
  handlers.set('GET /operations/op_1', (route) => route.fulfill({
    status: 503, json: { detail: 'Operation details unavailable' },
  }))
  await open(`instances/${instance.id}`)
  await page.getByText('Operation details unavailable').waitFor()
  assert.equal(await page.getByRole('button', { name: 'Restart', exact: true }).isEnabled(), true)
  assert.equal(await page.getByRole('button', { name: 'Uninstall app', exact: true }).isEnabled(), true)
})

browserTest('integer-equivalent edits omit the unchanged field from a config patch', async ({ page, open, handlers }) => {
  const posted = deferred()
  handlers.set(`PATCH /instances/${instance.id}/config`, (route) => {
    posted.resolve(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { operationId: 'op_2', instanceId: instance.id, status: 'queued' } })
  })
  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Configuration', exact: true }).click()
  await page.getByLabel('Count', { exact: true }).fill('01')
  await page.getByLabel('Title', { exact: true }).fill('changed')
  await page.getByRole('button', { name: 'Apply configuration' }).click()
  assert.deepEqual(await posted.promise, { config: { TITLE: 'changed' }, expectedRevision: 1 })
})

browserTest('unknown Host status is visible in the attention filter and instance detail', async ({ page, open, handlers }) => {
  handlers.set('GET /hosts', (route) => route.fulfill({
    status: 503, json: { detail: 'Host lookup failed' },
  }))
  await open('apps')
  await page.getByRole('button', { name: 'Needs attention' }).click()
  assert.match(await page.getByRole('main').innerText(), /Host status unavailable/)
  await open(`instances/${instance.id}`)
  await page.getByText('Last reported health · Healthy').waitFor()
})

browserTest('input borders have visible contrast against light form surfaces', async ({ page, open, handlers }) => {
  handlers.set('GET /session', (route) => route.fulfill({ status: 401, json: { detail: 'Sign in' } }))
  await open('apps')
  const field = page.getByLabel('Administrator password')
  const contrast = await field.evaluate((element) => {
    const luminance = (color) => color.match(/[\d.]+/g).map((channel) => {
      const value = Number(channel) / 255
      return value <= 0.04045 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4
    }).reduce((total, value, index) => total + value * [0.2126, 0.7152, 0.0722][index], 0)
    const border = luminance(getComputedStyle(element).borderTopColor)
    const surface = luminance(getComputedStyle(element.closest('main')).backgroundColor)
    return (Math.max(border, surface) + 0.05) / (Math.min(border, surface) + 0.05)
  })
  assert.ok(contrast >= 3, `Input border contrast ${contrast.toFixed(2)}:1`)
})

browserTest('configuration drafts survive a lifecycle action on the same instance', async ({ page, open, handlers }) => {
  handlers.set(`POST /instances/${instance.id}/actions`, (route) => route.fulfill({
    status: 202, json: { operationId: 'op_2', instanceId: instance.id, status: 'queued' },
  }))
  await open(`instances/${instance.id}`)
  const configuration = page.getByRole('button', { name: 'Configuration', exact: true })
  await configuration.click()
  await page.getByLabel('Title', { exact: true }).fill('unsaved settings')
  await page.getByRole('button', { name: 'Restart', exact: true }).click()
  await page.getByRole('button', { name: 'Overview', exact: true, pressed: true }).waitFor()
  await configuration.click()
  assert.equal(await page.getByLabel('Title', { exact: true }).inputValue(), 'unsaved settings')
})

browserTest('text and fields scale with the default font size', async ({ page, open, handlers }) => {
  handlers.set('GET /session', (route) => route.fulfill({ status: 401, json: { detail: 'Sign in' } }))
  await page.setViewportSize({ width: 768, height: 920 })
  await open('apps')
  const heading = page.getByRole('heading', { name: 'Sign in' })
  const input = page.getByLabel('Administrator password')
  const fontSize = (locator) => locator.evaluate((element) => Number.parseFloat(getComputedStyle(element).fontSize))
  const before = [await fontSize(heading), await fontSize(input)]
  await page.addStyleTag({ content: 'html { font-size: 200% !important; }' })
  assert.deepEqual([await fontSize(heading), await fontSize(input)], before.map((size) => size * 2))
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
})

browserTest('signing in moves focus to the protected page', async ({ page, open, handlers }) => {
  handlers.set('GET /session', (route) => route.fulfill({ status: 401, json: { detail: 'Sign in' } }))
  handlers.set('POST /session', (route) => route.fulfill({ json: { user: 'admin' } }))
  await open('hosts')
  const password = page.getByLabel('Administrator password')
  await password.fill('fixture password')
  await password.press('Enter')
  await page.getByRole('heading', { name: 'Hosts', exact: true }).waitFor()
  assert.equal(await isFocused(page.getByRole('main')), true)
})

browserTest('a modal contains scrolling over its dialog and backdrop', async ({ page, open, handlers }) => {
  await page.setViewportSize({ width: 800, height: 520 })
  handlers.set('GET /apps', (route) => route.fulfill({
    json: [app, ...Array.from({ length: 20 }, (_, index) => ({
      ...app, metadata: { id: `app-${index}`, name: `App ${index}`, version: '1.0.0' },
    }))],
  }))
  await open('catalog')
  await page.getByRole('button', { name: `Install ${app.metadata.name}` }).press('Enter')
  const dialog = page.getByRole('dialog')
  await dialog.waitFor()
  const position = await dialog.boundingBox()
  const scroll = await page.evaluate(() => scrollY)
  const backgroundPositions = []
  for (const { x, y } of [{ x: 10, y: 500 }, { x: position.x + 15, y: position.y + position.height - 15 }]) {
    await page.mouse.move(x, y)
    await page.mouse.wheel(0, 600)
    await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
    backgroundPositions.push(await page.evaluate(() => scrollY))
  }
  assert.deepEqual(backgroundPositions, [scroll, scroll], 'Background scroll after wheeling on the backdrop and inside the dialog')

  await page.setViewportSize({ width: 800, height: 260 })
  await dialog.evaluate((element) => { element.scrollTop = 0 })
  const short = await dialog.boundingBox()
  await page.mouse.move(short.x + 15, short.y + short.height - 15)
  await page.mouse.wheel(0, 150)
  await page.waitForFunction(() => document.querySelector('dialog[open]').scrollTop > 0)
  assert.equal(await page.evaluate(() => scrollY), scroll)
})

browserTest('multiline textarea paste is undoable and preserves the pasted line endings', async ({ page, open, handlers }) => {
  if (browser.browserType() === chromium) await page.context().grantPermissions(['clipboard-read', 'clipboard-write'])
  const posted = deferred()
  handlers.set(`PATCH /instances/${instance.id}/config`, (route) => {
    posted.resolve(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { operationId: 'op_2', instanceId: instance.id, status: 'queued' } })
  })
  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Configuration', exact: true }).click()
  await page.getByRole('button', { name: 'Multiple lines for Title' }).click()
  const input = page.locator('textarea')
  await input.focus()
  await input.evaluate((element) => {
    element.addEventListener('keydown', (event) => {
      event.preventDefault()
      element.setSelectionRange(1, 3)
      window.clipboardWritten = navigator.clipboard.writeText('first\r\nsecond')
    }, { once: true })
  })
  await input.press('F2')
  await page.evaluate(() => window.clipboardWritten)
  await page.keyboard.press('ControlOrMeta+v')
  assert.equal(await input.inputValue(), 'dfirst\nsecondo')
  await page.keyboard.press('ControlOrMeta+z')
  assert.equal(await input.inputValue(), 'demo')
  await page.keyboard.press('ControlOrMeta+Shift+z')
  assert.equal(await input.inputValue(), 'dfirst\nsecondo')
  await page.getByRole('button', { name: 'Apply configuration' }).click()
  assert.deepEqual(await posted.promise, { config: { TITLE: 'dfirst\r\nsecondo' }, expectedRevision: 1 })
})

browserTest('an integer formatting-only draft does not pin a later edit to an old revision', async ({ page, open, handlers }) => {
  await page.clock.install()
  let revision = 1
  const posted = deferred()
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: { ...instance, revision } }))
  handlers.set(`PATCH /instances/${instance.id}/config`, (route) => {
    posted.resolve(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { operationId: 'op_2', instanceId: instance.id, status: 'queued' } })
  })
  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Configuration', exact: true }).click()
  await page.getByLabel('Count', { exact: true }).fill('01')
  const apply = page.getByRole('button', { name: 'Apply configuration' })
  assert.equal(await apply.isEnabled(), false)
  revision = 2
  await page.clock.runFor(3100)
  await page.getByText('Revision 2').waitFor()
  await page.getByLabel('Title', { exact: true }).fill('changed at revision 2')
  assert.equal(await apply.isEnabled(), true)
  await apply.click()
  assert.deepEqual(await posted.promise, { config: { TITLE: 'changed at revision 2' }, expectedRevision: 2 })
})

browserTest('resource definitions include the value and its capacity or core count', async ({ page, open }) => {
  await open(`hosts/${host.id}`)
  const definitions = page.getByRole('definition')
  await definitions.first().waitFor()
  const resources = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Host resources' }) })
  const values = (await resources.getByRole('definition').allInnerTexts()).map((value) => value.replaceAll(/\s+/g, ' '))
  assert.deepEqual(values.slice(0, 3), ['10% 4 cores', '1 KiB of 2 KiB', '2 KiB of 4 KiB'])
})

browserTest('a late unauthorized reply from before sign-in does not close the new session', async ({ page, open, handlers }) => {
  await page.clock.install()
  const sent = deferred()
  const respond = deferred()
  handlers.set(`POST /instances/${instance.id}/actions`, async (route) => {
    sent.resolve()
    await respond.promise
    await route.fulfill({ status: 401, json: { detail: 'Previous session expired' } })
  })
  handlers.set('DELETE /session', (route) => route.fulfill({ status: 204 }))
  handlers.set('POST /session', (route) => route.fulfill({ json: { user: 'admin' } }))
  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Restart', exact: true }).click()
  await sent.promise
  const signOut = page.getByRole('button', { name: 'Sign out' })
  await signOut.click()
  const password = page.getByLabel('Administrator password')
  await password.fill('fixture password')
  await password.press('Enter')
  await signOut.waitFor()

  const oldReply = page.waitForResponse((response) => response.url().endsWith('/actions'))
  respond.resolve()
  await (await oldReply).finished()
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  assert.equal(await signOut.isVisible(), true)

  handlers.set('GET /hosts', (route) => route.fulfill({ status: 401, json: { detail: 'Current session expired' } }))
  await page.clock.runFor(3600)
  await password.waitFor()
})

browserTest('a failed copy replaces earlier enrollment token success feedback', async ({ page, open, handlers }) => {
  await page.addInitScript(() => {
    let attempts = 0
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText: async () => {
        if (attempts++ > 0) throw new Error('Clipboard denied')
      } },
    })
  })
  handlers.set('POST /hosts/enrollment-tokens', (route) => route.fulfill({ status: 201, json: token }))
  await open('hosts')
  await page.getByRole('button', { name: 'Register host' }).press('Enter')
  const input = page.getByLabel('Host name')
  await input.fill('Test Host')
  await input.press('Enter')
  const copy = page.getByRole('button', { name: 'Copy token' })
  const copied = page.getByRole('status').filter({ hasText: 'Copied' })
  await copy.press('Enter')
  await copied.waitFor()
  await copy.press('Enter')
  await page.getByRole('alert').filter({ hasText: 'Clipboard unavailable' }).waitFor()
  assert.equal(await copied.count(), 0)
})
