import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { chromium, firefox, webkit } from 'playwright'
import { createServer } from 'vite'

const host = {
  id: 'host_1', name: 'Test host', connectionStatus: 'online',
  runtimeStatus: 'ready', managementStatus: 'active', dataInheritanceSupported: true,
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
  requiresManagedStartup: false,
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
// Safari's default Tab order on macOS skips buttons and links; Option+Tab includes them.
const tabKey = () => browser.browserType() === webkit && process.platform === 'darwin' ? 'Alt+Tab' : 'Tab'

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
  if (process.platform === 'darwin') {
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
  } else {
    // xterm sends Ctrl+V to the shell as ^V, and only Cmd+V pastes, so type the text elsewhere.
    await page.keyboard.insertText('paste-ä')
  }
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
  await page.keyboard.press(tabKey())
  assert.equal(await isFocused(shell), true)
  await shell.selectOption('ash')
  await page.keyboard.press(tabKey())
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
  const tab = tabKey()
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

browserTest('Applications opens first-host registration after the host inventory confirms it is empty', async ({ page, open, handlers }) => {
  const respond = deferred()
  handlers.set('GET /instances', (route) => route.fulfill({ json: [] }))
  handlers.set('GET /hosts', async (route) => {
    await respond.promise
    await route.fulfill({ status: 503, json: { detail: 'Could not load hosts.' } })
  })
  await open('apps')
  const register = page.getByRole('link', { name: 'Register host' })
  try {
    await page.getByText('Checking host status…', { exact: true }).waitFor()
    assert.equal(await register.count(), 0)
    assert.equal(await page.getByRole('link', { name: 'Install app' }).count(), 0)
  } finally {
    respond.resolve()
  }
  const error = page.getByRole('alert').filter({ hasText: 'Host status unavailable.' })
  await error.waitFor()
  assert.equal(await register.count(), 0)

  handlers.set('GET /hosts', (route) => route.fulfill({ json: [] }))
  await error.getByRole('button', { name: 'Retry' }).click()
  await register.click()
  const dialog = page.getByRole('dialog', { name: 'Register host' })
  await dialog.waitFor()
  assert.equal(await isFocused(dialog.getByLabel('Host name')), true)
  await dialog.getByRole('button', { name: 'Cancel' }).click()
  await dialog.waitFor({ state: 'hidden' })
  await page.waitForURL('**/#/hosts')
  await page.getByText('No hosts registered', { exact: true }).waitFor()
  await page.goBack()
  await register.waitFor()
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
  const dialog = page.getByRole('dialog', { name: 'Register host' })
  assert.match(await dialog.innerText(), /Run the Linux Agent on alpha using a Server HTTPS address/)
  assert.match(await dialog.innerText(), /wait for the Agent to show Online and Docker to show Ready/)
  const command = await dialog.getByLabel('Agent startup command').inputValue()
  assert.deepEqual(command.split('\n').map((line) => line.trim().replace(/ \\$/, '')), [
    './duckyard-agent',
    '--server https://duckyard.example:8443',
    '--ca ./ca.crt',
    '--state-dir ./duckyard-agent-state',
    '--enrollment-token-file ./enrollment-token',
  ])
  assert.ok(!command.includes(token.token))
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth))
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

const focusedText = (page, text) => page.waitForFunction((expected) => document.activeElement?.textContent?.trim() === expected, text)

browserTest('instance actions keep keyboard focus when rejected and move it to the queued operation', async ({ page, open, handlers }) => {
  let latest = instance
  const queuedOperation = (id, type) => {
    latest = { ...instance, operationId: id, operationStatus: 'succeeded', desiredState: type === 'uninstall' ? 'uninstalled' : 'running' }
    handlers.set(`GET /operations/${id}`, (route) => route.fulfill({ json: { ...operation, id, type } }))
    handlers.set(`GET /operations/${id}/events`, (route) => route.fulfill({ json: [] }))
    return { status: 202, json: { operationId: id, instanceId: instance.id, status: 'queued' } }
  }
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: latest }))
  let release = deferred()
  let accept = false
  handlers.set(`POST /instances/${instance.id}/actions`, async (route) => {
    if (accept) return route.fulfill(queuedOperation('op_2', 'restart'))
    await release.promise
    return route.fulfill({ status: 503, json: { detail: 'The Server is restarting.' } })
  })
  handlers.set(`DELETE /instances/${instance.id}`, (route) => route.fulfill(queuedOperation('op_3', 'uninstall')))
  await open(`instances/${instance.id}`)
  const restart = page.getByRole('button', { name: 'Restart', exact: true })
  const rejected = page.getByRole('alert').filter({ hasText: 'The Server is restarting.' })
  await restart.focus()
  await page.keyboard.press('Enter')
  await page.waitForFunction((button) => button.disabled, await restart.elementHandle())
  release.resolve()
  await rejected.waitFor()
  await focusedText(page, 'Restart')

  // Focus the administrator moves while the request runs stays where they put it.
  release = deferred()
  await page.keyboard.press('Enter')
  await page.waitForFunction((button) => button.disabled, await restart.elementHandle())
  const logs = page.getByRole('button', { name: 'Logs', exact: true })
  await logs.focus()
  release.resolve()
  await page.waitForFunction((button) => !button.disabled, await restart.elementHandle())
  assert.equal(await isFocused(logs), true)

  accept = true
  await restart.focus()
  await page.keyboard.press('Enter')
  await focusedText(page, 'Latest operation')
  assert.equal(await isFocused(page.getByRole('heading', { name: 'Latest operation' })), true)

  const uninstall = page.getByRole('button', { name: 'Uninstall app', exact: true })
  await page.waitForFunction((button) => !button.disabled, await uninstall.elementHandle())
  await uninstall.click()
  await page.getByRole('button', { name: 'Uninstall application', exact: true }).focus()
  await page.keyboard.press('Enter')
  await page.getByRole('dialog').waitFor({ state: 'detached' })
  await focusedText(page, 'Latest operation')
})

browserTest('an operation accepted while the terminal is open does not move focus later', async ({ page, open, handlers }) => {
  let latest = instance
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: latest }))
  handlers.set('GET /operations/op_2', (route) => route.fulfill({ json: { ...operation, id: 'op_2', type: 'restart' } }))
  handlers.set('GET /operations/op_2/events', (route) => route.fulfill({ json: [] }))
  const release = deferred()
  handlers.set(`POST /instances/${instance.id}/actions`, async (route) => {
    await release.promise
    latest = { ...instance, operationId: 'op_2' }
    return route.fulfill({ status: 202, json: { operationId: 'op_2', instanceId: instance.id, status: 'queued' } })
  })
  await open(`instances/${instance.id}`)
  const restart = page.getByRole('button', { name: 'Restart', exact: true })
  await restart.focus()
  await page.keyboard.press('Enter')
  await page.waitForFunction((button) => button.disabled, await restart.elementHandle())
  await page.getByRole('button', { name: 'Terminal', exact: true }).click()
  const detail = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith('/operations/op_2'))
  release.resolve()
  await detail
  const overview = page.getByRole('button', { name: 'Overview', exact: true })
  await overview.focus()
  await page.keyboard.press('Enter')
  await page.getByRole('heading', { name: 'Latest operation' }).waitFor()
  assert.equal(await isFocused(overview), true)
})

browserTest('configuration submissions keep keyboard focus when rejected and move it to the queued operation', async ({ page, open, handlers }) => {
  let latest = instance
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: latest }))
  let release = deferred()
  let reply = 'port conflict'
  handlers.set(`PATCH /instances/${instance.id}/config`, async (route) => {
    if (reply === 'accept') {
      latest = { ...latest, operationId: 'op_2', operationStatus: 'queued' }
      handlers.set('GET /operations/op_2', (next) => next.fulfill({ json: { ...operation, id: 'op_2', type: 'apply_config', status: 'queued', phase: 'queued' } }))
      handlers.set('GET /operations/op_2/events', (next) => next.fulfill({ json: [] }))
      return route.fulfill({ status: 202, json: { operationId: 'op_2', instanceId: instance.id, status: 'queued' } })
    }
    await release.promise
    if (reply === 'revision conflict') {
      latest = { ...instance, revision: 2, config: { ...instance.config, COUNT: 2 } }
      return route.fulfill({ status: 409, json: { code: 'REVISION_CONFLICT', detail: 'Reload the instance before saving changes.' } })
    }
    return route.fulfill({ status: 409, json: { code: 'PORT_CONFLICT', detail: 'Port 8081/tcp on this Host is reserved by instance other.' } })
  })
  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Configuration', exact: true }).click()
  await page.getByRole('textbox', { name: 'Title' }).fill('changed')
  const apply = await page.getByRole('button', { name: 'Apply configuration' }).elementHandle()
  await apply.focus()
  await page.keyboard.press('Enter')
  await page.waitForFunction((button) => button.disabled, apply)
  release.resolve()
  await page.getByRole('alert').filter({ hasText: 'reserved by instance other' }).waitFor()
  await focusedText(page, 'Apply configuration')

  // Apply stays disabled after a revision conflict, so focus returns to the editor.
  reply = 'revision conflict'
  release = deferred()
  await page.keyboard.press('Enter')
  await page.waitForFunction((button) => button.disabled, apply)
  release.resolve()
  await page.getByRole('button', { name: 'Keep edits on revision 2' }).waitFor()
  await focusedText(page, 'Deployment configuration')

  reply = 'accept'
  await page.getByRole('button', { name: 'Keep edits on revision 2' }).click()
  await focusedText(page, 'Apply configuration')
  await page.keyboard.press('Enter')
  await focusedText(page, 'Latest operation')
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

browserTest('operation polling recovers from a read failure and stops once the result is final', async ({ page, open, handlers }) => {
  await page.clock.install()
  let status = 'queued'
  let unavailable = false
  let reads = 0
  handlers.set('GET /operations/op_1', (route) => {
    reads++
    return unavailable
      ? route.fulfill({ status: 503, json: { detail: 'Operation status temporarily unavailable.' } })
      : route.fulfill({ json: { ...operation, status, phase: status } })
  })
  handlers.set('GET /operations/op_1/events', (route) => route.fulfill({ json: status === 'succeeded' ? [{
    deploymentGeneration: 1, phase: 'succeeded', message: 'Deployment finished.', at: instance.updatedAt,
  }] : [] }))

  await open('operations/op_1')
  const events = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Operation events', exact: true }) })
  await events.getByText('Queued', { exact: true }).waitFor()
  status = 'running'
  await page.clock.runFor(1700)
  await events.getByText('Running', { exact: true }).waitFor()

  unavailable = true
  await page.clock.runFor(1700)
  await page.getByText('Operation status temporarily unavailable.', { exact: true }).waitFor()
  unavailable = false
  status = 'succeeded'
  await page.clock.runFor(1700)
  await events.getByText('Deployment finished.', { exact: true }).waitFor()
  assert.equal(await page.getByText('Operation status temporarily unavailable.', { exact: true }).count(), 0)

  async function assertFinalReadCount() {
    const finalReads = reads
    await page.clock.runFor(3500)
    await page.evaluate(() => fetch('/api/v1/session'))
    assert.equal(reads, finalReads)
  }
  await assertFinalReadCount()

  await page.getByRole('link', { name: instance.id, exact: true }).click()
  const latest = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Latest operation', exact: true }) })
  await latest.getByText('Install', { exact: true }).waitFor()
  await assertFinalReadCount()

  handlers.set(`POST /instances/${instance.id}/actions`, (route) => route.fulfill({
    status: 202, json: { instanceId: instance.id, operationId: 'op_2', status: 'queued' },
  }))
  handlers.set('GET /operations/op_2', (route) => route.fulfill({
    json: { ...operation, id: 'op_2', status: 'queued', phase: 'queued', type: 'restart' },
  }))
  handlers.set('GET /operations/op_2/events', (route) => route.fulfill({ json: [] }))
  await page.getByRole('button', { name: 'Restart', exact: true }).click()
  await latest.getByText('Restart', { exact: true }).waitFor()
  await latest.getByText('Queued', { exact: true }).waitFor()
})

