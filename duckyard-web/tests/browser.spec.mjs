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
  source: { id: 'builtin', name: 'Built-in' },
  apiVersion: 'homelab.dev/v1', kind: 'App',
  metadata: { id: 'fixture', name: 'W'.repeat(90), version: '1.0.0' },
  spec: { runtime: { type: 'docker-compose', file: 'compose.yaml' }, config: instance.configFields },
}
const token = { token: 'enroll_browser_test', expiresAt: '2026-11-25T10:15:00Z' }
const terminalPath = `/instances/${instance.id}/terminal`
const shellTarget = { id: 'e'.repeat(64), service: 'worker', name: 'dy-1-worker-1' }
const webTarget = { id: 'f'.repeat(64), service: 'web', name: 'dy-1-web-1' }
const responses = {
  '/session': { user: 'admin' },
  '/hosts': [host],
  [`/hosts/${host.id}`]: host,
  [`/hosts/${host.id}/instances`]: [instance],
  [`/hosts/${host.id}/retained-data`]: [],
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

browserTest('terminal uses the selected running service in a degraded instance and starts a fresh shell on reconnect', async ({ page, open, handlers }) => {
  if (browser.browserType() === chromium) await page.context().grantPermissions(['clipboard-read', 'clipboard-write'])
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: { ...instance, observedState: 'degraded' } }))
  handlers.set(`GET ${terminalPath}`, (route) => route.fulfill({ json: {
    generation: 1, status: 'ready', targets: [webTarget, shellTarget],
  } }))
  const requests = []
  handlers.set(`POST ${terminalPath}`, (route) => {
    requests.push(route.request().postDataJSON())
    return route.fulfill({ status: 201, json: { id: `term_${requests.length}` } })
  })

  const closed = deferred()
  const received = deferred()
  const resized = deferred()
  const firstStream = deferred()
  const attached = []
  await page.routeWebSocket(`**/api/v1${terminalPath}/*/stream`, (stream) => {
    attached.push(new URL(stream.url()).pathname)
    const input = []
    const first = attached.length === 1
    stream.onMessage((message) => {
      if (typeof message === 'string') {
        const data = JSON.parse(message)
        if (first && data.type === 'resize' && data.cols > requests[0].cols) resized.resolve(data)
      } else {
        input.push(message)
        const text = Buffer.concat(input).toString('utf8')
        if (text.includes('x') && text.includes('paste-ä') && text.includes('\x03')) received.resolve(text)
      }
    })
    stream.onClose(() => { if (first) closed.resolve() })
    if (first) {
      firstStream.resolve(stream)
    } else {
      stream.send(JSON.stringify({ type: 'ready', shellPath: '/usr/bin/bash' }))
      stream.send(Buffer.from('fresh-shell'))
    }
  })

  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Terminal', exact: true }).click()
  const connect = page.getByRole('button', { name: 'Connect', exact: true })
  const select = page.getByLabel('Container', { exact: true })
  const shell = page.getByLabel('Shell', { exact: true })
  assert.equal(await connect.isEnabled(), false)
  assert.equal(await shell.inputValue(), 'auto')
  assert.deepEqual(await shell.locator('option').allTextContents(), ['Auto', 'sh', 'bash', 'ash'])
  await select.selectOption({ label: 'worker · dy-1-worker-1' })
  await connect.click()
  const stream = await firstStream.promise
  await page.getByText('Connecting…', { exact: true }).waitFor()
  assert.equal(await select.isDisabled(), true)
  assert.equal(await shell.isDisabled(), true)
  stream.send(JSON.stringify({ type: 'ready', shellPath: '/bin/sh' }))
  stream.send(Buffer.from('ready-ä'))
  await page.getByText('Connected · /bin/sh', { exact: true }).waitFor()
  assert.equal(await shell.isDisabled(), true)
  await page.locator('.xterm-rows').getByText('ready-ä', { exact: true }).waitFor()
  const first = requests[0]
  assert.equal(first.containerId, shellTarget.id)
  assert.equal(first.generation, 1)
  assert.equal(first.shell, 'auto')
  assert.ok(first.rows > 1 && first.cols > 1)

  const input = page.locator('.xterm-helper-textarea')
  assert.equal(await isFocused(input), true)
  await page.keyboard.press('x')
  await page.evaluate(() => {
    window.addEventListener('keydown', (event) => {
      event.preventDefault()
      event.stopImmediatePropagation()
      window.clipboardWritten = navigator.clipboard.writeText('paste-ä')
    }, { capture: true, once: true })
  })
  await page.keyboard.press('F2')
  await page.evaluate(() => window.clipboardWritten)
  await page.keyboard.press('ControlOrMeta+v')
  await page.keyboard.press('Control+c')
  assert.equal(await received.promise, 'xpaste-ä\x03')
  await page.setViewportSize({ width: 750, height: 840 })
  assert.ok((await resized.promise).cols > first.cols)

  await page.getByRole('button', { name: 'Disconnect', exact: true }).click()
  await closed.promise
  await page.getByRole('status').filter({ hasText: /^Disconnected\.$/ }).waitFor()
  await shell.selectOption('bash')
  await connect.click()
  await page.getByText('Connected · /usr/bin/bash', { exact: true }).waitFor()
  await page.locator('.xterm-rows').getByText('fresh-shell', { exact: true }).waitFor()
  assert.equal(requests[1].containerId, shellTarget.id)
  assert.equal(requests[1].shell, 'bash')
  assert.deepEqual(attached, [`/api/v1${terminalPath}/term_1/stream`, `/api/v1${terminalPath}/term_2/stream`])
})

