import { RotateCw } from 'lucide-react'
import { useEffect, useId, useRef, useState } from 'react'
import type { Terminal } from '@xterm/xterm'
import { api, APIError, key, useQuery } from './api'
import { Loading, Notice, Panel } from './components'

interface Target {
  id: string
  service: string
  name: string
}

interface Targets {
  generation: number
  status: string
  targets: Target[]
}

interface Selection {
  generation: number
  target: Target
}

type Shell = 'auto' | 'sh' | 'bash' | 'ash'
type Attempt = Selection & { shell: Shell }

type SessionState =
  | { phase: 'connecting' }
  | { phase: 'connected'; shellPath: string }
  | { phase: 'ended'; message: string }

const availability: Record<string, string> = {
  host_offline: 'The Host is offline.',
  agent_unsupported: 'The Host’s Agent does not support the terminal.',
  runtime_unavailable: 'Docker is unavailable on the Host.',
  operation_in_progress: 'Wait for the current instance operation to finish.',
  no_running_containers: 'The instance has no running containers.',
}

const replaced = 'The container was replaced. Refresh the list and select a running container.'
const exitMessages: Record<string, string> = {
  no_shell: 'No supported shell was found in this container.',
  container_replaced: replaced,
  container_stopped: 'The target container stopped.',
  docker_unavailable: 'Docker is unavailable on the Host.',
  setup_failed: 'The Agent could not initialize the terminal.',
  deployment_changed: 'The instance changed. The terminal session ended.',
  login_ended: 'Your login session ended.',
  agent_disconnected: 'The Agent disconnected.',
  attachment_timeout: 'The terminal connection timed out.',
  server_closed: 'The Server shut down.',
  invalid_protocol: 'The terminal connection ended due to a protocol error.',
}

const frameLimit = 64 * 1024