for (const [label, target, reason] of [
  ['offline', { connectionStatus: 'offline', runtimeStatus: 'not_ready', lastSeen: instance.updatedAt }, 'The target Host is offline.'],
  ['waiting for its first heartbeat', { connectionStatus: 'offline', runtimeStatus: 'unknown' }, 'Waiting for the Agent to send its first heartbeat.'],
  ['Docker not ready', { connectionStatus: 'online', runtimeStatus: 'not_ready', lastSeen: instance.updatedAt }, 'Docker is not ready on the target Host.'],
]) {
  browserTest(`queued operation explains a Host that is ${label} on both pages`, async ({ page, open, handlers }) => {
    let status = 'queued'
    let hostState = { ...host, ...target }
    let hostUnavailable = false
    handlers.set('GET /hosts', (route) => hostUnavailable
      ? route.fulfill({ status: 503, json: { detail: 'Hosts unavailable.' } })
      : route.fulfill({ json: [hostState] }))
    handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: { ...instance, operationStatus: status } }))
    handlers.set('GET /operations/op_1', (route) => route.fulfill({ json: { ...operation, status, phase: status } }))
    handlers.set('GET /operations/op_1/events', (route) => route.fulfill({ json: [{
      deploymentGeneration: 1, phase: 'queued', message: 'Waiting for the assigned Agent.', at: instance.updatedAt,
    }] }))
    await page.clock.install()
    await open(`instances/${instance.id}`)
    const waiting = page.getByRole('status').filter({ hasText: reason })
    const hostLink = waiting.getByRole('link', { name: 'View target Host' })
    await waiting.waitFor()
    assert.equal(await hostLink.getAttribute('href'), `#/hosts/${host.id}`)
    await page.getByRole('link', { name: 'View operation' }).click()
    await waiting.waitFor()
    assert.equal(await hostLink.getAttribute('href'), `#/hosts/${host.id}`)
    await page.getByText('Waiting for the assigned Agent.', { exact: true }).waitFor()
    hostUnavailable = true
    await page.clock.runFor(3600)
    await waiting.waitFor({ state: 'hidden' })
    await page.getByText('Waiting for the assigned Agent.', { exact: true }).waitFor()
    hostUnavailable = false
    hostState = host
    status = 'succeeded'
    await page.clock.runFor(3600)
    await page.getByText('Succeeded', { exact: true }).waitFor()
    assert.equal(await page.getByRole('link', { name: 'View target Host' }).count(), 0)
    assert.equal(await page.locator('.page-heading code').textContent(), operation.id)
  })
}

browserTest('a claimed operation clears the wait reason even while its detail response is behind', async ({ page, open, handlers }) => {
  let status = 'queued'
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [{ ...host, connectionStatus: 'offline' }] }))
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: { ...instance, operationStatus: status } }))
  handlers.set('GET /operations/op_1', (route) => route.fulfill({ json: { ...operation, status: 'queued', phase: 'queued' } }))
  await page.clock.install()
  await open(`instances/${instance.id}`)
  const waiting = page.getByText('The target Host is offline.')
  await waiting.waitFor()
  status = 'running'
  await page.clock.runFor(3100)
  await waiting.waitFor({ state: 'hidden' })
  const latest = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Latest operation', exact: true }) })
  await latest.getByText('Running', { exact: true }).waitFor()
})

browserTest('queued operation shows generic waiting when Host status and event history are unknown', async ({ page, open, handlers }) => {
  handlers.set('GET /hosts', (route) => route.fulfill({ status: 503, json: { detail: 'Hosts unavailable.' } }))
  handlers.set('GET /operations/op_1', (route) => route.fulfill({ json: { ...operation, status: 'queued', phase: 'queued' } }))
  handlers.set('GET /operations/op_1/events', (route) => route.fulfill({ status: 503, json: { detail: 'Events unavailable.' } }))
  await open('operations/op_1')
  await page.getByText('Events unavailable.', { exact: true }).waitFor()
  await page.getByText('Waiting for the target agent.', { exact: true }).waitFor()
  assert.equal(await page.getByRole('link', { name: 'View target Host' }).count(), 0)
})

browserTest('operation history finds a retired application and preserves earlier failures after retry', async ({ page, open, handlers }) => {
  const failed = {
    ...operation, status: 'failed', phase: 'failed', errorCode: 'HEALTH_CHECK_FAILED', error: 'Health check failed.',
    failure: { service: 'web', phase: 'checking_health', reason: 'timeout', diagnostic: 'worker changed during startup' },
  }
  const retry = { ...operation, type: 'start', id: 'op_2', deploymentGeneration: 2 }
  const retired = { ...operation, type: 'uninstall', id: 'op_3', deploymentGeneration: 3 }
  const other = { ...operation, instanceId: 'other', id: 'op_other' }
  const requested = []
  let unavailable = true
  handlers.set('GET /instances', (route) => route.fulfill({ json: [] }))
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: {
    ...instance, operationId: retired.id, desiredState: 'uninstalled', observedState: 'uninstalled',
  } }))
  handlers.set('GET /operations', (route) => {
    const filter = new URL(route.request().url()).searchParams.get('instanceId')
    requested.push(filter)
    if (filter && unavailable) return route.fulfill({ status: 503, json: { detail: 'History unavailable.' } })
    return route.fulfill({ json: [other, retired, retry, failed].filter((item) => !filter || item.instanceId === filter) })
  })
  for (const item of [failed, retired]) {
    handlers.set(`GET /operations/${item.id}`, (route) => route.fulfill({ json: item }))
    handlers.set(`GET /operations/${item.id}/events`, (route) => route.fulfill({ json: [{
      phase: item.phase, message: item.error ?? 'Operation succeeded.', at: item.createdAt,
    }] }))
  }
  await open('apps')
  await page.getByRole('heading', { name: 'No applications installed' }).waitFor()
  assert.deepEqual(requested, [])
  await page.getByRole('link', { name: 'Operation history' }).press('Enter')
  const table = page.getByRole('table', { name: 'Recent operations' })
  await table.getByText('other', { exact: true }).waitFor()
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
  await table.getByRole('link', { name: instance.id, exact: true }).first().click()
  await page.getByRole('heading', { name: 'Latest operation', exact: true }).waitFor()
  await page.getByRole('link', { name: 'Operation history' }).click()
  const error = page.getByRole('alert').filter({ hasText: 'History unavailable.' })
  await error.waitFor()
  assert.equal(await table.count(), 0)
  unavailable = false
  await error.getByRole('button', { name: 'Retry' }).click()
  await table.getByText('HEALTH_CHECK_FAILED', { exact: true }).waitFor()
  assert.deepEqual(requested, [null, instance.id, instance.id])
  assert.deepEqual(await table.locator('tbody th a').allInnerTexts(), ['Uninstall', 'Start', 'Install'])
  assert.deepEqual(await table.locator('.status').allInnerTexts(), ['Succeeded', 'Succeeded', 'Failed'])
  await table.getByRole('link', { name: /^Install / }).press('Enter')
  await page.getByText(failed.failure.diagnostic, { exact: true }).waitFor()
  await page.getByRole('link', { name: 'Operation history' }).press('Enter')
  await table.getByText('HEALTH_CHECK_FAILED', { exact: true }).waitFor()
  assert.equal(requested.at(-1), instance.id)
  assert.equal(await table.getByText('other', { exact: true }).count(), 0)
  await page.setViewportSize({ width: 1280, height: 800 })
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
  await page.getByRole('link', { name: instance.id, exact: true }).click()
  await page.getByRole('link', { name: 'Applications', exact: true }).last().click()
  await page.getByRole('link', { name: 'Operation history' }).click()
  await table.getByText('other', { exact: true }).waitFor()
  assert.equal(await table.locator('thead th').evaluateAll((headers) => headers.every((header) => {
    const text = document.createRange()
    text.selectNodeContents(header)
    return text.getClientRects().length === 1
  })), true)
})

browserTest('history normalizes the instance filter before choosing columns and return links', async ({ page, open, handlers }) => {
  const filters = []
  handlers.set('GET /operations', (route) => {
    filters.push(new URL(route.request().url()).searchParams.get('instanceId'))
    return route.fulfill({ json: [operation] })
  })
  await open('operations?instance=%20')
  const table = page.getByRole('table')
  await table.waitFor()
  assert.equal(await table.getByRole('link', { name: instance.id, exact: true }).count(), 1)
  await open(`operations?instance=%20${instance.id}%20`)
  await page.locator('.back-link').filter({ hasText: instance.id }).waitFor()
  await table.waitFor()
  assert.deepEqual(filters, [null, instance.id])
  assert.equal(await page.locator('.back-link').getAttribute('href'), `#/instances/${instance.id}`)
})