browserTest('terminal describes unavailable hosts and requires a fresh selection after container replacement', async ({ page, open, handlers }) => {
  let status = 'host_offline'
  const replacement = { ...shellTarget, id: 'd'.repeat(64) }
  let target = shellTarget
  let stopped = false
  handlers.set(`GET ${terminalPath}`, (route) => route.fulfill({ json: {
    generation: 1, status, targets: status === 'ready' ? [target] : [],
  } }))
  const requests = []
  handlers.set(`POST ${terminalPath}`, (route) => {
    requests.push(route.request().postDataJSON())
    if (requests.length === 1) {
      target = replacement
      return route.fulfill({ status: 409, json: { code: 'CONTAINER_REPLACED', detail: 'Refresh the container list.' } })
    }
    return route.fulfill({ status: 201, json: { id: 'term_whoami' } })
  })
  await page.routeWebSocket(`**/api/v1${terminalPath}/term_whoami/stream`, (stream) => {
    if (stopped) target = webTarget
    const reason = stopped ? 'container_stopped' : requests.at(-1).shell === 'auto' ? 'no_shell' : 'shell_unavailable'
    stream.send(JSON.stringify({ type: 'exit', reason }))
  })

  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Terminal', exact: true }).click()
  await page.getByText('The Host is offline.', { exact: true }).waitFor()
  const refresh = page.getByRole('button', { name: 'Refresh containers' })
  status = 'agent_unsupported'
  await refresh.click()
  await page.getByText('The Host’s Agent does not support the terminal.', { exact: true }).waitFor()
  status = 'no_running_containers'
  await refresh.click()
  await page.getByText('The instance has no running containers.', { exact: true }).waitFor()
  status = 'ready'
  await refresh.click()
  const select = page.getByLabel('Container', { exact: true })
  const connect = page.getByRole('button', { name: 'Connect', exact: true })
  await select.selectOption(shellTarget.id)
  await connect.click()
  await page.getByText('The container was replaced. Refresh the list and select a running container.', { exact: true }).waitFor()
  assert.equal(await select.inputValue(), '')
  assert.equal(await connect.isEnabled(), false)
  await select.selectOption(replacement.id)
  await connect.click()
  await page.getByText('No supported shell was found in this container.', { exact: true }).waitFor()
  await page.getByLabel('Shell', { exact: true }).selectOption('ash')
  await connect.click()
  await page.getByText('The selected shell (ash) is unavailable in this container.', { exact: true }).waitFor()
  assert.deepEqual(requests.map(({ containerId }) => containerId), [shellTarget.id, replacement.id, replacement.id])
  stopped = true
  await connect.click()
  await page.getByText('The target container stopped.', { exact: true }).waitFor()
  await select.locator('option', { hasText: 'web · dy-1-web-1' }).waitFor({ state: 'attached' })
  assert.equal(await select.inputValue(), '')
  await page.getByText('The target container stopped.', { exact: true }).waitFor()
})

