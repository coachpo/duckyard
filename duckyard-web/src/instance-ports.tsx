import { Copy } from 'lucide-react'
import { useCallback, useEffect, useId, useRef, useState } from 'react'
import type { PublishedPort } from './api'

export function InstancePorts({ ports, hostName }: { ports: PublishedPort[]; hostName: string }) {
  const hasPorts = ports.length > 0
  const bindingsID = useId()
  const bindings = useRef<HTMLDivElement>(null)
  const reset = useRef<number | undefined>(undefined)
  const [feedback, setFeedback] = useState('')
  const copy = useCallback(async () => {
    const text = bindings.current!.innerText.trim()
    let message: string
    try {
      await navigator.clipboard.writeText(text)
      message = 'Port bindings copied.'
    } catch {
      message = 'Clipboard unavailable. Select and copy the bindings above.'
    }
    setFeedback((previous) => previous === message ? `${message}\u00a0` : message)
    window.clearTimeout(reset.current)
    reset.current = window.setTimeout(() => setFeedback(''), 3500)
  }, [])

  useEffect(() => {
    const target = bindings.current
    target?.addEventListener('command', copy)
    return () => {
      target?.removeEventListener('command', copy)
      window.clearTimeout(reset.current)
    }
  }, [copy, hasPorts])

  if (!hasPorts) return null
  const command = { command: '--copy', commandfor: bindingsID }
  return <div>
    <dt>Published ports</dt>
    <dd className="published-port-access">
      <div id={bindingsID} ref={bindings}>
        {ports.map(({ host, published, target, service, protocol }) => (
          <code className="port-binding" key={`${published}/${protocol}`}>{host}:{published} → {service}:{target}/{protocol}</code>
        ))}
      </div>
      {ports.some((port) => port.host === '127.0.0.1') && <small>
        Use <code>127.0.0.1</code> on <strong>{hostName}</strong>. Forward the port to your device for remote access.
      </small>}
      {ports.some((port) => port.host === '0.0.0.0') && <small>
        For <code>0.0.0.0</code> bindings, use a reachable address for <strong>{hostName}</strong>.
      </small>}
      <button className="button" type="button" {...command}
        onClick={'CommandEvent' in window ? undefined : () => void copy()}>
        <Copy size={15} aria-hidden="true" /> Copy port bindings
      </button>
      <small role="status">{feedback}</small>
    </dd>
  </div>
}