browserTest('operation history refreshes a pending task through its final result', async ({ page, open, handlers }) => {
  await page.clock.install()
  let status = 'queued'
  let reads = 0
  handlers.set('GET /operations', (route) => {
    reads++
    return route.fulfill({ json: status ? [{ ...operation, status, phase: status }] : [] })
  })
  await open('operations')
  const table = page.getByRole('table', { name: 'Recent operations' })
  await table.locator('.status').filter({ hasText: 'Queued' }).waitFor()
  status = 'succeeded'
  await page.clock.runFor(3500)
  await table.getByText('Succeeded', { exact: true }).waitFor()
  const settled = reads
  await page.clock.runFor(8000)
  assert.equal(reads, settled)
  status = ''
  await page.getByRole('button', { name: 'Refresh operations' }).click()
  await page.getByText('No operations found.', { exact: true }).waitFor()
  assert.equal(await table.count(), 0)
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

browserTest('a failed configuration restores nonsecret edits for a successful retry', async ({ page, open, handlers }) => {
  const instancePath = `/instances/${instance.id}`
  let latest = {
    ...instance,
    configFields: [...instance.configFields, { key: 'TOKEN', type: 'secret', label: 'API token' }],
    configuredSecrets: ['TOKEN'],
  }
  const failed = { ...operation, id: 'op_2', type: 'configure', status: 'failed', phase: 'failed', error: 'Health check failed' }
  const succeeded = { ...operation, id: 'op_3', type: 'configure' }
  const checking = deferred()
  const checked = deferred()
  const requests = []
  handlers.set(`GET ${instancePath}`, (route) => route.fulfill({ json: latest }))
  handlers.set('GET /operations/op_2', async (route) => {
    checking.resolve()
    await checked.promise
    latest = { ...latest, operationStatus: 'failed' }
    return route.fulfill({ json: failed })
  })
  handlers.set('GET /operations/op_2/events', (route) => route.fulfill({ json: [] }))
  handlers.set('GET /operations/op_3', (route) => route.fulfill({ json: succeeded }))
  handlers.set('GET /operations/op_3/events', (route) => route.fulfill({ json: [] }))
  handlers.set(`PATCH ${instancePath}/config`, (route) => {
    requests.push(route.request().postDataJSON())
    if (requests.length === 1) latest = { ...latest, operationId: failed.id, operationStatus: 'queued' }
    else latest = {
      ...latest, operationId: succeeded.id, operationStatus: 'succeeded', revision: 2,
      config: { ...latest.config, TITLE: 'candidate' },
    }
    return route.fulfill({ status: 202, json: { operationId: latest.operationId, instanceId: instance.id, status: 'queued' } })
  })

  await open(`instances/${instance.id}`)
  const configuration = page.getByRole('button', { name: 'Configuration', exact: true })
  const overview = page.getByRole('button', { name: 'Overview', exact: true })
  const continueEditing = page.getByRole('button', { name: 'Continue editing failed configuration' })
  const titleField = page.getByLabel('Title', { exact: true })
  const tokenField = page.getByLabel('API token', { exact: true })
  const apply = page.getByRole('button', { name: 'Apply configuration' })
  await configuration.click()
  await titleField.fill('candidate')
  await tokenField.fill('unapplied secret')
  await apply.click()
  await checking.promise
  await configuration.click()
  assert.equal(await tokenField.inputValue(), '')
  assert.equal(await apply.isDisabled(), true)
  await overview.click()
  assert.equal(await continueEditing.count(), 0)
  checked.resolve()
  await continueEditing.waitFor()
  await page.getByRole('link', { name: 'View operation' }).click()
  await page.getByRole('heading', { name: 'Configure operation', exact: true }).waitFor()
  await page.getByRole('link', { name: instance.id, exact: true }).click()
  await continueEditing.click()
  assert.equal(await isFocused(page.getByRole('heading', { name: 'Deployment configuration' })), true)
  assert.equal(await titleField.inputValue(), 'candidate')
  assert.equal(await tokenField.inputValue(), '')
  await page.getByText('Re-enter any secret changes you want to apply.').waitFor()
  await apply.click()
  await page.getByText('Succeeded', { exact: true }).first().waitFor()
  await configuration.click()
  await page.getByText('Revision 2', { exact: true }).waitFor()
  assert.equal(await titleField.inputValue(), 'candidate')
  assert.equal(await page.getByRole('button', { name: 'Discard changes' }).count(), 0)
  assert.deepEqual(requests, [
    { config: { TITLE: 'candidate', TOKEN: 'unapplied secret' }, expectedRevision: 1 },
    { config: { TITLE: 'candidate' }, expectedRevision: 1 },
  ])
})

for (const choice of ['discard', 'keep']) browserTest(`instance terminal status recovers the matching draft while unavailable details can be retried (${choice})`, async ({ page, open, handlers }) => {
  const instancePath = `/instances/${instance.id}`
  const failed = { ...operation, id: 'op_2', type: 'apply_config', status: 'failed', phase: 'failed' }
  const later = { ...operation, id: 'op_3', type: 'apply_config' }
  const retriedOperation = { ...operation, id: 'op_4', type: 'apply_config' }
  let latest = instance
  let detailsUnavailable = true
  const requests = []
  const retryReceived = deferred()
  const releaseRetry = deferred()
  handlers.set(`GET ${instancePath}`, (route) => route.fulfill({ json: latest }))
  handlers.set('GET /operations/op_2', (route) => detailsUnavailable
    ? route.fulfill({ status: 503, json: { detail: 'Configuration diagnostics unavailable.' } })
    : route.fulfill({ json: failed }))
  handlers.set('GET /operations/op_2/events', (route) => route.fulfill({ json: [] }))
  handlers.set('GET /operations/op_3', (route) => route.fulfill({ json: later }))
  handlers.set('GET /operations/op_3/events', (route) => route.fulfill({ json: [] }))
  handlers.set(`GET /operations/${retriedOperation.id}`, (route) => route.fulfill({ json: retriedOperation }))
  handlers.set(`GET /operations/${retriedOperation.id}/events`, (route) => route.fulfill({ json: [] }))
  handlers.set(`PATCH ${instancePath}/config`, async (route) => {
    const body = route.request().postDataJSON()
    requests.push(body)
    if (requests.length === 1) latest = { ...instance, operationId: failed.id, operationStatus: 'failed' }
    else {
      retryReceived.resolve()
      await releaseRetry.promise
      latest = { ...latest, operationId: retriedOperation.id, revision: 3, config: { ...latest.config, ...body.config } }
    }
    return route.fulfill({ status: 202, json: { operationId: latest.operationId, instanceId: instance.id, status: 'queued' } })
  })

  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Configuration', exact: true }).click()
  await page.getByLabel('Title', { exact: true }).fill('failed changes')
  await page.getByRole('button', { name: 'Apply configuration' }).click()
  const recover = page.getByRole('button', { name: 'Continue editing failed configuration' })
  const restart = page.getByRole('button', { name: 'Restart', exact: true })
  await recover.waitFor()
  assert.equal(await restart.isEnabled(), true)
  const latestError = page.getByRole('alert').filter({ hasText: 'Could not load operation details. Configuration diagnostics unavailable.' })
  await latestError.waitFor()
  assert.equal(await latestError.getByRole('button', { name: 'Retry' }).isEnabled(), true)

  // The operation route can still return to the instance without loaded operation details.
  await page.getByRole('link', { name: 'View operation' }).click()
  await page.getByText('Configuration diagnostics unavailable.', { exact: true }).waitFor()
  latest = { ...instance, operationId: later.id, revision: 2, config: { TITLE: 'newer revision', COUNT: 3 } }
  await page.getByRole('link', { name: instance.id, exact: true }).click()
  const oldError = page.getByRole('alert').filter({ hasText: 'Could not load the configuration operation details. Configuration diagnostics unavailable.' })
  await oldError.waitFor()
  assert.equal(await restart.isEnabled(), true)
  assert.equal(await page.getByRole('link', { name: 'View failed configuration operation' }).getAttribute('href'),
    `#/operations/op_2?instance=${instance.id}`)
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
  detailsUnavailable = false
  const retried = page.waitForResponse((response) => response.url().endsWith('/operations/op_2') && response.ok())
  await oldError.getByRole('button', { name: 'Retry' }).click()
  await retried
  await oldError.waitFor({ state: 'hidden' })
  await recover.click()
  assert.equal(await page.getByLabel('Title', { exact: true }).inputValue(), 'failed changes')
  await page.getByText('Configuration was updated elsewhere.', { exact: false }).waitFor()
  await page.getByText('Current value: newer revision').waitFor()
  assert.equal(await page.getByLabel('Count', { exact: true }).inputValue(), '3')
  const apply = page.getByRole('button', { name: 'Apply configuration' })
  assert.equal(await apply.isDisabled(), true)
  if (choice === 'discard') {
    await page.getByRole('button', { name: 'Discard changes', exact: true }).click()
    assert.equal(await page.getByLabel('Title', { exact: true }).inputValue(), 'newer revision')
    assert.equal(await apply.isDisabled(), true)
    await page.getByRole('button', { name: 'Overview', exact: true }).click()
    await recover.waitFor({ state: 'hidden' })
    assert.equal(requests.length, 1)
    return
  }
  await page.getByRole('button', { name: 'Keep edits on revision 2' }).click()
  await page.waitForFunction(() => document.activeElement?.textContent === 'Apply configuration')
  assert.equal(requests.length, 1)
  try {
    await apply.click()
    await retryReceived.promise
    await page.getByRole('button', { name: 'Submitting…', exact: true }).waitFor()
  } finally {
    releaseRetry.resolve()
  }
  await page.getByRole('button', { name: 'Overview', exact: true, pressed: true }).waitFor()
  await page.getByRole('button', { name: 'Configuration', exact: true }).click()
  await page.getByText('Revision 3', { exact: true }).waitFor()
  assert.deepEqual(requests, [
    { config: { TITLE: 'failed changes' }, expectedRevision: 1 },
    { config: { TITLE: 'failed changes' }, expectedRevision: 2 },
  ])
})

browserTest('each rejected configuration revision refreshes the instance without submitting again', async ({ page, open, handlers }) => {
  const instancePath = `/instances/${instance.id}`
  const refreshed = deferred()
  const release = deferred()
  const requests = []
  handlers.set(`GET ${instancePath}`, async (route) => {
    if (requests.length === 0) return route.fulfill({ json: instance })
    if (requests.length === 1) {
      refreshed.resolve()
      await release.promise
      return route.fulfill({ json: { ...instance, revision: 2, config: { TITLE: 'other edit', COUNT: 9 } } })
    }
    return route.fulfill({ json: { ...instance, revision: 3, config: { TITLE: 'later edit', COUNT: 10 } } })
  })
  handlers.set(`PATCH ${instancePath}/config`, (route) => {
    requests.push(route.request().postDataJSON())
    return route.fulfill({ status: 409, json: { code: 'REVISION_CONFLICT', detail: 'Reload the instance before saving changes.' } })
  })
  await open(`instances/${instance.id}`)
  await page.getByRole('button', { name: 'Configuration', exact: true }).click()
  const titleField = page.getByLabel('Title', { exact: true })
  const apply = page.getByRole('button', { name: 'Apply configuration' })
  await titleField.fill('my edit')
  await page.getByLabel('Count', { exact: true }).fill('01')
  await apply.click()
  try {
    await page.getByText('Loading the latest configuration…').waitFor()
    await refreshed.promise
    assert.equal(await apply.isDisabled(), true)
  } finally {
    release.resolve()
  }
  await page.getByText('Current value: other edit').waitFor()
  assert.equal(await titleField.inputValue(), 'my edit')
  assert.equal(await page.getByLabel('Count', { exact: true }).inputValue(), '9')
  assert.equal(await apply.isDisabled(), true)
  assert.deepEqual(requests, [{ config: { TITLE: 'my edit' }, expectedRevision: 1 }])
  await page.getByRole('button', { name: 'Keep edits on revision 2' }).focus()
  try {
    await page.keyboard.down('Enter')
    await page.waitForFunction(() => document.activeElement?.textContent === 'Apply configuration')
    await page.keyboard.down('Enter')
    assert.equal(await apply.isEnabled(), true, 'holding Enter to keep edits must not submit them')
    assert.equal(requests.length, 1)
  } finally {
    await page.keyboard.up('Enter')
  }
  await page.keyboard.press('Enter')
  await page.getByText('Current value: later edit').waitFor()
  assert.equal(await titleField.inputValue(), 'my edit')
  assert.equal(await page.getByLabel('Count', { exact: true }).inputValue(), '10')
  assert.equal(await apply.isDisabled(), true)
  await page.getByRole('button', { name: 'Keep edits on revision 3' }).waitFor()
  assert.deepEqual(requests, [
    { config: { TITLE: 'my edit' }, expectedRevision: 1 },
    { config: { TITLE: 'my edit' }, expectedRevision: 2 },
  ])
})

browserTest('a delayed configuration response cannot resurrect a superseded draft', async ({ page, open, handlers }) => {
  const instancePath = `/instances/${instance.id}`
  const firstQueued = deferred()
  const releaseFirst = deferred()
  let latest = instance
  for (const id of ['op_2', 'op_3']) {
    handlers.set(`GET /operations/${id}`, (route) => route.fulfill({ json: {
      ...operation, id, type: 'apply_config', status: 'failed', phase: 'failed',
    } }))
    handlers.set(`GET /operations/${id}/events`, (route) => route.fulfill({ json: [] }))
  }
  handlers.set(`GET ${instancePath}`, (route) => route.fulfill({ json: latest }))
  handlers.set(`PATCH ${instancePath}/config`, async (route) => {
    const first = route.request().postDataJSON().config.TITLE === 'older draft'
    const operationId = first ? 'op_2' : 'op_3'
    latest = { ...instance, operationId, operationStatus: 'failed' }
    if (first) {
      firstQueued.resolve()
      await releaseFirst.promise
    }
    return route.fulfill({ status: 202, json: { operationId, instanceId: instance.id, status: 'queued' } })
  })

  const configuration = page.getByRole('button', { name: 'Configuration', exact: true })
  const titleField = page.getByLabel('Title', { exact: true })
  const apply = page.getByRole('button', { name: 'Apply configuration' })
  const continueEditing = page.getByRole('button', { name: 'Continue editing failed configuration' })
  await open(`instances/${instance.id}`)
  await configuration.click()
  await titleField.fill('older draft')
  await apply.click()
  await firstQueued.promise
  await page.locator('.back-link').click()
  await page.getByRole('link', { name: `${instance.id} fixture · 1.0.0`, exact: true }).click()
  await configuration.click()
  await titleField.fill('newer draft')
  await apply.click()
  await continueEditing.click()
  assert.equal(await titleField.inputValue(), 'newer draft')
  await page.getByRole('button', { name: 'Discard changes' }).click()

  const olderResponse = page.waitForResponse((response) =>
    response.request().method() === 'PATCH' && response.request().postDataJSON().config.TITLE === 'older draft')
  releaseFirst.resolve()
  await (await olderResponse).finished()
  await page.getByRole('button', { name: 'Overview', exact: true }).click()
  assert.equal(await continueEditing.count(), 0)
  await configuration.click()
  assert.equal(await titleField.inputValue(), instance.config.TITLE)
})

browserTest('a late failed submission cannot add fields to ordinary configuration edits', async ({ page, open, handlers }) => {
  const instancePath = `/instances/${instance.id}`
  const failed = { ...operation, id: 'op_2', type: 'apply_config', status: 'failed', phase: 'failed' }
  const succeeded = { ...operation, id: 'op_3', type: 'apply_config' }
  const firstQueued = deferred()
  const releaseFirst = deferred()
  const secondRequest = deferred()
  let latest = instance
  for (const result of [failed, succeeded]) {
    handlers.set(`GET /operations/${result.id}`, (route) => route.fulfill({ json: result }))
    handlers.set(`GET /operations/${result.id}/events`, (route) => route.fulfill({ json: [] }))
  }
  handlers.set(`GET ${instancePath}`, (route) => route.fulfill({ json: latest }))
  handlers.set(`PATCH ${instancePath}/config`, async (route) => {
    const body = route.request().postDataJSON()
    if (latest.operationId === instance.operationId) {
      latest = { ...latest, operationId: failed.id, operationStatus: 'failed' }
      firstQueued.resolve()
      await releaseFirst.promise
      return route.fulfill({ status: 202, json: { operationId: failed.id, instanceId: instance.id, status: 'queued' } })
    }
    secondRequest.resolve(body)
    latest = { ...latest, operationId: succeeded.id, operationStatus: 'succeeded', revision: 2, config: { ...latest.config, ...body.config } }
    return route.fulfill({ status: 202, json: { operationId: succeeded.id, instanceId: instance.id, status: 'queued' } })
  })

  const configuration = page.getByRole('button', { name: 'Configuration', exact: true })
  const titleField = page.getByLabel('Title', { exact: true })
  const apply = page.getByRole('button', { name: 'Apply configuration' })
  try {
    await open(`instances/${instance.id}`)
    await configuration.click()
    await titleField.fill('failed title')
    await apply.click()
    await firstQueued.promise
    await page.locator('.back-link').click()
    await page.getByRole('link', { name: `${instance.id} fixture · 1.0.0`, exact: true }).click()
    await configuration.click()
    assert.equal(await titleField.inputValue(), instance.config.TITLE)
  } finally {
    releaseFirst.resolve()
  }

  // Wait for the delayed receipt to create a recovery entry in this workspace.
  await page.getByRole('button', { name: 'Overview', exact: true }).click()
  await page.getByRole('button', { name: 'Continue editing failed configuration' }).waitFor()
  await configuration.click()
  const ordinaryTitle = await titleField.inputValue()
  await page.getByLabel('Count', { exact: true }).fill('2')
  await apply.click()
  assert.deepEqual(await secondRequest.promise, { config: { COUNT: 2 }, expectedRevision: 1 })
  assert.equal(ordinaryTitle, instance.config.TITLE)
})

browserTest('loading a failed configuration draft asks before replacing current edits', async ({ page, open, handlers }) => {
  const instancePath = `/instances/${instance.id}`
  const failed = { ...operation, id: 'op_2', type: 'apply_config', status: 'failed', phase: 'failed' }
  const succeeded = { ...operation, id: 'op_3', type: 'apply_config' }
  const secondRequest = deferred()
  let latest = {
    ...instance,
    configFields: [...instance.configFields, { key: 'TOKEN', type: 'secret', label: 'API token' }],
    configuredSecrets: ['TOKEN'],
  }
  const requests = []
  for (const result of [failed, succeeded]) {
    handlers.set(`GET /operations/${result.id}`, (route) => route.fulfill({ json: result }))
    handlers.set(`GET /operations/${result.id}/events`, (route) => route.fulfill({ json: [] }))
  }
  handlers.set(`GET ${instancePath}`, (route) => route.fulfill({ json: latest }))
  handlers.set(`PATCH ${instancePath}/config`, (route) => {
    const body = route.request().postDataJSON()
    requests.push(body)
    if (requests.length === 1) latest = { ...latest, operationId: failed.id, operationStatus: 'failed' }
    else {
      secondRequest.resolve(body)
      latest = { ...latest, operationId: succeeded.id, operationStatus: 'succeeded', revision: 2, config: { ...latest.config, ...body.config } }
    }
    return route.fulfill({ status: 202, json: { operationId: latest.operationId, instanceId: instance.id, status: 'queued' } })
  })

  const configuration = page.getByRole('button', { name: 'Configuration', exact: true })
  const overview = page.getByRole('button', { name: 'Overview', exact: true })
  const titleField = page.getByLabel('Title', { exact: true })
  const countField = page.getByLabel('Count', { exact: true })
  const tokenField = page.getByLabel('API token', { exact: true })
  const apply = page.getByRole('button', { name: 'Apply configuration' })
  const continueEditing = page.getByRole('button', { name: 'Continue editing failed configuration' })
  const confirm = page.getByRole('dialog', { name: 'Switch to failed configuration draft?' })
  await open(`instances/${instance.id}`)
  await configuration.click()
  await titleField.fill('failed title')
  await tokenField.fill('failed test secret')
  await apply.click()
  await continueEditing.waitFor()
  await configuration.click()
  await countField.fill('7')
  await page.getByRole('button', { name: 'Discard changes', exact: true }).click()
  assert.equal(await titleField.inputValue(), instance.config.TITLE)
  assert.equal(await countField.inputValue(), '1')
  await overview.click()
  await continueEditing.waitFor()

  await configuration.click()
  await countField.fill('3')
  await tokenField.fill('new test secret')

  await overview.click()
  await continueEditing.click()
  const keep = confirm.getByRole('button', { name: 'Keep current edits', exact: true })
  await keep.waitFor()
  assert.equal(await isFocused(keep), true)
  await keep.click()
  await titleField.waitFor({ state: 'visible' })
  assert.equal(await titleField.inputValue(), instance.config.TITLE)
  assert.equal(await countField.inputValue(), '3')
  assert.equal(await tokenField.inputValue(), 'new test secret')

  await overview.click()
  await continueEditing.click()
  await confirm.getByRole('button', { name: 'Load failed draft', exact: true }).click()
  await titleField.waitFor({ state: 'visible' })
  assert.equal(await titleField.inputValue(), 'failed title')
  assert.equal(await countField.inputValue(), '1')
  assert.equal(await tokenField.inputValue(), '')
  await page.getByText('Re-enter any secret changes you want to apply.').waitFor()
  await apply.click()
  assert.deepEqual(await secondRequest.promise, { config: { TITLE: 'failed title' }, expectedRevision: 1 })
})

browserTest('the uninstall result links to eligible retained data', async ({ page, open, handlers }) => {
  const retired = { instanceId: instance.id, deploymentId: instance.deploymentId, packageVersion: instance.packageVersion, updatedAt: instance.updatedAt }
  let latest = instance
  let sources = [retired]
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [{ ...host, dataInheritanceSupported: true }] }))
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: latest }))
  handlers.set(`GET /hosts/${host.id}/retained-data`, (route) => route.fulfill({ json: sources }))
  handlers.set('GET /operations/op_2', (route) => route.fulfill({ json: { ...operation, id: 'op_2', type: 'uninstall' } }))
  handlers.set('GET /operations/op_2/events', (route) => route.fulfill({ json: [] }))
  handlers.set(`DELETE /instances/${instance.id}`, (route) => {
    latest = { ...instance, operationId: 'op_2', desiredState: 'uninstalled', observedState: 'uninstalled' }
    return route.fulfill({ status: 202, json: { operationId: 'op_2', instanceId: instance.id, status: 'queued' } })
  })
  await open(`instances/${instance.id}`)
  const reinstall = page.getByRole('link', { name: 'Reinstall with retained data' })
  await page.getByRole('button', { name: 'Uninstall app', exact: true }).click()
  assert.equal(await reinstall.count(), 0)
  await page.getByRole('button', { name: 'Uninstall application', exact: true }).click()
  await reinstall.click()
  await page.getByRole('heading', { name: 'Reinstall with retained data' }).waitFor()
  await page.getByRole('button', { name: /^Install W/ }).click()
  await page.getByLabel('Reuse data').waitFor()
  assert.equal(await page.getByLabel('Reuse data').inputValue(), instance.id)

  sources = []
  const refreshed = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith('/retained-data'))
  await open(`instances/${instance.id}`)
  await refreshed
  await page.getByRole('heading', { name: 'Latest operation', exact: true }).waitFor()
  assert.equal(await reinstall.count(), 0)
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
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: {
    ...instance, revision, config: { ...instance.config, COUNT: revision === 1 ? 1 : 9 },
  } }))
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
  await page.getByText('Revision 2', { exact: true }).waitFor()
  assert.equal(await page.getByLabel('Count', { exact: true }).inputValue(), '9')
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
  await deployment.getByText('Use 127.0.0.1 on Test host. Forward the port to your device for remote access.').waitFor()
  await deployment.getByText('For 0.0.0.0 bindings, use a reachable address for Test host.').waitFor()
  await deployment.getByRole('button', { name: 'Copy port bindings' }).waitFor()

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