browserTest('terminal preserves shell Tab input and provides a keyboard path to disconnect', async ({ page, open, handlers }) => {
  handlers.set(`GET ${terminalPath}`, (route) => route.fulfill({ json: {
    generation: 1, status: 'ready', targets: [shellTarget],
  } }))
  handlers.set(`POST ${terminalPath}`, (route) => route.fulfill({ status: 201, json: { id: 'term_keyboard' } }))
  const tabReceived = deferred()
  const closed = deferred()
  await page.routeWebSocket(`**/api/v1${terminalPath}/term_keyboard/stream`, (stream) => {
    stream.onMessage((message) => {
      if (Buffer.isBuffer(message) && message.equals(Buffer.from([9]))) tabReceived.resolve()
    })
    stream.onClose(() => closed.resolve())
    stream.send(JSON.stringify({ type: 'ready', shellPath: '/bin/sh' }))
  })

  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Terminal', exact: true }).click()
  await page.getByLabel('Container', { exact: true }).selectOption(shellTarget.id)
  await page.getByRole('button', { name: 'Connect', exact: true }).press('Enter')
  await page.getByText('Connected · /bin/sh', { exact: true }).waitFor()
  const input = page.locator('.xterm-helper-textarea')
  const disconnectButton = page.getByRole('button', { name: 'Disconnect', exact: true })
  await input.press('Tab')
  await tabReceived.promise
  assert.equal(await isFocused(input), true)
  await page.keyboard.press('Escape')
  await page.keyboard.press('Tab')
  assert.equal(await isFocused(disconnectButton), true)
  await page.keyboard.press('Enter')
  await closed.promise
})

browserTest('terminal ready preserves focus when the administrator moves away while connecting', async ({ page, open, handlers }) => {
  handlers.set(`GET ${terminalPath}`, (route) => route.fulfill({ json: {
    generation: 1, status: 'ready', targets: [shellTarget],
  } }))
  handlers.set(`POST ${terminalPath}`, (route) => route.fulfill({ status: 201, json: { id: 'term_focus' } }))
  const attached = deferred()
  await page.routeWebSocket(`**/api/v1${terminalPath}/term_focus/stream`, (stream) => attached.resolve(stream))

  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Terminal', exact: true }).click()
  await page.getByLabel('Container', { exact: true }).selectOption(shellTarget.id)
  await page.getByRole('button', { name: 'Connect', exact: true }).press('Enter')
  const stream = await attached.promise
  const refresh = page.getByRole('button', { name: 'Refresh containers' })
  await refresh.focus()
  stream.send(JSON.stringify({ type: 'ready', shellPath: '/bin/sh' }))
  await page.getByText('Connected · /bin/sh', { exact: true }).waitFor()
  assert.equal(await isFocused(refresh), true)
})

browserTest('shell controls fit a narrow screen and return keyboard focus after shell exit', async ({ page, open, handlers }) => {
  const longTarget = { ...shellTarget, name: 'dy-' + 'service'.repeat(30) }
  handlers.set(`GET ${terminalPath}`, (route) => route.fulfill({ json: {
    generation: 1, status: 'ready', targets: [longTarget],
  } }))
  handlers.set(`POST ${terminalPath}`, (route) => route.fulfill({ status: 201, json: { id: 'term_shell_controls' } }))
  const attached = deferred()
  await page.routeWebSocket(`**/api/v1${terminalPath}/term_shell_controls/stream`, (stream) => {
    attached.resolve(stream)
    stream.send(JSON.stringify({ type: 'ready', shellPath: '/busybox/sh' }))
  })

  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Terminal', exact: true }).click()
  const container = page.getByLabel('Container', { exact: true })
  const shell = page.getByLabel('Shell', { exact: true })
  const connect = page.getByRole('button', { name: 'Connect', exact: true })
  await container.selectOption(longTarget.id)
  await container.focus()
  await page.keyboard.press('Tab')
  assert.equal(await isFocused(shell), true)
  await shell.selectOption('ash')
  await page.keyboard.press('Tab')
  assert.equal(await isFocused(connect), true)
  await page.evaluate(() => document.fonts.ready)
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth))
  for (const control of [container, shell, connect]) {
    const bounds = await control.boundingBox()
    assert.ok(bounds && bounds.x >= 0 && bounds.x + bounds.width <= 320 && bounds.height >= 44, JSON.stringify(bounds))
  }
  await page.keyboard.press('Enter')
  await page.getByText('Connected · /busybox/sh', { exact: true }).waitFor()
  assert.equal(await isFocused(page.locator('.xterm-helper-textarea')), true)
  const stream = await attached.promise
  stream.send(JSON.stringify({ type: 'exit', reason: 'exited', exitCode: 7 }))
  await page.getByRole('status').filter({ hasText: 'Shell exited with code 7.' }).waitFor()
  assert.equal(await isFocused(connect), true)
})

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

