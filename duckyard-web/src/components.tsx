import { AlertCircle, ArrowLeft, ChevronRight, CircleHelp, RotateCw, X } from 'lucide-react'
import { useCallback, useId, useLayoutEffect, useRef, useState } from 'react'
import type { ClipboardEvent, FormEvent, ReactNode, RefObject } from 'react'
import { bytes, hostPorts, key, missing, title, useQuery } from './api'
import type { Instance, Resources } from './api'
import { ConfigTextHistory, configInputValue, configTextForTextarea, decodeConfigResponse, isSecret, replaceConfigText } from './config'
import type { ConfigField, ConfigValue } from './config'

export function DuckMark() {
  return <span className="duck-mark" aria-hidden="true"><span /><i /><b /></span>
}

export function Header({ heading, sub, action, back }: { heading: string; sub?: ReactNode; action?: ReactNode; back?: [string, string] }) {
  return (
    <header className="page-heading">
      <div>
        {back && <a className="back-link" href={back[0]}><ArrowLeft size={15} />{back[1]}</a>}
        <h1>{heading}</h1>
        {sub && <p>{sub}</p>}
      </div>
      {action && <div className="heading-action">{action}</div>}
    </header>
  )
}

export function Status({ value }: { value?: string }) {
  const state = value?.toLowerCase().replace(/[-_\s]/g, '')
  const tone = state && ['healthy', 'running', 'online', 'ready', 'succeeded', 'active'].includes(state) ? 'positive'
    : state && ['unhealthy', 'notready', 'failed', 'error', 'degraded'].includes(state) ? 'negative'
      : state && ['queued', 'starting', 'pending', 'maintenance', 'installing'].includes(state) ? 'warning' : 'neutral'
  return <span className={`status status-${tone}`}><span aria-hidden="true" />{title(value)}</span>
}

export function Notice({ children, retry }: { children: ReactNode; retry?: () => void }) {
  return (
    <div className="notice" role="alert">
      <AlertCircle size={17} />
      <span>{children}</span>
      {retry && <button type="button" className="plain-button" onClick={retry}>Retry</button>}
    </div>
  )
}

export function Loading({ label }: { label: string }) {
  return <p className="loading" role="status"><RotateCw size={15} />{label}</p>
}

export function Empty({ title, children, icon }: { title: string; children?: ReactNode; icon?: ReactNode }) {
  return <div className="empty">{icon && <div className="empty-icon">{icon}</div>}<h2>{title}</h2>{children}</div>
}

export function DetailLink({ href, children, label }: { href: string; children?: ReactNode; label?: string }) {
  return <a className="detail-link" href={href} aria-label={label}>{children}<ChevronRight size={16} /></a>
}

export function Modal({ heading, onClose, busy, children }: {
  heading: string; onClose: () => void; busy?: boolean; children: ReactNode
}) {
  const dialog = useRef<HTMLDialogElement>(null)
  const label = useId()
  useLayoutEffect(() => {
    const element = dialog.current!
    element.showModal()

    // Some engines still scroll the page from a backdrop or a non-scrollable dialog.
    function containWheel(event: WheelEvent) {
      if (event.ctrlKey) return
      const { left, right, top, bottom } = element.getBoundingClientRect()
      const inside = event.clientX >= left && event.clientX <= right && event.clientY >= top && event.clientY <= bottom
      const target = event.target
      if (inside && target instanceof Element && element.contains(target)) {
        for (let node: Element | null = target; node && node !== element.parentElement; node = node.parentElement) {
          if (node.scrollHeight <= node.clientHeight) continue
          const overflow = getComputedStyle(node).overflowY
          if (overflow === 'auto' || overflow === 'scroll') return
        }
      }
      event.preventDefault()
    }
    window.addEventListener('wheel', containWheel, { capture: true, passive: false })
    return () => {
      window.removeEventListener('wheel', containWheel, true)
      if (element.open) element.close()
    }
  }, [])
  function dismiss() {
    dialog.current?.close()
    onClose()
  }
  return (
    <dialog ref={dialog} aria-labelledby={label} onCancel={(event) => {
      event.preventDefault()
      if (!busy) dismiss()
    }}>
      <div className="dialog-top">
        <h2 id={label}>{heading}</h2>
        <button type="button" className="icon-button" disabled={busy} onClick={dismiss} aria-label="Close dialog"><X size={19} /></button>
      </div>
      {children}
    </dialog>
  )
}