browserTest('errors from a proxy without problem details still explain the failure', async ({ page, open }) => {
  // HTTP/2 responses carry no status text, and route.fulfill always sends one.
  await page.addInitScript((initial) => {
    const fetch = window.fetch
    window.failingRequests = new Set(initial)
    window.fetch = (input, init) => {
      const method = (init?.method ?? 'GET').toUpperCase()
      if (window.failingRequests.has(`${method} ${new URL(input, location.href).pathname}`)) {
        return Promise.resolve(new Response('<html><body>Bad gateway</body></html>', {
          status: 502, statusText: '', headers: { 'Content-Type': 'text/html' },
        }))
      }
      return fetch(input, init)
    }
  }, ['GET /api/v1/session'])
  const failing = (requests) => page.evaluate((list) => { window.failingRequests = new Set(list) }, requests)
  const message = 'The request failed with HTTP 502.'

  await open('apps')
  await page.getByRole('alert').filter({ hasText: message }).waitFor()
  await failing(['GET /api/v1/instances'])
  await page.getByRole('button', { name: 'Retry' }).click()
  await page.getByRole('heading', { name: 'Applications' }).waitFor()
  await page.getByRole('alert').filter({ hasText: message }).waitFor()

  await failing([`POST /api/v1/instances/${instance.id}/actions`])
  await page.evaluate((id) => { location.hash = `#/instances/${id}` }, instance.id)
  await page.getByRole('button', { name: 'Restart', exact: true }).click()
  await page.getByRole('alert').filter({ hasText: message }).waitFor()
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

function syncProblem(marketplace) {
  return { status: 422, json: { code: 'MARKETPLACE_SYNC_FAILED', detail: marketplace.syncError, marketplace } }
}

browserTest('Marketplaces add, sync and remove packages and install the selected source', async ({ page, open, handlers }) => {
  const primary = {
    id: 'mkt_primary', name: 'Duckyard Apps', repositoryUrl: 'file:///fixtures/primary', commit: 'a'.repeat(40),
    syncedAt: '2026-11-25T10:00:00Z', syncRevision: 0,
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
    const failed = { ...secondary, syncRevision: 1, syncError }
    sources = [primary, failed]
    return route.fulfill(syncProblem(failed))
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
  await page.getByRole('link', { name: /Browse packages from Duckyard Apps .*secondary/ }).press('Enter')
  const pick = page.getByRole('button', { name: /Install Bark 2\.3\.9 from Duckyard Apps .*secondary/ })
  const otherSource = page.getByRole('button', { name: /Install Bark 2\.3\.9 from Duckyard Apps .*primary/ })
  const builtin = page.getByRole('button', { name: `Install ${app.metadata.name} 1.0.0 from Built-in` })
  await pick.waitFor()
  assert.equal(await isFocused(page.getByRole('main')), true)
  assert.equal(await otherSource.count(), 0)
  assert.equal(await builtin.count(), 0)
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
  const scopedURL = page.url()
  const updatedSecondary = { ...secondary, commit: 'b'.repeat(40) }
  sources = [primary, updatedSecondary]
  await page.reload()
  await pick.waitFor()
  assert.equal(await otherSource.count(), 0)
  const search = page.getByRole('searchbox', { name: 'Find a package' })
  await search.fill('primary')
  await page.getByRole('heading', { name: 'No matching packages' }).waitFor()
  await page.getByRole('button', { name: 'Clear search' }).click()
  await pick.waitFor()
  await page.getByRole('link', { name: 'All packages' }).click()
  await otherSource.waitFor()
  await builtin.waitFor()
  await pick.waitFor()
  await page.goBack()
  await page.getByRole('link', { name: 'All packages' }).waitFor()
  await pick.waitFor()
  assert.equal(await otherSource.count(), 0)
  await pick.press('Enter')
  const install = page.getByRole('dialog', { name: 'Install Bark' })
  await install.getByText(/2\.3\.9 .*secondary/).waitFor()
  await install.getByText(new RegExp(updatedSecondary.commit.slice(0, 12))).waitFor()
  await install.getByLabel('Target host').selectOption(host.id)
  await install.getByRole('button', { name: 'Install application' }).click()
  assert.deepEqual(await posted.promise, { sourceId: secondary.id, appId: 'bark', version: '2.3.9', instanceId: 'bark', hostId: host.id, config: {}, expectedSourceCommit: updatedSecondary.commit })
  await page.waitForURL(`**/#/instances/${instance.id}`)

  await open('catalog/marketplaces')
  await page.getByRole('button', { name: /Remove Duckyard Apps .*secondary/ }).click()
  const remove = page.getByRole('dialog', { name: 'Remove Duckyard Apps?' })
  await remove.getByRole('button', { name: 'Remove Marketplace' }).press('Enter')
  await page.getByText(secondary.repositoryUrl, { exact: true }).waitFor({ state: 'detached' })
  await page.goto(scopedURL)
  await page.getByRole('heading', { name: 'No packages from this Marketplace' }).waitFor()
  assert.equal(await otherSource.count(), 0)
  await page.getByRole('link', { name: 'All packages' }).click()
  await otherSource.waitFor()
  await builtin.waitFor()
  assert.equal(await pick.count(), 0)
})

browserTest('installation follows managed startup requirements and capability heartbeats', async ({ page, open, handlers }) => {
  await page.clock.install()
  let target = { ...host, dataInheritanceSupported: false, connectionStatus: 'offline' }
  const managed = { ...app, requiresManagedStartup: true, metadata: { ...app.metadata, name: 'Records', id: 'records' } }
  const requests = []
  handlers.set('GET /apps', (route) => route.fulfill({ json: [app, managed] }))
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [target] }))
  handlers.set('POST /instances', (route) => {
    requests.push(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })
  await open('catalog')
  const dialog = page.getByRole('dialog')
  const submit = dialog.getByRole('button', { name: 'Install application' })
  const wait = dialog.getByText('Installation will wait until the agent and Docker are available.')
  await page.getByRole('button', { name: /^Install W/ }).click()
  await dialog.getByLabel('Target host').selectOption(host.id)
  await wait.waitFor()
  assert.equal(await submit.isEnabled(), true)
  await dialog.getByRole('button', { name: 'Cancel' }).click()
  await page.getByRole('button', { name: /^Install Records/ }).click()
  await dialog.getByLabel('Title', { exact: true }).fill('draft')
  await dialog.getByLabel('Target host').selectOption(host.id)
  const requirement = dialog.getByText(/requires managed startup/i)
  await requirement.waitFor()
  assert.equal(await submit.isDisabled(), true)
  assert.equal(await wait.count(), 0)
  await dialog.getByLabel('Instance ID').press('Enter')
  assert.equal(requests.length, 0)
  target = { ...target, managedStartupSupported: true }
  await page.clock.runFor(3600)
  await wait.waitFor()
  assert.equal(await requirement.count(), 0)
  await submit.click()
  await dialog.waitFor({ state: 'hidden' })
  assert.deepEqual(requests.map(({ appId, hostId, config }) => ({ appId, hostId, config })), [
    { appId: 'records', hostId: host.id, config: { TITLE: 'draft' } },
  ])
})

browserTest('a capability change does not prevent an exact replay of an unconfirmed install', async ({ page, open, handlers }) => {
  await page.clock.install()
  let supported = true
  const posts = []
  handlers.set('GET /apps', (route) => route.fulfill({ json: [{ ...app, requiresManagedStartup: true }] }))
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [{ ...host, managedStartupSupported: supported }] }))
  handlers.set('POST /instances', (route) => {
    posts.push({ body: route.request().postDataJSON(), key: route.request().headers()['idempotency-key'] })
    if (posts.length === 1) return route.abort('connectionreset')
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })
  await open('catalog')
  await page.getByRole('button', { name: /^Install W/ }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByLabel('Target host').selectOption(host.id)
  const title = dialog.getByLabel('Title', { exact: true })
  await title.fill('records')
  const submit = dialog.getByRole('button', { name: 'Install application' })
  await submit.click()
  await dialog.getByRole('alert').waitFor()
  supported = false
  const refresh = page.waitForResponse((response) => response.url().endsWith('/hosts'))
  await page.clock.runFor(3600)
  await refresh
  await title.fill('changed')
  await dialog.getByText(/requires managed startup/i).waitFor()
  assert.equal(await submit.isDisabled(), true)
  await title.fill('records')
  await submit.click()
  await dialog.waitFor({ state: 'hidden' })
  assert.equal(posts.length, 2)
  assert.deepEqual(posts[1], posts[0])
})