browserTest('a running instance can be started again after configuration rollback fails', async ({ page, open, handlers }) => {
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: {
    ...instance, operationStatus: 'failed',
  } }))
  handlers.set('GET /operations/op_1', (route) => route.fulfill({ json: {
    ...operation, type: 'apply_config', status: 'failed', phase: 'failed',
    error: 'The previous deployment could not be restored.', errorCode: 'ROLLBACK_FAILED',
  } }))
  const posted = deferred()
  handlers.set(`POST /instances/${instance.id}/actions`, (route) => {
    posted.resolve(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { operationId: 'op_2', instanceId: instance.id, status: 'queued' } })
  })
  await open(`instances/${instance.id}`)
  await page.getByText('ROLLBACK_FAILED', { exact: true }).waitFor()
  const start = page.getByRole('button', { name: 'Start', exact: true })
  assert.equal(await start.isEnabled(), true)
  await start.click()
  assert.deepEqual(await posted.promise, { action: 'start' })
})

browserTest('instance and operation details show managed startup outcomes', async ({ page, open, handlers }) => {
  const failure = {
    service: 'migrate', phase: 'applying', reason: 'exit_nonzero', exitCode: 17,
    diagnostic: 'Migration denied',
  }
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: {
    ...instance, observedState: 'degraded', health: 'unhealthy', operationStatus: 'failed', services: [
      { service: 'setup', init: true, state: 'completed', exitCode: 0 },
      { service: 'migrate', init: true, state: 'failed', exitCode: 17 },
      { service: 'web', state: 'pending' },
    ],
  } }))
  let operationFailure = failure
  handlers.set('GET /operations/op_1', (route) => route.fulfill({ json: {
    ...operation, status: 'failed', phase: 'failed', errorCode: 'HEALTH_CHECK_FAILED',
    error: 'Startup failed.', failure: operationFailure,
  } }))
  handlers.set('GET /operations/op_1/events', (route) => route.fulfill({ json: [{
    deploymentGeneration: 1, phase: 'failed', message: 'Startup failed.', at: instance.updatedAt, failure,
  }] }))
  await open(`instances/${instance.id}`)
  await page.getByRole('heading', { name: 'Services' }).waitFor()
  const services = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Services' }) })
  assert.match(await services.innerText(), /setup\s+Initialization task\s+Completed\s+Exit code 0/)
  assert.match(await services.innerText(), /migrate\s+Initialization task\s+Failed\s+Exit code 17/)
  assert.match(await services.innerText(), /web\s+Pending/)
  await page.getByText('Migration denied', { exact: true }).waitFor()
  operationFailure = undefined
  await page.getByRole('link', { name: 'View operation' }).click()
  await page.getByRole('heading', { name: 'Install operation' }).waitFor()
  await page.getByText('Migration denied', { exact: true }).waitFor()
  assert.match(await page.getByRole('main').innerText(), /Service\s+migrate\s+Phase\s+Applying\s+Reason\s+Exit nonzero\s+Exit code\s+17/)
})

browserTest('large service reports are browsable without rendering every row', async ({ page, open, handlers }) => {
  const services = Array.from({ length: 105 }, (_, index) => ({ service: `service-${index + 1}`, state: 'running' }))
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: { ...instance, services } }))
  await open(`instances/${instance.id}`)
  await page.getByText('service-1', { exact: true }).waitFor()
  assert.equal(await page.getByText('service-105', { exact: true }).count(), 0)
  await page.getByRole('button', { name: 'Next services' }).click()
  await page.getByRole('button', { name: 'Next services' }).click()
  await page.getByText('service-105', { exact: true }).waitFor()
  assert.equal(await page.getByText('service-1', { exact: true }).count(), 0)
  assert.equal(await page.getByRole('button', { name: 'Next services' }).isDisabled(), true)
  await page.getByRole('button', { name: 'Previous services' }).click()
  await page.getByText('service-51', { exact: true }).waitFor()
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