export function ContainerTerminal({ path }: { path: string }) {
  const terminalPath = `${path}/terminal`
  const query = useQuery<Targets>(terminalPath, 3000)
  const refresh = query.retry
  const [selection, setSelection] = useState<Selection>()
  const [shell, setShell] = useState<Shell>('auto')
  const [attempt, setAttempt] = useState<Attempt>()
  const [state, setState] = useState<SessionState>()
  const selectID = useId()
  const shellID = useId()
  const keyboardHintID = useId()
  const viewport = useRef<HTMLDivElement>(null)
  const actionButton = useRef<HTMLButtonElement>(null)
  const containerSelect = useRef<HTMLSelectElement>(null)
  const refreshButton = useRef<HTMLButtonElement>(null)
  const disconnect = useRef<() => void>(null)
  const active = state?.phase === 'connecting' || state?.phase === 'connected'
  const targets = query.data?.targets ?? []
  const selected = !!selection && selection.generation === query.data?.generation
    && targets.some((target) => target.id === selection.target.id)
  const displayedTarget = active ? attempt?.target : selected ? selection?.target : undefined
  const unavailable = query.data && availability[query.data.status]

  useEffect(() => {
    if (!attempt || !viewport.current) return
    const element = viewport.current
    const controller = new AbortController()
    let terminal: Terminal | undefined
    let socket: WebSocket | undefined
    let observer: ResizeObserver | undefined
    let fitTimer: number | undefined
    let ready = false

    function stop() {
      controller.abort()
      observer?.disconnect()
      window.clearTimeout(fitTimer)
      if (terminal) {
        terminal.options.disableStdin = true
        terminal.textarea?.removeAttribute('aria-describedby')
      }
      socket?.close(1000)
    }

    function finish(message: string) {
      if (controller.signal.aborted) return
      stop()
      setState({ phase: 'ended', message })
    }

    function clearTarget(message: string) {
      setSelection(undefined)
      refresh()
      finish(message)
    }

    disconnect.current = () => finish('Disconnected.')
    void open(attempt)
    async function open({ target, generation, shell }: Attempt) {
      try {
        const [{ Terminal }, { FitAddon }] = await Promise.all([
          import('@xterm/xterm'),
          import('@xterm/addon-fit'),
          import('@xterm/xterm/css/xterm.css'),
        ])
        if (controller.signal.aborted) return

        const fit = new FitAddon()
        const term = new Terminal({
          disableStdin: true,
          cursorBlink: true,
          fontFamily: '"IBM Plex Mono", monospace',
          fontSize: 13,
          theme: { background: '#222420', foreground: '#f2f4ee', cursor: '#edb737' },
        })
        terminal = term
        term.loadAddon(fit)
        term.open(element)
        let escapeBeforeTab = false
        term.textarea?.addEventListener('blur', () => { escapeBeforeTab = false })
        term.attachCustomKeyEventHandler((event) => {
          if (event.type !== 'keydown') return true
          if (event.key === 'Tab' && term.options.disableStdin) return false
          const unmodified = !event.altKey && !event.ctrlKey && !event.metaKey && !event.shiftKey
          const exitFocus = escapeBeforeTab && event.key === 'Tab' && unmodified
          escapeBeforeTab = event.key === 'Escape' && unmodified
          if (!exitFocus) return true
          event.preventDefault()
          actionButton.current?.focus()
          return false
        })
        fit.fit()

        const size = () => ({ rows: Math.min(term.rows, 1000), cols: Math.min(term.cols, 1000) })
        let sentSize = size()
        observer = new ResizeObserver(() => {
          window.clearTimeout(fitTimer)
          fitTimer = window.setTimeout(() => {
            fit.fit()
            sendSize()
          }, 75)
        })
        observer.observe(element)

        function sendSize() {
          const next = size()
          if (ready && socket?.readyState === WebSocket.OPEN && (sentSize.rows !== next.rows || sentSize.cols !== next.cols)) {
            socket.send(JSON.stringify({ type: 'resize', ...next }))
            sentSize = next
          }
        }

        const { id } = await api<{ id: string }>(terminalPath, {
          method: 'POST',
          body: JSON.stringify({ generation, containerId: target.id, shell, ...sentSize }),
          signal: controller.signal,
        })
        if (controller.signal.aborted) return

        const url = new URL(`/api/v1${terminalPath}/${key(id)}/stream`, window.location.origin)
        url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
        const stream = new WebSocket(url)
        socket = stream
        stream.binaryType = 'arraybuffer'
        const encoder = new TextEncoder()
        function send(bytes: Uint8Array<ArrayBuffer>) {
          if (!ready || controller.signal.aborted || stream.readyState !== WebSocket.OPEN) return
          for (let offset = 0; offset < bytes.length; offset += frameLimit) {
            stream.send(bytes.subarray(offset, offset + frameLimit))
          }
        }
        term.onData((data) => send(encoder.encode(data)))
        term.onBinary((data) => send(Uint8Array.from(data, (byte) => byte.charCodeAt(0))))

        stream.onmessage = ({ data }) => {
          if (controller.signal.aborted) return
          if (data instanceof ArrayBuffer) {
            term.write(new Uint8Array(data))
            return
          }
          const control = JSON.parse(data) as
            | { type: 'ready'; shellPath: string }
            | { type: 'exit'; reason?: string; exitCode?: number }
          if (control.type === 'ready') {
            ready = true
            sendSize()
            term.options.disableStdin = false
            term.textarea?.setAttribute('aria-describedby', keyboardHintID)
            setState({ phase: 'connected', shellPath: control.shellPath })
            if (document.activeElement === actionButton.current || document.activeElement === document.body) term.focus()
          } else if (control.type === 'exit') {
            if (control.reason === 'container_replaced' || control.reason === 'container_stopped' || control.reason === 'deployment_changed') {
              clearTarget(exitMessages[control.reason])
            } else if (control.reason === 'shell_unavailable') {
              finish(`The selected shell (${shell}) is unavailable in this container.`)
            } else if (control.reason === 'exited') {
              finish(control.exitCode === undefined ? 'Shell exited.' : `Shell exited with code ${control.exitCode}.`)
            } else {
              finish(exitMessages[control.reason ?? ''] ?? 'The terminal session ended.')
            }
          }
        }
        stream.onclose = ({ reason }) => {
          finish(exitMessages[reason] ?? (ready ? 'The terminal connection was lost.' : 'The terminal could not connect.'))
        }
      } catch (error) {
        if (controller.signal.aborted) return
        if (error instanceof APIError && error.code === 'CONTAINER_REPLACED') clearTarget(replaced)
        else finish(error instanceof APIError ? error.message : 'The terminal could not connect.')
      }
    }

    return () => {
      stop()
      terminal?.dispose()
      disconnect.current = null
    }
  }, [attempt, terminalPath, refresh, keyboardHintID])

  useEffect(() => {
    if (state?.phase !== 'ended' || !viewport.current?.contains(document.activeElement)) return
    if (actionButton.current && !actionButton.current.disabled) actionButton.current.focus()
    else if (containerSelect.current && !containerSelect.current.disabled) containerSelect.current.focus()
    else refreshButton.current?.focus()
  }, [state])

  const status = state?.phase === 'connecting' ? 'Connecting…'
    : state?.phase === 'connected' ? `Connected · ${state.shellPath}`
      : state?.message

  return <Panel heading="Container terminal" action={
    <button ref={refreshButton} type="button" className="icon-button" onClick={refresh} aria-label="Refresh containers"><RotateCw size={16} /></button>
  }>
    {query.error && <Notice retry={refresh}>{query.error}</Notice>}
    {!query.error && !query.data && <Loading label="Loading containers…" />}
    {!query.error && !active && unavailable && <p className="terminal-status" role="status">{unavailable}</p>}
    {(query.data?.status === 'ready' || active) && <div className="terminal-controls">
      <div className="field">
        <label htmlFor={selectID}>Container</label>
        <select ref={containerSelect} id={selectID} disabled={active || !!query.error} value={displayedTarget?.id ?? ''} onChange={(event) => {
          const target = targets.find((entry) => entry.id === event.target.value)
          setSelection(target && query.data ? { generation: query.data.generation, target } : undefined)
        }}>
          <option value="">Select a container</option>
          {displayedTarget && !targets.some((target) => target.id === displayedTarget.id)
            && <option value={displayedTarget.id}>{displayedTarget.service} · {displayedTarget.name}</option>}
          {targets.map((target) => <option key={target.id} value={target.id}>{target.service} · {target.name}</option>)}
        </select>
      </div>
      <div className="field terminal-shell">
        <label htmlFor={shellID}>Shell</label>
        <select id={shellID} disabled={active || !!query.error} value={shell} onChange={(event) => setShell(event.target.value as Shell)}>
          <option value="auto">Auto</option>
          <option value="sh">sh</option>
          <option value="bash">bash</option>
          <option value="ash">ash</option>
        </select>
      </div>
      {active
        ? <button ref={actionButton} type="button" className="button" onClick={() => disconnect.current?.()}>Disconnect</button>
        : <button ref={actionButton} type="button" className="button primary" disabled={!selected || !!query.error} onClick={(event) => {
          if (!selection) return
          event.currentTarget.focus()
          setAttempt({ ...selection, shell })
          setState({ phase: 'connecting' })
        }}>Connect</button>}
    </div>}
    <p className="terminal-status" role="status">{!active && selection && !selected && query.data?.status === 'ready' ? replaced : status}</p>
    {state?.phase === 'connected' && <p id={keyboardHintID} className="terminal-status">Press Escape, then Tab to focus Disconnect.</p>}
    {attempt && <div className="terminal-screen">
      <div className="terminal-viewport" ref={viewport} aria-label={`${attempt.target.service} · ${attempt.target.name}`} role="group" />
    </div>}
  </Panel>
}