browserTest('a lost retained install reply can be recovered after the source disappears', async ({ page, open, handlers }) => {
  await page.clock.install()
  let current = host
  const source = { instanceId: 'original', packageVersion: '1.0.0', deploymentId: 'dep_1', updatedAt: instance.updatedAt }
  const posts = []
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [current] }))
  handlers.set(`GET /hosts/${host.id}/retained-data`, (route) => route.fulfill({ json: posts.length ? [] : [source] }))
  handlers.set('POST /instances', (route) => {
    posts.push([route.request().headers()['idempotency-key'], route.request().postDataJSON()])
    if (posts.length === 1) return route.abort('connectionreset')
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })
  await open(`catalog?reuseFrom=original&host=${host.id}&package=${app.metadata.id}`)
  await page.getByRole('button', { name: /^Install W/ }).click()
  const dialog = page.getByRole('dialog')
  const submit = dialog.getByRole('button', { name: 'Install and reuse data' })
  await submit.click()
  await dialog.getByRole('alert').waitFor()
  current = { ...host, dataInheritanceSupported: false, managementStatus: 'maintenance' }
  await page.clock.runFor(3600)
  await dialog.getByText(/original host is in maintenance/).waitFor()
  assert.equal(await submit.isEnabled(), true)
  current = host
  const lookup = page.waitForResponse(r => r.url().includes('/retained-data'))
  await page.clock.runFor(3600)
  await lookup
  const id = dialog.getByLabel('Instance ID')
  await id.fill('other')
  assert.equal(await submit.isEnabled(), false)
  await id.fill('original-reused')
  await submit.click()
  await dialog.waitFor({ state: 'hidden' })
  assert.equal(posts.length, 2)
  assert.deepEqual(posts[1], posts[0])
  assert.equal(posts[1][1].inheritDataFrom, 'original')
})

browserTest('a rejected install keeps its key but cannot bypass a missing capability', async ({ page, open, handlers }) => {
  await page.clock.install()
  let supported = true
  const keys = []
  handlers.set('GET /apps', (route) => route.fulfill({ json: [{ ...app, requiresManagedStartup: true }] }))
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [{ ...host, managedStartupSupported: supported }] }))
  handlers.set('POST /instances', (route) => {
    keys.push(route.request().headers()['idempotency-key'])
    if (keys.length === 1) return route.fulfill({ status: 409, json: { code: 'AGENT_UPGRADE_REQUIRED', detail: 'Agent unavailable.' } })
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })
  await open('catalog')
  await page.getByRole('button', { name: /^Install W/ }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByLabel('Target host').selectOption(host.id)
  const submit = dialog.getByRole('button', { name: 'Install application' })
  await submit.click()
  await dialog.getByText('Agent unavailable.').waitFor()
  supported = false
  await page.clock.runFor(3600)
  const hint = dialog.getByText(/requires managed startup/i)
  await hint.waitFor()
  assert.equal(await submit.isDisabled(), true)
  supported = true
  await page.clock.runFor(3600)
  await hint.waitFor({ state: 'hidden' })
  await submit.click()
  await dialog.waitFor({ state: 'hidden' })
  assert.equal(keys.length, 2)
  assert.ok(keys[0] && keys[0] === keys[1], 'an unchanged retry must reuse the original key')
})

browserTest('instance shows the installed package source without looking up the current Catalog', async ({ page, open, handlers }) => {
  const source = {
    id: 'mkt_old', name: 'Original Marketplace', repositoryUrl: 'file:///fixtures/old-repository',
    ref: 'refs/heads/main', commit: 'a'.repeat(64),
  }
  const catalogReads = []
  handlers.set('GET /apps', (route) => {
    catalogReads.push(route.request().url())
    return route.fulfill({ json: [] })
  })
  handlers.set(`GET /instances/${instance.id}`, (route) => route.fulfill({ json: { ...instance, source } }))
  await open(`instances/${instance.id}`)
  const deployment = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Deployment', exact: true }) })
  await deployment.getByText(source.name, { exact: true }).waitFor()
  await deployment.getByText(source.commit, { exact: true }).waitFor()
  assert.match(await deployment.innerText(), /file:\/\/\/fixtures\/old-repository/)
  assert.match(await deployment.innerText(), /refs\/heads\/main/)
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
  assert.deepEqual(catalogReads, [])
})