browserTest('published ports appear on the instance, its Host and the install form', async ({ page, open, handlers }) => {
  const published = { ...instance, id: 'w'.repeat(63), ports: [
    { service: 'dns', host: '127.0.0.1', published: 5353, target: 53, protocol: 'udp' },
    { service: 'web', host: '0.0.0.0', published: 8081, target: 80, protocol: 'tcp' },
  ] }
  handlers.set(`GET /instances/${published.id}`, (route) => route.fulfill({ json: published }))
  handlers.set(`GET /hosts/${host.id}/instances`, (route) => route.fulfill({ json: [published] }))

  await open(`instances/${published.id}`)
  const deployment = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Deployment' }) })
  await deployment.getByText('127.0.0.1:5353 → dns:53/udp').waitFor()
  await deployment.getByText('0.0.0.0:8081 → web:80/tcp').waitFor()

  await open(`hosts/${host.id}`)
  const ports = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Published ports' }) })
  await ports.locator('tbody th').first().waitFor()
  assert.deepEqual(await ports.locator('tbody th').allInnerTexts(), ['5353/udp', '8081/tcp'])

  await open('catalog')
  await page.getByRole('button', { name: /^Install W/ }).click()
  const install = page.getByRole('dialog')
  await install.getByLabel('Target host').selectOption(host.id)
  const hint = install.getByText(`Ports in use on this host: 5353/udp (${published.id}), 8081/tcp (${published.id})`)
  await hint.waitFor()
  assert.ok(await hint.evaluate((element) => {
    const dialog = element.closest('dialog').getBoundingClientRect()
    return element.getBoundingClientRect().right <= dialog.right && element.scrollWidth <= element.clientWidth
  }), 'port hint fits the dialog at 320px')
})

browserTest('port hints include pending reservations and omit the current instance', async ({ page, open, handlers }) => {
  const port = { service: 'web', host: '127.0.0.1', published: 8081, target: 80, protocol: 'tcp' }
  const current = { ...instance, ports: [{ ...port, published: 8080 }] }
  const other = { ...instance, id: 'other', operationStatus: 'queued',
    ports: [port], pendingPorts: [port, { ...port, published: 8082 }] }
  const available = { ...host, id: 'host_2', name: 'Other host' }
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [host, available] }))
  handlers.set(`GET /hosts/${available.id}/instances`, (route) => route.fulfill({ json: [] }))
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: current }))
  handlers.set(`GET /hosts/${host.id}/instances`, (route) => route.fulfill({ json: [current, other] }))

  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Configuration', exact: true }).click()
  await page.getByText('Ports in use on this host: 8081/tcp (other), 8082/tcp (other)', { exact: true }).waitFor()

  await open(`hosts/${host.id}`)
  const ports = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Published ports' }) })
  await ports.getByText('8081/tcp').waitFor()
  assert.equal(await ports.getByText('8082/tcp').count(), 0)

  await open('catalog')
  await page.getByRole('button', { name: /^Install W/ }).click()
  const install = page.getByRole('dialog')
  const target = install.getByLabel('Target host')
  await target.selectOption(host.id)
  const hint = install.getByText(`Ports in use on this host: 8080/tcp (${instance.id}), 8081/tcp (other), 8082/tcp (other)`)
  await hint.waitFor()
  await target.selectOption(available.id)
  await hint.waitFor({ state: 'hidden' })
})