export function ConfigInput({ field, value, current, onChange, editing = false, configured = false, showCurrent = false }: {
  field: ConfigField
  value?: ConfigValue
  current?: ConfigValue
  onChange: (value: ConfigValue | undefined) => void
  editing?: boolean
  configured?: boolean
  showCurrent?: boolean
}) {
  const id = useId()
  const [multilineMode, setMultilineMode] = useState(false)
  const singleLine = useRef<HTMLInputElement>(null)
  const focusTextareaAt = useRef<number>(null)
  const clipboardText = useRef<string>(null)
  const beforeEdit = useRef<{ value: string; inputType: string; start: number; end: number }>(null)
  const textHistory = useRef<ConfigTextHistory>(null)
  const watchTextarea = useCallback((textarea: HTMLTextAreaElement | null) => {
    if (!textarea) return
    if (focusTextareaAt.current !== null) {
      textarea.focus()
      textarea.setSelectionRange(focusTextareaAt.current, focusTextareaAt.current)
      focusTextareaAt.current = null
    }
    // A native beforeinput listener also sees deletions and captures selection before the DOM changes.
    function rememberSelection(event: InputEvent) {
      const target = event.currentTarget as HTMLTextAreaElement
      beforeEdit.current = {
        value: target.value,
        inputType: event.inputType,
        start: target.selectionStart,
        end: target.selectionEnd,
      }
    }
    textarea.addEventListener('beforeinput', rememberSelection)
    return () => {
      textarea.removeEventListener('beforeinput', rememberSelection)
      beforeEdit.current = null
      clipboardText.current = null
      textHistory.current = null
    }
  }, [])
  const secret = isSecret(field)
  const disabled = editing && field.immutable
  const integer = field.type === 'integer'
  const text = value === undefined ? '' : String(value)
  const hasLineBreaks = /[\r\n]/.test(text)
  const multiline = field.type === 'string' && (multilineMode || hasLineBreaks)
  const pastedSecret = secret && hasLineBreaks
  const required = integer || field.type === 'path'
    ? (editing && value !== undefined) || (field.required && field.default === undefined)
    : field.required && (!secret || !editing || !configured)
  const emptySecret = secret && !field.required && value === ''
  const placeholder = editing ? 'Keep current value'
    : field.default !== undefined ? 'Use package default' : field.required ? 'Select a value' : 'Not set'
  const hint = field.description || (disabled ? 'Set during installation.' : secret && editing && configured ? 'Configured. Leave blank to keep the current value.' : undefined)
  const showCurrentValue = showCurrent && !secret
  const description = [hint && `${id}-hint`, showCurrentValue && `${id}-current`].filter(Boolean).join(' ')
  const props = { id, disabled, required, 'aria-describedby': description || undefined }
  const selectProps = { ...props, required: required && field.default === undefined }
  const options = field.options ?? []
  const selected = typeof value === 'string' ? options.indexOf(value) : -1
  const label = field.label || field.key

  function pasteMultiline(event: ClipboardEvent<HTMLInputElement>) {
    const inserted = event.clipboardData.getData('text/plain')
    if (!/[\r\n]/.test(inserted)) return
    event.preventDefault()
    const { value, selectionStart, selectionEnd } = event.currentTarget
    if (field.type === 'string') {
      focusTextareaAt.current = (selectionStart ?? 0) + configTextForTextarea(inserted).length
      setMultilineMode(true)
    }
    onChange(pastedSecret ? inserted : replaceConfigText(text, selectionStart ?? 0, selectionEnd ?? value.length, inserted))
  }

  function rememberPaste(event: ClipboardEvent<HTMLTextAreaElement>) {
    clipboardText.current = event.clipboardData.getData('text/plain')
  }

  function editTextarea(event: FormEvent<HTMLTextAreaElement>) {
    const before = beforeEdit.current
    beforeEdit.current = null
    const target = event.currentTarget
    const inputType = event.nativeEvent instanceof InputEvent ? event.nativeEvent.inputType : ''
    const selection = before?.value === configTextForTextarea(text) && before.inputType === inputType ? before : undefined
    const pasted = inputType === 'insertFromPaste' ? clipboardText.current ?? undefined : undefined
    clipboardText.current = null
    setMultilineMode(true)
    textHistory.current ??= new ConfigTextHistory()
    onChange(textHistory.current.update(text, target.value, { inputType, caret: target.selectionStart }, selection, pasted))
  }

  return (
    <div className="field">
      <div className="field-heading">
        <label htmlFor={id}>{label}{field.required && <span className="required" aria-hidden="true"> *</span>}</label>
        {field.type === 'string' && !disabled && !hasLineBreaks && <button type="button" className="plain-button"
          aria-label={`${multiline ? 'Single line' : 'Multiple lines'} for ${label}`} aria-controls={id}
          onClick={() => setMultilineMode(!multilineMode)}>{multiline ? 'Single line' : 'Multiple lines'}</button>}
      </div>
      {field.type === 'enum' ? (
        <select {...selectProps} value={selected < 0 ? '' : selected} onChange={(event) => onChange(event.target.value === '' ? undefined : options[Number(event.target.value)])}>
          <option value="">{placeholder}</option>
          {options.map((option, index) => <option key={option} value={index}>{option === '' ? 'Empty value' : option}</option>)}
        </select>
      ) : field.type === 'boolean' ? (
        <select {...selectProps} value={value === undefined ? '' : String(value)} onChange={(event) => onChange(event.target.value === '' ? undefined : event.target.value === 'true')}>
          <option value="">{placeholder}</option>
          <option value="true">True</option>
          <option value="false">False</option>
        </select>
      ) : multiline ? (
        <textarea {...props} ref={watchTextarea} rows={3} autoComplete="off" value={configTextForTextarea(text)}
          onInput={editTextarea} onPaste={rememberPaste} />
      ) : (
        <input
          {...props}
          ref={singleLine}
          type={secret ? 'password' : 'text'}
          pattern={integer ? '-?[0-9]+' : undefined}
          autoComplete={secret ? 'new-password' : 'off'}
          value={pastedSecret ? '' : text}
          placeholder={pastedSecret ? 'Multiline value entered' : undefined}
          readOnly={pastedSecret}
          onPaste={secret || field.type === 'string' ? pasteMultiline : undefined}
          onChange={(event) => onChange(configInputValue(field, event.target.value, current))}
        />
      )}
      {pastedSecret && <div className="field-heading">
        <button type="button" className="plain-button" disabled={disabled}
          aria-label={`Replace multiline value for ${label}`} onClick={() => {
            singleLine.current?.focus()
            onChange(undefined)
          }}>Replace multiline value</button>
      </div>}
      {secret && !field.required && !disabled && <label className="empty-value">
        <input type="checkbox" checked={emptySecret} onChange={(event) => onChange(event.target.checked ? '' : undefined)} />
        Set an empty value
      </label>}
      {hint && <small id={`${id}-hint`}>{hint}</small>}
      {showCurrentValue && <small id={`${id}-current`}>Current value: {current === undefined ? 'Not set'
        : current === '' ? 'Empty' : <code className="current-config-value">{String(current)}</code>}</small>}
    </div>
  )
}