browserTest('an empty Marketplace ID does not show all Catalog packages', async ({ page, open }) => {
  const builtin = page.getByRole('button', { name: /^Install .* from Built-in$/ })
  await open('catalog?sourceId=')
  await page.getByRole('heading', { name: 'No packages from this Marketplace' }).waitFor()
  assert.equal(await builtin.count(), 0)
  await page.getByRole('link', { name: 'All packages' }).click()
  await builtin.waitFor()
})


browserTest('installation requires review when the same Git package version moves to a new snapshot', async ({ page, open, handlers }) => {
  const source = { id: 'mkt_snapshot', name: 'Marketplace', commit: 'a'.repeat(40) }
  const updatedSource = { ...source, commit: 'b'.repeat(40) }
  const configField = (key, type, label, extra) => ({ key, type, label, ...extra })
  const titleField = configField('TITLE', 'string', 'Title')
  const secretField = configField('TOKEN', 'secret', 'Access token')
  const initialFields = [titleField, secretField, configField('MODE', 'enum', 'Mode', { options: ['initial'] }), configField('OLD', 'string', 'Old field')]
  const newFields = [titleField, secretField, configField('MODE', 'enum', 'Mode', { options: ['updated'], required: true })]
  const initial = { ...app, source, metadata: { ...app.metadata, name: 'Git package' }, spec: { ...app.spec, config: initialFields } }
  const updated = { ...initial, source: updatedSource, spec: { ...app.spec, config: newFields } }
  const differentSource = { ...initial, source: { id: 'mkt_other', name: 'Other Marketplace', commit: 'c'.repeat(40) } }
  let current = [initial]
  handlers.set('GET /apps', (route) => route.fulfill({ json: current }))

  const posts = []
  handlers.set('POST /instances', (route) => {
    posts.push({ body: route.request().postDataJSON(), key: route.request().headers()['idempotency-key'] })
    return posts.length === 1
      ? route.fulfill({ status: 409, json: { code: 'CATALOG_SNAPSHOT_CHANGED' } })
      : route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })

  await open('catalog')
  await page.getByRole('button', { name: /^Install Git package/ }).click()
  const install = page.getByRole('dialog', { name: 'Install Git package' })
  await install.getByText(new RegExp(source.commit.slice(0, 12))).waitFor()
  await install.getByLabel('Target host').selectOption(host.id)
  await install.getByLabel('Instance ID').fill('git-review')
  await install.getByRole('textbox', { name: 'Title', exact: true }).fill('preserve this')
  await install.getByLabel('Access token').fill('fixture-only-secret')
  await install.getByLabel('Mode').selectOption({ label: 'initial' })
  await install.getByRole('textbox', { name: 'Old field', exact: true }).fill('removed value')
  current = [differentSource, updated]
  const submit = install.getByRole('button', { name: 'Install application' })
  await submit.click()

  const review = install.getByRole('button', { name: 'Review updated package' })
  await review.waitFor()
  assert.equal(await submit.isDisabled(), true)
  assert.equal(posts.length, 1)
  assert.equal(posts[0].body.expectedSourceCommit, source.commit)
  await review.press('Enter')
  await install.getByText(new RegExp(updatedSource.commit.slice(0, 12))).waitFor()
  await install.getByRole('status').filter({ hasText: 'Re-enter any secrets you still want to use.' }).waitFor()
  assert.equal(await install.getByLabel('Target host').inputValue(), host.id)
  assert.equal(await install.getByLabel('Instance ID').inputValue(), 'git-review')
  assert.equal(await install.getByRole('textbox', { name: 'Title', exact: true }).inputValue(), 'preserve this')
  assert.equal(await install.getByLabel('Access token').inputValue(), '')
  assert.equal(await install.getByLabel('Mode').inputValue(), '')
  assert.equal(await install.getByRole('textbox', { name: 'Old field', exact: true }).count(), 0)
  await install.getByLabel('Mode').selectOption({ label: 'updated' })
  await submit.click()
  await page.waitForURL(`**/#/instances/${instance.id}`)
  assert.deepEqual(posts[1].body, {
    sourceId: source.id, appId: app.metadata.id, version: app.metadata.version, expectedSourceCommit: updatedSource.commit,
    hostId: host.id, instanceId: 'git-review', config: { TITLE: 'preserve this', MODE: 'updated' },
  })
  assert.notEqual(posts[0].key, posts[1].key)
})

browserTest('installation retries after a lost or unavailable reply reuse the idempotency key until an input changes', async ({ page, open, handlers }) => {
  const unavailable = 'The Server is temporarily unavailable.'
  const replies = [
    (route) => route.fulfill({ status: 503, json: { detail: unavailable } }),
    (route) => route.abort('connectionreset'),
    (route) => route.fulfill({ status: 503, json: { detail: unavailable } }),
    (route) => route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } }),
  ]
  const posts = []
  handlers.set('POST /instances', (route) => {
    posts.push({ body: route.request().postDataJSON(), key: route.request().headers()['idempotency-key'] })
    return replies[posts.length - 1](route)
  })

  await open('catalog')
  await page.getByRole('button', { name: /^Install / }).click()
  const install = page.getByRole('dialog')
  const titleField = install.getByRole('textbox', { name: 'Title', exact: true })
  const submit = install.getByRole('button', { name: 'Install application' })
  const unavailableAlert = install.getByRole('alert').filter({ hasText: unavailable })
  await install.getByLabel('Target host').selectOption(host.id)
  await titleField.fill('first draft')
  await submit.click()
  await unavailableAlert.waitFor()
  await titleField.fill('second draft')
  await submit.click()
  await install.getByRole('alert').filter({ hasNotText: unavailable }).waitFor()
  await submit.click()
  await unavailableAlert.waitFor()
  await submit.click()
  await page.waitForURL(`**/#/instances/${instance.id}`)

  const [first, changed, ...retries] = posts
  assert.deepEqual(retries, [changed, changed])
  assert.deepEqual(changed.body, { ...first.body, config: { TITLE: 'second draft' } })
  assert.notEqual(changed.key, first.key)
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

browserTest('reusing the package ID as a source suggests a new ID and never submits a reserved ID', async ({ page, open, handlers }) => {
  const source = { instanceId: app.metadata.id, deploymentId: 'dep_old', packageVersion: '1.0.0', updatedAt: instance.updatedAt }
  const posts = []
  const other = { ...host, id: 'host_other', name: 'Other host' }
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [host, other] }))
  handlers.set(`GET /hosts/${other.id}/retained-data`, (route) => route.fulfill({ json: [] }))
  handlers.set(`GET /hosts/${other.id}/instances`, (route) => route.fulfill({ json: [] }))
  handlers.set(`GET /hosts/${host.id}/retained-data`, (route) => route.fulfill({ json: [source] }))
  handlers.set('POST /instances', (route) => {
    posts.push(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })
  await open('catalog')
  await page.getByRole('button', { name: /^Install / }).click()
  const install = page.getByRole('dialog')
  const id = install.getByLabel('Instance ID')
  const reuse = install.getByLabel('Reuse data')
  await install.getByLabel('Target host').selectOption(host.id)
  await reuse.selectOption(source.instanceId)
  assert.equal(await id.inputValue(), `${source.instanceId}-reused`)
  await id.fill(source.instanceId)
  await id.press('Enter')
  await install.getByText(/Choose a new instance ID/).waitFor()
  assert.equal(await id.getAttribute('aria-invalid'), 'true')
  assert.equal(posts.length, 0)
  await install.getByLabel('Target host').selectOption(other.id)
  await install.getByRole('button', { name: 'Install application' }).click()
  await id.waitFor()
  assert.equal(await isFocused(id), true)
  assert.equal(posts.length, 0)
  await id.fill('other-name')
  await install.getByLabel('Target host').selectOption(host.id)
  await reuse.selectOption(source.instanceId)
  assert.equal(await id.inputValue(), 'other-name')
  await install.getByRole('button', { name: 'Install and reuse data' }).click()
  await install.waitFor({ state: 'hidden' })
  assert.deepEqual(posts.map(({ instanceId, inheritDataFrom }) => [instanceId, inheritDataFrom]), [['other-name', source.instanceId]])
})

browserTest('successive long reinstall suggestions do not cycle through retired IDs', async ({ page, open, handlers }) => {
  let id = 'a'.repeat(56) + '-reused'
  const used = new Set([id])
  handlers.set(`GET /hosts/${host.id}/retained-data`, (route) => route.fulfill({ json: [{ instanceId: id, packageVersion: '1.0.0' }] }))
  for (let n = 0; n < 4; n++) {
    await open(`catalog?reuseFrom=${id}&host=${host.id}&package=${app.metadata.id}`)
    await page.getByRole('button', { name: /^Install W/ }).click()
    await page.getByLabel('Reuse data').waitFor()
    id = await page.getByLabel('Instance ID').inputValue()
    assert.ok(!used.has(id), 'suggested a permanently reserved ancestor ID')
    assert.ok(id.length <= 63 && /^[a-z0-9]+(-[a-z0-9]+)*$/.test(id))
    used.add(id)
    await page.getByRole('button', { name: 'Cancel' }).click()
  }
})

browserTest('reinstalling a truncated reused ID suggests another valid ID', async ({ page, open, handlers }) => {
  const source = { instanceId: 'a'.repeat(56) + '-reused', deploymentId: 'dep_old', packageVersion: '1.0.0', updatedAt: instance.updatedAt }
  handlers.set(`GET /hosts/${host.id}/retained-data`, (route) => route.fulfill({ json: [source] }))
  await open(`catalog?reuseFrom=${source.instanceId}&host=${host.id}&package=${app.metadata.id}`)
  await page.getByRole('button', { name: /^Install / }).click()
  const install = page.getByRole('dialog')
  await install.getByLabel('Reuse data').waitFor()
  const id = await install.getByLabel('Instance ID').inputValue()
  assert.notEqual(id, source.instanceId)
  assert.match(id, /^[a-z0-9]+(-[a-z0-9]+)*$/)
  assert.ok(id.length <= 63)
  assert.equal(await install.getByRole('button', { name: 'Install and reuse data' }).isEnabled(), true)
})