browserTest('the install form shows port reservations for packages without config fields', async ({ page, open, handlers }) => {
  const published = { ...instance, ports: [{ service: 'web', host: '127.0.0.1', published: 8081, target: 80, protocol: 'tcp' }] }
  handlers.set('GET /apps', (route) => route.fulfill({ json: [{ ...app, spec: { runtime: app.spec.runtime } }] }))
  handlers.set(`GET /hosts/${host.id}/instances`, (route) => route.fulfill({ json: [published] }))
  await open('catalog')
  await page.getByRole('button', { name: /^Install W/ }).click()
  const install = page.getByRole('dialog')
  await install.getByLabel('Target host').selectOption(host.id)
  await install.getByText(`Ports in use on this host: 8081/tcp (${instance.id})`).waitFor()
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

browserTest('Marketplaces add, sync and remove packages and install the selected source', async ({ page, open, handlers }) => {
  const primary = {
    id: 'mkt_primary', name: 'Duckyard Apps', repositoryUrl: 'file:///fixtures/primary', commit: 'a'.repeat(40),
    syncedAt: '2026-11-25T10:00:00Z',
  }
  const secondary = { ...primary, id: 'mkt_secondary', repositoryUrl: 'git@git.example.invalid:fixtures/secondary.git', ref: 'release' }
  let sources = [primary]
  const bark = (source) => ({ ...app, source, metadata: { id: 'bark', name: 'Bark', version: '2.3.9' } })
  handlers.set('GET /marketplaces', (route) => route.fulfill({ json: sources }))
  handlers.set('GET /apps', (route) => route.fulfill({ json: [app, ...sources.map(bark)] }))
  handlers.set('POST /marketplaces', (route) => {
    assert.deepEqual(route.request().postDataJSON(), { repositoryUrl: secondary.repositoryUrl, ref: 'release' })
    sources = [...sources, secondary]
    return route.fulfill({ status: 201, json: secondary })
  })
  handlers.set('POST /marketplaces/mkt_secondary/sync', (route) => {
    const syncError = 'package packages/bark: compose.yaml: invalid image'
    sources = [primary, { ...secondary, syncError }]
    return route.fulfill({ status: 422, json: { code: 'MARKETPLACE_SYNC_FAILED', detail: syncError } })
  })
  handlers.set('DELETE /marketplaces/mkt_secondary', (route) => {
    sources = [primary]
    return route.fulfill({ status: 204 })
  })
  await open('catalog')
  await page.getByRole('link', { name: 'Marketplaces' }).click()
  await page.getByRole('button', { name: 'Add Marketplace' }).press('Enter')
  const add = page.getByRole('dialog', { name: 'Add Marketplace' })
  const url = add.getByLabel('Git repository URL')
  await url.waitFor()
  assert.equal(await isFocused(url), true)
  await url.fill(secondary.repositoryUrl)
  await add.getByLabel('Branch, tag, or commit (optional)').fill('release')
  await add.getByRole('button', { name: 'Add Marketplace' }).press('Enter')
  await page.getByText(secondary.repositoryUrl, { exact: true }).waitFor()
  await page.getByRole('button', { name: /Sync Duckyard Apps .*secondary/ }).click()
  await page.getByRole('alert').filter({ hasText: 'compose.yaml: invalid image' }).waitFor()
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)

  const posted = deferred()
  handlers.set('POST /instances', (route) => {
    posted.resolve(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: 'op_1' } })
  })
  await page.getByRole('link', { name: 'Catalog', exact: true }).last().click()
  const pick = page.getByRole('button', { name: /Install Bark 2\.3\.9 from Duckyard Apps .*secondary/ })
  await pick.press('Enter')
  const install = page.getByRole('dialog', { name: 'Install Bark' })
  await install.getByText(/2\.3\.9 .*secondary/).waitFor()
  await install.getByLabel('Target host').selectOption(host.id)
  await install.getByRole('button', { name: 'Install application' }).click()
  assert.deepEqual(await posted.promise, { sourceId: secondary.id, appId: 'bark', version: '2.3.9', instanceId: 'bark', hostId: host.id, config: {} })
  await page.waitForURL(`**/#/instances/${instance.id}`)

  await open('catalog/marketplaces')
  await page.getByRole('button', { name: /Remove Duckyard Apps .*secondary/ }).click()
  const remove = page.getByRole('dialog', { name: 'Remove Duckyard Apps?' })
  await remove.getByRole('button', { name: 'Remove Marketplace' }).press('Enter')
  await page.getByText(secondary.repositoryUrl, { exact: true }).waitFor({ state: 'detached' })
  await page.getByRole('link', { name: 'Catalog', exact: true }).last().click()
  await page.getByRole('button', { name: /Install Bark 2\.3\.9 .*primary/ }).waitFor()
  assert.equal(await pick.count(), 0)
})


