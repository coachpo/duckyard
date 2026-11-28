import { Activity, ChevronRight, CircleDot, Play, RotateCcw, RotateCw, Square, Trash2 } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { api, dateTime, key, missing, pending, title, useQuery, write } from './api'
import type { Accepted, Host, Instance, LogLine, Operation, OperationEvent, Resources, ServiceReport } from './api'
import { ConfigInput, DetailLink, Form, FormActions, Header, Help, Loading, Modal, Notice, Panel, PortsInUse, ResourceView, Status } from './components'
import { decodeConfigResponse, encodeConfigRequest, isSecret } from './config'
import type { Config, ConfigField, ConfigValue } from './config'
import { ContainerTerminal } from './terminal'

const sections = [
  ['overview', 'Overview'],
  ['configuration', 'Configuration'],
  ['logs', 'Logs'],
  ['terminal', 'Terminal'],
] as const
type Section = (typeof sections)[number][0]

export function InstancePage({ id, hosts, hostStatusUnavailable }: {
  id: string; hosts: Host[]; hostStatusUnavailable: boolean
}) {
  const path = `/instances/${key(id)}`
  const query = useQuery<Instance>(path, 3000, decodeConfigResponse)
  const [section, setSection] = useState<Section>('overview')
  const [keepConfigEditor, setKeepConfigEditor] = useState(false)
  const [working, setWorking] = useState(false)
  const [actionError, setActionError] = useState<string>()
  const [confirmRemoval, setConfirmRemoval] = useState(false)
  const [submitted, setSubmitted] = useState<{ id: string; previousID?: string }>()
  const instance = query.data
  const host = hosts.find((entry) => entry.id === instance?.hostId)
  const awaitingInstance = submitted && instance?.operationId === submitted.previousID
  const operationID = awaitingInstance ? submitted.id : instance?.operationId
  const operation = useQuery<Operation>(operationID ? `/operations/${key(operationID)}` : '', 1600)
  const operationStatus = awaitingInstance ? operation.data?.status ?? 'queued' : instance?.operationStatus
  const busy = working || awaitingInstance || pending(operationStatus)
  const stale = hostStatusUnavailable || host?.connectionStatus !== 'online' || host.runtimeStatus !== 'ready'
  const removed = instance?.desiredState === 'uninstalled' && instance?.observedState === 'uninstalled'
  const removing = instance?.desiredState === 'uninstalled'
  const retryStart = operation.data?.status === 'failed' &&
    (['install', 'start'].includes(operation.data.type) || operation.data.errorCode === 'ROLLBACK_FAILED')
  const alreadyRunning = instance?.desiredState === 'running' && ['running', 'healthy'].includes(instance.observedState)
  const refreshInstance = query.retry

  function queued(accepted: Accepted) {
    setSubmitted({ id: accepted.operationId, previousID: instance?.operationId })
    setSection((current) => current === 'terminal' ? current : 'overview')
    query.retry()
  }

  // Keep the submission visible while the instance query still holds the previous operation.
  useEffect(() => {
    if (submitted && instance?.operationId !== submitted.previousID) setSubmitted(undefined)
  }, [instance?.operationId, submitted])

  useEffect(() => {
    if (operation.data?.status && !pending(operation.data.status)) refreshInstance()
  }, [operation.data?.id, operation.data?.status, refreshInstance])

  async function action(kind: 'start' | 'stop' | 'restart' | 'uninstall') {
    setActionError(undefined)
    setWorking(true)
    try {
      const accepted = kind === 'uninstall'
        ? await write<Accepted>(path, 'DELETE')
        : await write<Accepted>(`${path}/actions`, 'POST', { action: kind })
      setConfirmRemoval(false)
      queued(accepted)
    } catch (failure) {
      setActionError(failure instanceof Error ? failure.message : 'The operation could not be queued.')
    } finally {
      setWorking(false)
    }
  }

  return <>
    <Header heading={instance?.id ?? 'Application'} back={['#/apps', 'Applications']}
      sub={instance && <><span>{instance.packageId} · {instance.packageVersion}</span><span className="meta-separator">·</span><a className="text-link" href={`#/hosts/${key(instance.hostId)}`}>{host?.name ?? instance.hostId}</a></>}
      action={instance && !removed && <div className="lifecycle-actions">
        <button className="button" type="button" disabled={busy || removing || (alreadyRunning && !retryStart)} onClick={() => void action('start')}><Play size={15} /> Start</button>
        <button className="button" type="button" disabled={busy || removing || (instance.desiredState === 'stopped' && instance.observedState === 'stopped')} onClick={() => void action('stop')}><Square size={15} /> Stop</button>
        <button className="button" type="button" disabled={busy || instance.desiredState !== 'running'} onClick={() => void action('restart')}><RotateCcw size={15} /> Restart</button>
      </div>} />
    {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
    {actionError && !confirmRemoval && <Notice>{actionError}</Notice>}
    {!instance && !query.error && <Loading label="Loading application…" />}
    {instance && <>
      <div className="tabs" role="group" aria-label="Application detail">
        {sections.map(([value, label]) => <button key={value} type="button" className={section === value ? 'selected' : ''} aria-pressed={section === value} onClick={() => {
          if (value === 'configuration') setKeepConfigEditor(true)
          setSection(value)
        }}>{label}</button>)}
      </div>
      {section === 'overview' && <>
        <DeploymentTrace instance={instance} operation={operation.data} operationStatus={operationStatus} host={host} stale={stale} />
        {operation.error && <Notice retry={operation.retry}>{operation.error}</Notice>}
        {operationID && <OperationPanel id={operationID} operation={operation.data} summary />}
        {!!instance.services?.length && <InstanceServices services={instance.services} stale={stale} />}
        <div className="two-panels overview-panels">
          <Panel heading="Deployment">
            <dl className="key-values">
              <div><dt>Compose project</dt><dd className="mono">{instance.composeProject}</dd></div>
              <div><dt>Release</dt><dd className="mono">{instance.currentReleaseId || missing}</dd></div>
              <div><dt>Generation</dt><dd>{instance.deploymentGeneration}</dd></div>
              {!!instance.ports?.length && <div><dt>Published ports</dt><dd className="mono">
                {instance.ports.map((port) => <span className="port-binding" key={`${port.service}/${port.published}/${port.protocol}`}>
                  {port.host}:{port.published} → {port.service}:{port.target}/{port.protocol}
                </span>)}
              </dd></div>}
              <div><dt>Last update</dt><dd>{dateTime(instance.updatedAt)}</dd></div>
            </dl>
          </Panel>
          <InstanceResources path={path} stale={stale} />
        </div>
        {!removed && <div className="instance-footer">
          <button className="button danger" type="button" disabled={busy} onClick={() => { setActionError(undefined); setConfirmRemoval(true) }}><Trash2 size={15} /> Uninstall app</button>
        </div>}
      </>}
      {keepConfigEditor && <div hidden={section !== 'configuration'}>
        <ConfigEditor instance={instance} disabled={busy || removing} working={working} setWorking={setWorking} onQueued={(accepted) => {
          setKeepConfigEditor(false)
          queued(accepted)
        }} />
      </div>}
      {section === 'logs' && <Logs path={path} stale={stale} />}
      {section === 'terminal' && <ContainerTerminal path={path} />}
    </>}
    {confirmRemoval && <Modal heading={`Uninstall ${id}?`} onClose={() => setConfirmRemoval(false)} busy={working}>
      <Form onSubmit={() => void action('uninstall')} error={actionError}>
        <p className="dialog-copy">The agent will remove this application’s containers. Its data directories will be kept on the host.</p>
        <FormActions cancel={() => setConfirmRemoval(false)} submit="Uninstall application" working={working} />
      </Form>
    </Modal>}
  </>
}

function DeploymentTrace({ instance, operation, operationStatus, host, stale }: {
  instance: Instance; operation?: Operation; operationStatus?: string; host?: Host; stale: boolean
}) {
  const phase = operation?.status === operationStatus && operation?.phase && operation.phase !== operation.status
    ? title(operation.phase) : host?.name ?? instance.hostId
  return <section className="deployment-trace" aria-label="Deployment state">
    <div className="trace-step">
      <span className="trace-title">Desired state</span>
      <Status value={instance.desiredState} />
      <small>Generation {instance.deploymentGeneration}</small>
    </div>
    <ChevronRight size={16} className="trace-arrow" aria-hidden="true" />
    <div className="trace-step">
      <span className="trace-title">Agent operation</span>
      <Status value={operationStatus || 'idle'} />
      <small>{phase}</small>
    </div>
    <ChevronRight size={16} className="trace-arrow" aria-hidden="true" />
    <div className="trace-step">
      <span className="trace-title">Observed state</span>
      <Status value={instance.observedState} />
      <small>{stale ? 'Last reported health' : 'Health'} · {title(instance.health)}</small>
    </div>
  </section>
}

function InstanceServices({ services, stale }: { services: ServiceReport[]; stale: boolean }) {
  const [page, setPage] = useState(0)
  const pageSize = 50
  const pageCount = Math.ceil(services.length / pageSize)
  const currentPage = Math.min(page, pageCount - 1)
  const first = currentPage * pageSize
  const last = Math.min(first + pageSize, services.length)
  return <Panel heading="Services">
    {pageCount > 1 && <div className="service-pages">
      <small aria-live="polite">{first + 1}–{last} of {services.length} services</small>
      <button type="button" className="button" aria-label="Previous services" disabled={currentPage === 0} onClick={() => setPage(currentPage - 1)}>Previous</button>
      <button type="button" className="button" aria-label="Next services" disabled={currentPage + 1 === pageCount} onClick={() => setPage(currentPage + 1)}>Next</button>
    </div>}
    <dl className="key-values">
      {services.slice(first, last).map((service) => <div key={service.service}>
        <dt><code>{service.service}</code>{service.init && <small>Initialization task</small>}</dt>
        <dd>
          <Status value={service.state} />
          {service.health && service.health !== 'unknown' && <small>Health · {title(service.health)}</small>}
          {service.exitCode !== undefined && <small>Exit code {service.exitCode}</small>}
        </dd>
      </div>)}
    </dl>
    {stale && <p className="inline-empty">Last reported by the agent.</p>}
  </Panel>
}

function InstanceResources({ path, stale }: { path: string; stale: boolean }) {
  const query = useQuery<Resources>(`${path}/stats`, 4500)
  return <Panel heading="Application resources" action={<button className="icon-button" type="button" onClick={query.retry} aria-label="Refresh resources"><RotateCw size={16} /></button>}>
    {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
    {query.data === undefined && !query.error && <Loading label="Loading resources…" />}
    {query.data !== undefined && <ResourceView resources={query.data ?? {}} />}
    {stale && query.data !== undefined && <p className="inline-empty">Last reported by the agent.</p>}
  </Panel>
}

function configPatch(config: Config, base: Config, fields: ConfigField[]) {
  const patch = { ...config }
  for (const field of fields) {
    const value = patch[field.key]
    const current = base[field.key]
    if (value === current || (field.type === 'integer' && typeof value === 'string' && typeof current === 'string'
      && /^-?[0-9]+$/.test(value) && BigInt(value) === BigInt(current))) {
      delete patch[field.key]
    }
  }
  return patch
}

function ConfigEditor({ instance, disabled, working, setWorking, onQueued }: {
  instance: Instance; disabled: boolean; working: boolean; setWorking: (working: boolean) => void;
  onQueued: (accepted: Accepted) => void
}) {
  const fields = instance.configFields ?? []
  const [draft, setDraft] = useState<{ config: Config; revision: number }>(() => ({ config: {}, revision: instance.revision }))
  const [error, setError] = useState<string>()
  const base = instance.config ?? {}
  const patch = configPatch(draft.config, base, fields)
  const hasDraft = Object.keys(draft.config).length > 0
  const changed = Object.keys(patch).length > 0
  const stale = changed && instance.revision !== draft.revision

  function update(name: string, value?: ConfigValue) {
    setError(undefined)
    setDraft((prior) => {
      const config = { ...prior.config }
      if (value === undefined || value === base[name]) delete config[name]
      else config[name] = value
      return { config, revision: Object.keys(configPatch(prior.config, base, fields)).length ? prior.revision : instance.revision }
    })
  }

  async function save() {
    setWorking(true)
    setError(undefined)
    try {
      const body = encodeConfigRequest({ config: patch, expectedRevision: draft.revision }, fields)
      const accepted = await api<Accepted>(`/instances/${key(instance.id)}/config`, { method: 'PATCH', body })
      onQueued(accepted)
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : 'Configuration could not be queued.')
    } finally {
      setWorking(false)
    }
  }

  return <section className="settings-region" aria-label="Application configuration">
    <div><h2>Deployment configuration</h2><p>Revision {instance.revision}</p>
      {(instance.configuredSecrets?.length ?? 0) > 0 && <Help>Enter a new value to replace a configured secret.</Help>}
    </div>
    <div className="settings-panel">
      {fields.length ? <Form onSubmit={save} error={error}>
        <fieldset disabled={disabled || working}>
          <legend className="sr-only">Configuration fields</legend>
          {!!instance.ports?.length && fields.some((field) => field.type === 'integer' && !field.immutable)
            && <PortsInUse hostId={instance.hostId} except={instance.id} />}
          {fields.map((field) => {
            const secret = isSecret(field)
            return <ConfigInput key={field.key} field={field} current={base[field.key]} value={draft.config[field.key] ?? (secret ? undefined : base[field.key] ?? field.default)}
              onChange={(value) => update(field.key, value)}
              editing configured={instance.configuredSecrets?.includes(field.key)} />
          })}
        </fieldset>
        {stale && <Notice>Configuration was updated elsewhere. Discard changes to load the latest revision.</Notice>}
        {disabled && <p className="inline-empty">Configuration is unavailable while an operation is pending or the application is removed.</p>}
        <div className="form-actions">
          {hasDraft && <button type="button" className="button" disabled={working} onClick={() => { setError(undefined); setDraft({ config: {}, revision: instance.revision }) }}>Discard changes</button>}
          <button className="button primary" type="submit" disabled={!changed || disabled || stale || working}>{working ? 'Submitting…' : 'Apply configuration'}</button>
        </div>
      </Form> : <p className="inline-empty">This package has no configurable fields.</p>}
    </div>
  </section>
}

function Logs({ path, stale }: { path: string; stale: boolean }) {
  const [tail, setTail] = useState('200')
  const [follow, setFollow] = useState(true)
  const query = useQuery<LogLine[] | null>(`${path}/logs?tail=${tail}`, follow ? 3000 : 0)
  const region = useRef<HTMLPreElement>(null)
  const atBottom = useRef(true)
  const logs = query.data ?? []
  useLayoutEffect(() => {
    if (follow && atBottom.current && region.current) region.current.scrollTop = region.current.scrollHeight
  }, [follow, logs])
  return <Panel heading="Application logs" className="logs-panel" action={<div className="log-actions">
    <label><input type="checkbox" checked={follow} onChange={(event) => setFollow(event.target.checked)} /> Auto-refresh</label>
    <select aria-label="Number of log lines" value={tail} onChange={(event) => { atBottom.current = true; setTail(event.target.value) }}>
      <option value="50">Last 50 lines</option><option value="100">Last 100 lines</option><option value="200">Last 200 lines</option>
    </select>
    <button type="button" className="icon-button" onClick={query.retry} aria-label="Refresh logs"><RotateCw size={16} /></button>
  </div>}>
    {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
    {!query.error && query.data === undefined && <Loading label="Loading logs…" />}
    {query.data !== undefined && <pre ref={region} tabIndex={0} aria-label="Log output" onScroll={(event) => {
      const output = event.currentTarget
      atBottom.current = output.scrollHeight - output.clientHeight - output.scrollTop <= 1
    }}>
      {logs.length ? logs.map((line, index) => <span className="log-line" key={index}>{line.service && <span className="log-service">{line.service} </span>}{line.line}{'\n'}</span>)
        : <span className="log-empty">No log lines reported.</span>}
    </pre>}
    {stale && query.data !== undefined && <p className="inline-empty">Showing the last snapshot reported by the agent.</p>}
  </Panel>
}

function OperationPanel({ id, operation, summary = false }: { id: string; operation?: Operation; summary?: boolean }) {
  const events = useQuery<OperationEvent[] | null>(`/operations/${key(id)}/events`, operation && !pending(operation.status) ? 0 : 1600)
  const history = events.data ?? []
  const visible = summary ? history.slice(-4) : history
  const failure = operation?.failure ?? history.at(-1)?.failure
  return <Panel heading={summary ? 'Latest operation' : 'Operation events'} className="operation-panel"
    action={summary && <DetailLink href={`#/operations/${key(id)}`}>View operation</DetailLink>}>
    {operation && <div className="operation-summary">
      <Activity size={16} /><strong>{title(operation.type)}</strong><Status value={operation.status} />
      {operation.phase && operation.phase !== operation.status && <small>{title(operation.phase)}</small>}
    </div>}
    {operation?.error && <Notice>{operation.error}{operation.errorCode && <> <code>{operation.errorCode}</code></>}</Notice>}
    {failure && <div className="operation-failure">
      <dl className="key-values">
        <div><dt>Service</dt><dd><code>{failure.service}</code></dd></div>
        <div><dt>Phase</dt><dd>{title(failure.phase)}</dd></div>
        <div><dt>Reason</dt><dd>{title(failure.reason)}</dd></div>
        {failure.exitCode !== undefined && <div><dt>Exit code</dt><dd>{failure.exitCode}</dd></div>}
      </dl>
      {failure.diagnostic && <pre>{failure.diagnostic}</pre>}
    </div>}
    {events.error && <Notice retry={events.retry}>{events.error}</Notice>}
    {events.data === undefined && !events.error && <Loading label="Loading operation events…" />}
    {events.data !== undefined && (visible.length ? <ol className="events">
      {visible.map((event, index) => <li key={`${event.at}-${index}`}><CircleDot size={15} /><time dateTime={event.at}>{dateTime(event.at)}</time><strong>{title(event.phase)}</strong>{event.message && <span>{event.message}</span>}</li>)}
    </ol> : <p className="inline-empty">{operation?.status === 'queued' ? 'Waiting for the target agent.' : 'No operation events reported.'}</p>)}
  </Panel>
}

export function OperationPage({ id, hosts }: { id: string; hosts: Host[] }) {
  const query = useQuery<Operation>(`/operations/${key(id)}`, 1600)
  const operation = query.data
  const host = hosts.find((entry) => entry.id === operation?.hostId)
  return <>
    <Header heading={operation ? `${title(operation.type)} operation` : 'Operation'} back={operation ? [`#/instances/${key(operation.instanceId)}`, operation.instanceId] : ['#/apps', 'Applications']} sub={<code>{id}</code>} />
    {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
    {!operation && !query.error && <Loading label="Loading operation…" />}
    {operation && <>
      <Panel heading="Execution">
        <dl className="key-values operation-details">
          <div><dt>Target host</dt><dd><a className="text-link" href={`#/hosts/${key(operation.hostId)}`}>{host?.name ?? operation.hostId}</a></dd></div>
          <div><dt>Deployment generation</dt><dd>{operation.deploymentGeneration}</dd></div>
          <div><dt>Queued</dt><dd>{dateTime(operation.createdAt)}</dd></div>
          <div><dt>Started</dt><dd>{dateTime(operation.startedAt)}</dd></div>
          <div><dt>Finished</dt><dd>{dateTime(operation.finishedAt)}</dd></div>
        </dl>
      </Panel>
      <OperationPanel id={id} operation={operation} />
    </>}
  </>
}