browserTest('installation refreshes claimed retained data and waits for an explicit new choice', async ({ page, open, handlers }) => {
  const first = { instanceId: 'retired-first', deploymentId: 'dep_first', packageVersion: '1.0.0', updatedAt: instance.updatedAt }
  const second = { ...first, instanceId: 'retired-second', deploymentId: 'dep_second' }
  const refresh = deferred()
  const posts = []
  handlers.set(`GET /hosts/${host.id}/retained-data`, async (route) => {
    if (posts.length === 1) await refresh.promise
    return route.fulfill({ json: posts.length === 0 ? [first] : posts.length === 1 ? [second] : [] })
  })
  handlers.set('POST /instances', (route) => {
    posts.push({ body: route.request().postDataJSON(), key: route.request().headers()['idempotency-key'] })
    if (posts.length <= 2) {
      return route.fulfill({ status: 409, json: {
        code: 'INHERIT_SOURCE_CLAIMED', detail: `Instance successor-${posts.length} already claimed this source's data.`,
      } })
    }
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })

  await open('catalog')
  await page.getByRole('button', { name: /^Install / }).click()
  const install = page.getByRole('dialog')
  const reuse = install.getByLabel('Reuse data')
  const submit = install.getByRole('button', { name: 'Install and reuse data' })
  await install.getByLabel('Target host').selectOption(host.id)
  await install.getByLabel('Instance ID').fill('keep-this-name')
  await install.getByLabel('Title', { exact: true }).fill('draft to keep')
  await reuse.selectOption(first.instanceId)
  await submit.click()
  try {
    await install.getByRole('alert').filter({ hasText: 'Instance successor-1 already claimed' }).waitFor()
    await install.getByRole('status').filter({ hasText: 'Checking for retained data…' }).waitFor()
    assert.equal(await submit.isDisabled(), true)
  } finally {
    refresh.resolve()
  }
  await reuse.waitFor()
  assert.equal(await reuse.inputValue(), first.instanceId)
  assert.equal(await reuse.locator('option:checked').isDisabled(), true)
  assert.equal(await reuse.getAttribute('aria-invalid'), 'true')
  assert.equal(await submit.isDisabled(), true)
  await reuse.selectOption(second.instanceId)
  assert.equal(await install.getByLabel('Title', { exact: true }).inputValue(), 'draft to keep')
  await submit.click()
  await install.getByRole('alert').filter({ hasText: 'Instance successor-2 already claimed' }).waitFor()
  await install.getByRole('button', { name: 'Start with empty data' }).click()
  await install.getByRole('button', { name: 'Install application', exact: true }).click()
  await install.waitFor({ state: 'hidden' })

  assert.equal(new Set(posts.map((post) => post.key)).size, 3)
  assert.deepEqual(posts.map((post) => post.body.inheritDataFrom), [first.instanceId, second.instanceId, undefined])
  for (const { body } of posts) {
    assert.equal(body.instanceId, 'keep-this-name')
    assert.equal(body.hostId, host.id)
    assert.deepEqual(body.config, { TITLE: 'draft to keep' })
  }
})

browserTest('a claimed reinstall refreshes candidates without changing its original data source', async ({ page, open, handlers }) => {
  const retired = { instanceId: 'retired-fixture', deploymentId: 'dep_retired', packageVersion: '0.9.0', updatedAt: instance.updatedAt }
  const other = { ...retired, instanceId: 'retired-other', deploymentId: 'dep_other' }
  let posts = 0
  let lookedUp = 0
  handlers.set(`GET /hosts/${host.id}/retained-data`, (route) => {
    lookedUp++
    if (lookedUp === 2) return route.fulfill({ status: 503, json: { detail: 'Temporary read failure.' } })
    return route.fulfill({ json: posts === 0 ? [retired, other] : [other] })
  })
  handlers.set('POST /instances', (route) => {
    posts++
    assert.equal(route.request().postDataJSON().inheritDataFrom, retired.instanceId)
    return route.fulfill({ status: 409, json: {
      code: 'INHERIT_SOURCE_CLAIMED', detail: "Instance successor already claimed this source's data.",
    } })
  })

  await open(`catalog?reuseFrom=${retired.instanceId}&host=${host.id}&package=${app.metadata.id}`)
  await page.getByRole('button', { name: /^Install / }).click()
  const install = page.getByRole('dialog')
  const titleField = install.getByLabel('Title', { exact: true })
  const submit = install.getByRole('button', { name: 'Install and reuse data' })
  await titleField.fill('reinstall draft')
  await submit.click()
  const claim = install.getByRole('alert').filter({ hasText: 'Instance successor already claimed' })
  await claim.waitFor()
  const refreshed = page.waitForResponse((response) =>
    new URL(response.url()).pathname === `/api/v1/hosts/${host.id}/retained-data` && response.ok())
  await install.getByRole('alert').filter({ hasText: 'Temporary read failure.' }).getByRole('button', { name: 'Retry' }).click()
  await refreshed
  await install.getByRole('status').filter({ hasText: 'Checking for retained data…' }).waitFor({ state: 'hidden' })
  assert.equal(await claim.count(), 1)
  assert.equal(await titleField.inputValue(), 'reinstall draft')
  assert.equal(await install.getByLabel('Reuse data').count(), 0)
  assert.equal(await install.getByRole('button', { name: 'Start with empty data' }).count(), 0)
  assert.equal(await submit.isDisabled(), true)
  assert.equal(posts, 1)
  assert.equal(lookedUp, 3)
})

browserTest('reinstallation validates the specified retained data and package before queueing', async ({ page, open, handlers }) => {
  const retired = { instanceId: 'retired-fixture', deploymentId: 'dep_retired', packageVersion: '0.9.0', updatedAt: instance.updatedAt }
  const otherRetired = { ...retired, instanceId: 'retired-other' }
  const unrelated = {
    ...app, source: { id: 'mkt_other', name: 'Other Marketplace', commit: 'c'.repeat(40) },
    metadata: { id: 'unrelated', name: 'Unrelated package', version: '1.0.0' },
  }
  handlers.set('GET /apps', (route) => route.fulfill({ json: [app, unrelated] }))
  let retained = [otherRetired]
  handlers.set(`GET /hosts/${host.id}/retained-data`, (route) => {
    assert.equal(new URL(route.request().url()).searchParams.get('packageId'), app.metadata.id)
    return route.fulfill({ json: retained })
  })
  const posted = deferred()
  handlers.set('POST /instances', (route) => {
    posted.resolve(route.request().postDataJSON())
    return route.fulfill({ status: 202, json: { instanceId: instance.id, operationId: operation.id } })
  })

  await open(`catalog?reuseFrom=${retired.instanceId}&host=${host.id}&package=${app.metadata.id}&sourceId=${unrelated.source.id}`)
  await page.getByRole('heading', { name: 'Reinstall with retained data' }).waitFor()
  const pick = page.getByRole('button', { name: /^Install / })
  await pick.click()
  const install = page.getByRole('dialog')
  assert.equal(await install.getByLabel('Target host').inputValue(), host.id)
  assert.equal(await install.getByLabel('Target host').isDisabled(), true)
  const submit = install.getByRole('button', { name: 'Install and reuse data' })
  await install.getByRole('alert').filter({ hasText: 'The selected retained data is no longer available on this host.' }).waitFor()
  assert.equal(await submit.isDisabled(), true)
  assert.equal(await install.getByLabel('Reuse data').count(), 0)

  await install.getByRole('button', { name: 'Close dialog' }).click()
  retained = [otherRetired, retired]
  await pick.click()
  const reuse = install.getByLabel('Reuse data')
  await reuse.waitFor()
  assert.equal(await reuse.inputValue(), retired.instanceId)
  assert.equal(await reuse.isDisabled(), true)
  assert.equal(await reuse.locator('option').count(), 1)
  await submit.click()
  assert.deepEqual(await posted.promise, {
    sourceId: app.source.id, appId: app.metadata.id, version: app.metadata.version, instanceId: `${retired.instanceId}-reused`,
    hostId: host.id, inheritDataFrom: retired.instanceId, config: {},
  })
})

browserTest('reinstallation explains when the original Host cannot reuse retained data', async ({ page, open, handlers }) => {
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [{ ...host, dataInheritanceSupported: undefined }] }))
  let lookedUpRetainedData = false
  handlers.set(`GET /hosts/${host.id}/retained-data`, (route) => {
    lookedUpRetainedData = true
    return route.fulfill({ json: [] })
  })
  await open(`catalog?reuseFrom=retired-fixture&host=${host.id}&package=${app.metadata.id}`)
  await page.getByRole('button', { name: /^Install / }).click()
  const install = page.getByRole('dialog')
  await install.getByText(/This host cannot reuse data/).waitFor()
  assert.equal(await install.getByRole('button', { name: 'Install and reuse data' }).isDisabled(), true)
  assert.equal(lookedUpRetainedData, false)
})

browserTest('installing on a host that cannot move data mentions reuse only when retained data exists', async ({ page, open, handlers }) => {
  handlers.set('GET /hosts', (route) => route.fulfill({ json: [{ ...host, dataInheritanceSupported: undefined }] }))
  let sources = []
  let held = deferred()
  const requested = deferred()
  handlers.set(`GET /hosts/${host.id}/retained-data`, async (route) => {
    requested.resolve()
    await held.promise
    return route.fulfill({ json: sources })
  })
  const lookup = () => page.waitForResponse((response) => new URL(response.url()).pathname.endsWith('/retained-data'))
  const settled = () => page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  await open('catalog')
  await page.getByRole('button', { name: /^Install W/ }).click()
  const install = page.getByRole('dialog')
  const target = install.getByLabel('Target host')
  const hint = install.getByText(/This host cannot reuse data/)

  let looked = lookup()
  await target.selectOption(host.id)
  // The lookup only decides whether to explain the missing choice, so it does not hold up Install.
  await requested.promise
  await settled()
  assert.equal(await install.getByRole('button', { name: 'Install application' }).isEnabled(), true)
  assert.equal(await install.getByText('Checking for retained data…').count(), 0)
  held.resolve()
  await looked
  await settled()
  assert.equal(await hint.count(), 0)
  assert.equal(await install.getByRole('button', { name: 'Install application' }).isEnabled(), true)

  sources = [{ instanceId: 'retired-fixture', deploymentId: 'dep_old', packageVersion: '1.0.0', updatedAt: instance.updatedAt }]
  held = deferred()
  held.resolve()
  looked = lookup()
  await target.selectOption('')
  await target.selectOption(host.id)
  await looked
  await hint.waitFor()
  assert.equal(await install.getByLabel('Reuse data').count(), 0)
  assert.equal(await install.getByRole('button', { name: 'Install application' }).isEnabled(), true)
})

for (const newerList of [true, false]) browserTest(`Marketplace failures on one snapshot keep the latest diagnosis from the ${newerList ? 'list' : 'reply'}`, async ({ page, open, handlers }) => {
  const source = {
    id: 'm', name: 'Records', repositoryUrl: 'file:///fixtures/records',
    commit: 'a'.repeat(40), syncedAt: '2026-11-25T10:00:00Z', syncRevision: 0,
  }
  const other = { ...source, id: 'other', name: 'Other', repositoryUrl: 'file:///fixtures/other' }
  const earlier = { ...source, syncRevision: 1, syncError: 'Invalid package.' }
  const latest = { ...source, syncRevision: 2, syncError: 'Missing ref.' }
  const release = deferred()
  let reads = 0
  handlers.set('GET /marketplaces', (route) => {
    if (++reads === 1) return route.fulfill({ json: [source, other] })
    if (reads === 2) return route.fulfill({ json: [newerList ? latest : earlier, { ...other, name: 'Refreshed', syncRevision: 2 }] })
    return route.fulfill({ status: 503, json: { detail: 'Refresh unavailable.' } })
  })
  handlers.set('POST /marketplaces/m/sync', async (route) => {
    await release.promise
    return route.fulfill(syncProblem(newerList ? earlier : latest))
  })
  handlers.set('POST /marketplaces/other/sync', (route) => route.fulfill({ json: { ...other, syncRevision: 1 } }))

  await open('catalog/marketplaces')
  await page.getByRole('button', { name: /^Sync Records / }).click()
  try {
    await page.getByRole('button', { name: /^Syncing Records / }).waitFor()
    await page.getByRole('button', { name: /^Sync Other / }).click()
    await page.getByRole('heading', { name: 'Refreshed' }).waitFor()
  } finally {
    release.resolve()
  }
  await page.getByText('Refresh unavailable.').waitFor()
  const row = page.getByRole('listitem').filter({ hasText: source.repositoryUrl })
  assert.equal(await row.getByRole('alert').innerText(), latest.syncError)
  assert.equal(await row.getByText(source.commit.slice(0, 12), { exact: true }).count(), 1)
})