browserTest('install suggests a valid instance ID for a package with consecutive or trailing hyphens', async ({ page, open, handlers }) => {
  const appId = 'probe--tools-'
  handlers.set('GET /apps', (route) => route.fulfill({ json: [{
    ...app, metadata: { id: appId, name: 'Probe Tools', version: '1.0.0' },
  }] }))
  const posted = deferred()
  handlers.set('POST /instances', (route) => {
    posted.resolve(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })
  await open('catalog')
  await page.getByRole('button', { name: /^Install Probe Tools/ }).click()
  const install = page.getByRole('dialog', { name: 'Install Probe Tools' })
  assert.equal(await install.getByLabel('Instance ID').inputValue(), 'probe-tools')
  await install.getByLabel('Target host').selectOption(host.id)
  await install.getByRole('button', { name: 'Install application' }).click()
  assert.deepEqual(await posted.promise, { sourceId: app.source.id, appId, version: '1.0.0', instanceId: 'probe-tools', hostId: host.id, config: {} })
})

browserTest('installation can reuse data from an uninstalled instance on the selected host', async ({ page, open, handlers }) => {
  const otherHost = { ...host, id: 'host_2', name: 'Other host' }
  const source = { instanceId: 'retired-fixture', deploymentId: 'dep_retired', packageVersion: '0.9.0', updatedAt: instance.updatedAt }
  const loadCandidates = deferred()
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [host, otherHost] }))
  handlers.set(`GET /hosts/${host.id}/retained-data`, async (route) => {
    assert.equal(new URL(route.request().url()).searchParams.get('packageId'), app.metadata.id)
    await loadCandidates.promise
    return route.fulfill({ json: [source] })
  })
  handlers.set(`GET /hosts/${otherHost.id}/retained-data`, (route) => route.fulfill({ json: [] }))
  handlers.set(`GET /hosts/${otherHost.id}/instances`, (route) => route.fulfill({ json: [] }))
  const posted = deferred()
  handlers.set('POST /instances', (route) => {
    posted.resolve(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })

  await open('catalog')
  await page.getByRole('button', { name: /^Install / }).click()
  const install = page.getByRole('dialog', { name: `Install ${app.metadata.name}` })
  const target = install.getByLabel('Target host')
  const reuse = install.getByLabel('Reuse data')
  assert.equal(await reuse.count(), 0)
  await target.selectOption(host.id)
  try {
    await install.getByRole('status').filter({ hasText: 'Checking for retained data…' }).waitFor()
    assert.equal(await install.getByRole('button', { name: 'Install application' }).isDisabled(), true)
    assert.equal(await reuse.count(), 0)
  } finally {
    loadCandidates.resolve()
  }
  await reuse.waitFor()
  assert.equal(await reuse.inputValue(), '')
  await reuse.selectOption({ label: `${source.instanceId} · ${source.packageVersion}` })
  const loadedOther = page.waitForResponse((response) => new URL(response.url()).pathname === `/api/v1/hosts/${otherHost.id}/retained-data`)
  await target.selectOption(otherHost.id)
  await loadedOther
  await reuse.waitFor({ state: 'detached' })
  await target.selectOption(host.id)
  await reuse.waitFor()
  assert.equal(await reuse.inputValue(), '')
  await reuse.selectOption(source.instanceId)
  assert.equal(await reuse.getAttribute('aria-describedby'), 'inherit-data-ownership')
  await install.getByText('Queuing this installation assigns the data to the new instance, even if installation fails.').waitFor()
  await install.getByRole('button', { name: 'Install and reuse data' }).press('Enter')
  assert.deepEqual(await posted.promise, {
    sourceId: app.source.id, appId: app.metadata.id, version: app.metadata.version, instanceId: app.metadata.id,
    hostId: host.id, inheritDataFrom: source.instanceId, config: {},
  })
})