export function FormActions({ cancel, submit, working, disabled }: {
  cancel?: () => void; submit: string; working?: boolean; disabled?: boolean
}) {
  return (
    <div className="form-actions">
      {cancel && <button type="button" className="button" onClick={cancel} disabled={working}>Cancel</button>}
      <button type="submit" className="button primary" disabled={working || disabled}>{working ? 'Submitting…' : submit}</button>
    </div>
  )
}

export function Form({ children, onSubmit, error }: {
  children: ReactNode
  onSubmit: () => void
  error?: string
}) {
  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    onSubmit()
  }
  return <form method="post" className="form-grid" onSubmit={submit}>{children}{error && <Notice>{error}</Notice>}</form>
}

export function ResourceView({ resources, host = false }: { resources: Resources; host?: boolean }) {
  if (Object.keys(resources).length === 0) return <p className="inline-empty">No resource samples yet.</p>
  const cpu = resources.cpuPercent
  return (
    <dl className="resource-view">
      <div>
        <dt>CPU</dt>
        <dd>{cpu === undefined ? missing : `${cpu.toLocaleString(undefined, { maximumFractionDigits: 1 })}%`}
          {host && resources.cpuCores !== undefined && <small>{resources.cpuCores} {resources.cpuCores === 1 ? 'core' : 'cores'}</small>}
        </dd>
      </div>
      <div>
        <dt>Memory used</dt>
        <dd>{bytes(resources.memoryUsed)}
          {resources.memoryTotal !== undefined && <small>of {bytes(resources.memoryTotal)}</small>}
        </dd>
      </div>
      {host && <div>
        <dt>Disk available</dt>
        <dd>{bytes(resources.diskAvailable ?? (resources.diskTotal ? 0 : undefined))}
          {resources.diskTotal !== undefined && <small>of {bytes(resources.diskTotal)}</small>}
        </dd>
      </div>}
    </dl>
  )
}

export function Panel({ heading, action, children, className = '', headingRef }: {
  heading: string; action?: ReactNode; children: ReactNode; className?: string
  headingRef?: RefObject<HTMLHeadingElement | null>
}) {
  return <section className={`panel ${className}`}>
    <div className="panel-heading"><h2 ref={headingRef} tabIndex={headingRef ? -1 : undefined}>{heading}</h2>{action}</div>
    {children}
  </section>
}

export function PortsInUse({ hostId, except, id }: { hostId: string; except?: string; id?: string }) {
  const apps = useQuery<Instance[] | null>(hostId ? `/hosts/${key(hostId)}/instances` : '', 3500, decodeConfigResponse)
  const used = hostPorts((apps.data ?? []).filter((app) => app.id !== except), true)
  const labels = new Set(used.map((port) => `${port.published}/${port.protocol} (${port.instance})`))
  if (!id && !labels.size) return null
  return <small className="port-hint" id={id}>
    {labels.size > 0 && `Ports in use on this host: ${[...labels].join(', ')}`}
  </small>
}

export function Help({ children }: { children: ReactNode }) {
  return <p className="help"><CircleHelp size={15} /><span>{children}</span></p>
}