browserTest('a failed Marketplace sync reports the retained snapshot even when the page missed a successful sync', async ({ page, open, handlers }) => {
  const source = {
    id: 'm', name: 'Records', repositoryUrl: 'file:///fixtures/records',
    commit: 'a'.repeat(40), syncedAt: '2026-11-25T10:00:00Z', syncRevision: 0,
  }
  const retained = {
    ...source, commit: 'b'.repeat(40), syncedAt: '2026-11-25T11:00:00Z', syncRevision: 2, syncError: 'Missing ref.',
  }
  let reads = 0
  handlers.set('GET /marketplaces', (route) => ++reads === 1
    ? route.fulfill({ json: [source] })
    : route.fulfill({ status: 503, json: { detail: 'Refresh unavailable.' } }))
  handlers.set('POST /marketplaces/m/sync', (route) => route.fulfill(syncProblem(retained)))
  await open('catalog/marketplaces')
  await page.getByRole('button', { name: /^Sync Records / }).click()
  await page.getByText('Refresh unavailable.').waitFor()
  assert.equal(await page.getByRole('listitem').getByRole('alert').innerText(), retained.syncError)
  assert.equal(await page.getByText(retained.commit.slice(0, 12), { exact: true }).count(), 1)
  assert.equal(await page.getByText(source.commit.slice(0, 12), { exact: true }).count(), 0)
})

browserTest('Marketplaces keep confirmed changes when the following list refresh fails', async ({ page, open, handlers }) => {
  const source = {
    id: 'mkt_main', name: 'Main', repositoryUrl: 'file:///fixtures/main',
    commit: 'a'.repeat(40), syncedAt: '2026-11-25T10:00:00Z', syncRevision: 0,
  }
  const updated = { ...source, commit: 'b'.repeat(40), syncedAt: '2026-11-25T11:00:00Z', syncRevision: 1 }
  let reads = 0
  let denyRemoval = true
  handlers.set('GET /marketplaces', (route) => {
    reads++
    if (reads === 1 || reads > 5) return route.fulfill({ json: [] })
    return route.fulfill({ status: 503, json: { detail: `Read ${reads} failed.` } })
  })
  handlers.set('POST /marketplaces', (route) => route.fulfill({ status: 201, json: source }))
  handlers.set('POST /marketplaces/mkt_main/sync', (route) => route.fulfill({ json: updated }))
  handlers.set('DELETE /marketplaces/mkt_main', (route) => denyRemoval
    ? route.fulfill({ status: 503, json: { detail: 'Removal failed.' } })
    : route.fulfill({ status: 204 }))

  await open('catalog/marketplaces')
  const empty = page.getByRole('heading', { name: 'No marketplaces added' })
  await empty.waitFor()
  await page.getByRole('button', { name: 'Add Marketplace' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByLabel('Git repository URL').fill(source.repositoryUrl)
  await dialog.getByRole('button', { name: 'Add Marketplace' }).click()
  await page.getByText('Read 2 failed.').waitFor()
  assert.equal(await empty.count(), 0)
  const row = page.getByRole('listitem').filter({ hasText: source.repositoryUrl })
  await row.getByText(source.commit.slice(0, 12), { exact: true }).waitFor()

  const sync = row.getByRole('button', { name: /^Sync / })
  await sync.click()
  await page.getByText('Read 3 failed.').waitFor()
  const newCommit = row.getByText(updated.commit.slice(0, 12), { exact: true })
  await newCommit.waitFor()
  handlers.set('POST /marketplaces/mkt_main/sync', (route) =>
    route.fulfill(syncProblem({ ...updated, syncRevision: 2, syncError: 'Invalid package.' })))
  await sync.click()
  await page.getByText('Read 4 failed.').waitFor()
  await row.getByText('Invalid package.').waitFor()
  assert.equal(await newCommit.count(), 1)

  await row.getByRole('button', { name: /^Remove / }).click()
  const remove = dialog.getByRole('button', { name: 'Remove Marketplace' })
  await remove.click()
  await dialog.getByText('Removal failed.').waitFor()
  assert.equal(await newCommit.count(), 1)
  denyRemoval = false
  await remove.click()
  const readError = page.getByRole('alert').filter({ hasText: 'Read 5 failed.' })
  await readError.waitFor()
  assert.equal(await row.count(), 0)
  await readError.getByRole('button', { name: 'Retry' }).click()
  await readError.waitFor({ state: 'hidden' })
  await empty.waitFor()
})

for (const success of [true, false]) browserTest(`a late error on the previous snapshot cannot hide a ${success ? 'successful' : 'failed'} Marketplace retry`, async ({ page, open, handlers }) => {
  const original = {
    id: 'm', name: 'Example', repositoryUrl: 'file:///example',
    commit: 'a'.repeat(40), syncedAt: '2026-01-01T10:00:00Z', syncRevision: 0,
  }
  const previous = { ...original, syncRevision: 1, syncError: 'Old error.' }
  const updated = { ...original, commit: 'b'.repeat(40), syncedAt: '2026-01-01T11:00:00Z', syncRevision: 2 }
  const retry = deferred(), oldList = deferred(), requested = deferred()
  let reads = 0, writes = 0
  handlers.set('GET /marketplaces', async (route) => {
    if (++reads === 1) return route.fulfill({ json: [original] })
    if (reads > 2) return route.fulfill({ status: 503, json: { detail: 'Refresh unavailable.' } })
    requested.resolve()
    await oldList.promise
    return route.fulfill({ json: [previous, { ...original, id: 'm2', name: 'Second source', commit: 'd'.repeat(40) }] })
  })
  handlers.set('POST /marketplaces/m/sync', async (route) => {
    if (++writes === 1) return route.fulfill(syncProblem(previous))
    await retry.promise
    if (!success) return route.fulfill(syncProblem({ ...original, syncRevision: 2, syncError: 'New error.' }))
    return route.fulfill({ json: updated })
  })
  await open('catalog/marketplaces')
  const sync = page.getByRole('button', { name: /^Sync Example/ })
  await sync.click()
  await requested.promise
  try {
    await sync.click()
    await page.getByRole('button', { name: /^Syncing Example/ }).waitFor()
    oldList.resolve()
    await page.getByRole('heading', { name: 'Second source' }).waitFor()
  } finally {
    oldList.resolve()
    retry.resolve()
  }
  await page.getByText('Refresh unavailable.').waitFor()
  const expected = success ? updated : original
  assert.equal(await page.getByText(expected.commit.slice(0, 12), { exact: true }).count(), 1)
  if (!success) assert.equal(await page.getByText('New error.').count(), 1)
  assert.equal(await page.getByText('Old error.').count(), 0)
})

for (const newerList of [true, false]) browserTest(`a delayed Marketplace sync keeps the newest snapshot from the ${newerList ? 'list' : 'reply'}`, async ({ page, open, handlers }) => {
  const source = {
    id: 'mkt_old', name: 'Records', repositoryUrl: 'file:///fixtures/records',
    commit: 'a'.repeat(40), syncedAt: '2026-11-25T10:00:00Z', syncRevision: 0,
  }
  const other = { ...source, id: 'mkt_other', name: 'Other', repositoryUrl: 'file:///fixtures/other' }
  const updated = { ...source, commit: 'b'.repeat(40), syncedAt: '2026-11-25T11:00:00Z', syncRevision: 1 }
  const latest = {
    ...source, commit: 'c'.repeat(40), syncRevision: 2,
    syncedAt: newerList ? '2026-11-25T12:00:00Z' : '2026-11-25T11:00:00.000000001Z',
  }
  const listed = newerList ? latest : updated
  const release = deferred()
  let reads = 0
  handlers.set('GET /marketplaces', (route) => {
    reads++
    if (reads > 2) return route.fulfill({ status: 503, json: { detail: 'Refresh failed.' } })
    return route.fulfill({ json: reads === 1 ? [source, other] : [listed, { ...other, syncRevision: 1 }] })
  })
  handlers.set('POST /marketplaces/mkt_old/sync', async (route) => {
    await release.promise
    return route.fulfill({ json: newerList ? updated : latest })
  })
  handlers.set('POST /marketplaces/mkt_other/sync', (route) => route.fulfill({ json: { ...other, syncRevision: 1 } }))
  await open('catalog/marketplaces')
  await page.getByRole('button', { name: /^Sync Records / }).click()
  const current = page.getByText(latest.commit.slice(0, 12), { exact: true })
  try {
    await page.getByRole('button', { name: /^Syncing Records / }).waitFor()
    await page.getByRole('button', { name: /^Sync Other / }).click()
    await page.getByText(listed.commit.slice(0, 12), { exact: true }).waitFor()
  } finally {
    release.resolve()
  }
  await page.getByText('Refresh failed.').waitFor()
  assert.equal(await current.count(), 1)
  assert.equal(await page.getByText(updated.commit.slice(0, 12), { exact: true }).count(), 0)
})

browserTest('Marketplaces preserve keyboard focus and report the current sync result', async ({ page, open, handlers }) => {
  const oldError = 'Previous sync error'
  const source = {
    id: 'mkt_main', name: 'Duckyard Apps', repositoryUrl: 'file:///fixtures/shared', ref: 'refs/heads/main',
    commit: 'a'.repeat(40), syncedAt: '2026-11-25T10:00:00Z', syncError: oldError, syncRevision: 1,
  }
  const other = { ...source, id: 'mkt_tag', ref: 'refs/tags/main', syncError: undefined }
  const finishSync = deferred()
  const releaseRefresh = deferred()
  const updated = { ...source, syncedAt: '2026-11-25T10:01:00Z', commit: 'b'.repeat(40), syncError: undefined, syncRevision: 2 }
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

for (const repeated of [false, true]) browserTest(`Marketplaces show a ${repeated ? 'repeated' : 'persisted'} sync error after a concurrent attempt finishes`, async ({ page, open, handlers }) => {
  const main = {
    id: 'mkt_main', name: 'Main', repositoryUrl: 'file:///fixtures/main',
    commit: 'a'.repeat(40), syncedAt: '2026-11-25T10:00:00Z', syncRevision: 0,
  }
  let other = { ...main, id: 'mkt_other', name: 'Other', repositoryUrl: 'file:///fixtures/other' }
  const conflict = 'This Marketplace is already syncing.'
  const failedSync = 'The repository does not have the requested ref.'
  let storedMain = repeated ? { ...main, syncRevision: 1, syncError: failedSync } : main
  handlers.set('GET /marketplaces', (route) => route.fulfill({ json: [storedMain, other] }))
  handlers.set('POST /marketplaces/mkt_main/sync', (route) => route.fulfill({
    status: 409, json: { code: 'MARKETPLACE_SYNC_IN_PROGRESS', detail: conflict },
  }))
  handlers.set('POST /marketplaces/mkt_other/sync', (route) => {
    storedMain = { ...main, syncRevision: storedMain.syncRevision + 1, syncError: failedSync }
    other = { ...other, syncRevision: 1 }
    return route.fulfill({ json: other })
  })
  await open('catalog/marketplaces')
  const row = page.getByRole('listitem').filter({ hasText: main.repositoryUrl })
  await row.getByRole('button', { name: /^Sync / }).press('Enter')
  await row.getByRole('alert').filter({ hasText: conflict }).waitFor()
  await page.getByRole('button', { name: /^Sync Other / }).press('Enter')
  await row.getByRole('alert').filter({ hasText: failedSync }).waitFor()
})