browserTest('Marketplaces preserve keyboard focus and report the current sync result', async ({ page, open, handlers }) => {
  const oldError = 'Previous sync error'
  const source = {
    id: 'mkt_main', name: 'Duckyard Apps', repositoryUrl: 'file:///fixtures/shared', ref: 'refs/heads/main',
    commit: 'a'.repeat(40), syncedAt: '2026-11-25T10:00:00Z', syncError: oldError,
  }
  const other = { ...source, id: 'mkt_tag', ref: 'refs/tags/main', syncError: undefined }
  const finishSync = deferred()
  const releaseRefresh = deferred()
  const updated = { ...source, syncedAt: '2026-11-25T10:01:00Z', commit: 'b'.repeat(40), syncError: undefined }
  let syncing = false
  handlers.set('GET /marketplaces', async (route) => {
    if (syncing) await releaseRefresh.promise
    return route.fulfill({ json: [syncing ? updated : source, other] })
  })
  handlers.set('POST /marketplaces/mkt_main/sync', async (route) => {
    syncing = true
    await finishSync.promise
    return route.fulfill({ json: updated })
  })

  await open('catalog/marketplaces')
  const rows = page.getByRole('listitem').filter({ hasText: source.repositoryUrl })
  const row = rows.filter({ hasText: source.ref })
  const sync = row.getByRole('button', { name: /^Sync/ })
  await sync.press('Enter')
  await row.getByText(/^Syncing/).first().waitFor()
  assert.equal(await isFocused(sync), true, 'Sync must remain the keyboard focus while the request runs')
  finishSync.resolve()
  const syncStatus = page.getByRole('status').filter({ hasText: 'Marketplace synced' })
  await syncStatus.waitFor()
  assert.match(await syncStatus.textContent(), /refs\/heads\/main/)
  assert.equal(await page.getByRole('status').count(), 1)
  assert.equal(await page.getByText(oldError).count(), 0, 'A successful reply supersedes the old error before the list refresh')
  await row.getByText(updated.commit.slice(0, 12), { exact: true }).waitFor()
  releaseRefresh.resolve()

  const deletes = rows.getByRole('button', { name: /^Remove/ })
  const labels = await deletes.evaluateAll((buttons) => buttons.map((button) => button.getAttribute('aria-label') ?? button.textContent))
  assert.equal(new Set(labels).size, 2, 'The remove controls identify distinct refs in the same repository')
  await row.getByRole('button', { name: /^Remove/ }).press('Enter')
  const dialog = page.getByRole('dialog')
  await dialog.getByText(source.ref, { exact: false }).waitFor()
  await page.keyboard.press('Escape')

  const heading = page.getByRole('heading', { name: 'Marketplaces', exact: true })
  const fits = await heading.evaluate((element) => {
    const range = document.createRange()
    range.selectNodeContents(element)
    return range.getClientRects().length === 1
  })
  assert.equal(fits, true, 'The page heading must fit without splitting its word at 320px')
})

browserTest('Marketplaces show a persisted sync error after a concurrent attempt finishes', async ({ page, open, handlers }) => {
  const main = {
    id: 'mkt_main', name: 'Main', repositoryUrl: 'file:///fixtures/main',
    commit: 'a'.repeat(40), syncedAt: '2026-11-25T10:00:00Z',
  }
  const other = { ...main, id: 'mkt_other', name: 'Other', repositoryUrl: 'file:///fixtures/other' }
  const conflict = 'This Marketplace is already syncing.'
  const failedSync = 'The repository does not have the requested ref.'
  let storedMain = main
  handlers.set('GET /marketplaces', (route) => route.fulfill({ json: [storedMain, other] }))
  handlers.set('POST /marketplaces/mkt_main/sync', (route) => route.fulfill({
    status: 409, json: { code: 'MARKETPLACE_SYNC_IN_PROGRESS', detail: conflict },
  }))
  handlers.set('POST /marketplaces/mkt_other/sync', (route) => {
    storedMain = { ...main, syncError: failedSync }
    return route.fulfill({ json: other })
  })
  await open('catalog/marketplaces')
  const row = page.getByRole('listitem').filter({ hasText: main.repositoryUrl })
  await row.getByRole('button', { name: /^Sync / }).press('Enter')
  await row.getByRole('alert').filter({ hasText: conflict }).waitFor()
  await page.getByRole('button', { name: /^Sync Other / }).press('Enter')
  await row.getByRole('alert').filter({ hasText: failedSync }).waitFor()
})
