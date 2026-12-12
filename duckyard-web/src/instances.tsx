import { Activity, ChevronRight, CircleDot, Play, RotateCcw, RotateCw, Square, Trash2 } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import type { RefObject } from 'react'
import { api, APIError, dateTime, key, missing, pending, title, useQuery, write } from './api'
import type { Accepted, Host, Instance, LogLine, Operation, OperationEvent, Resources, RetainedData, ServiceReport } from './api'
import { ConfigInput, DetailLink, Form, FormActions, Header, Help, Loading, Modal, Notice, Panel, PortsInUse, ResourceView, Status } from './components'
import { decodeConfigResponse, encodeConfigRequest, isSecret } from './config'
import type { Config, ConfigField, ConfigValue } from './config'
import { InstancePorts } from './instance-ports'
import { historyHref, operationHref } from './operation-history'
import { ContainerTerminal } from './terminal'

const sections = [
  ['overview', 'Overview'],
  ['configuration', 'Configuration'],
  ['logs', 'Logs'],
  ['terminal', 'Terminal'],
] as const
type Section = (typeof sections)[number][0]
type ConfigDraft = { config: Config; revision: number; reenterSecrets?: boolean }
type EditorDraft = ConfigDraft & { recoveryId?: string; input?: { revision: number; values: Config } }
export type ConfigurationRecovery = { operationId: string; draft: ConfigDraft; failed?: true }
export type TrackConfigurationSubmission = (instanceId: string) => (recovery: ConfigurationRecovery) => void
export type UpdateConfigurationRecovery = (
  instanceId: string, update: (previous?: ConfigurationRecovery) => ConfigurationRecovery | undefined,
) => void
const operationPolling = { pollWhile: (operation: Operation) => pending(operation.status) }

function terminalStatus(status?: string) {
  return status === 'succeeded' || status === 'failed' ? status : undefined
}

// A trigger that becomes disabled or unmounted drops keyboard focus to the page,
// or in WebKit to the main region. Move it only then, so focus the
// administrator moved stays put.
function focusLost() {
  const current = document.activeElement
  return !current || current === document.body || current.matches('main, :disabled')
}

function hasConfigDraft(draft?: ConfigDraft) {
  return draft && (draft.reenterSecrets || Object.keys(draft.config).length > 0)
}

export function InstancePage({ id, hosts, hostStatusUnavailable, recovery, trackSubmission, updateRecovery }: {
  id: string; hosts: Host[]; hostStatusUnavailable: boolean
  recovery?: ConfigurationRecovery; trackSubmission: TrackConfigurationSubmission; updateRecovery: UpdateConfigurationRecovery
}) {
  const path = `/instances/${key(id)}`
  const query = useQuery<Instance>(path, 3000, decodeConfigResponse)
  const [section, setSection] = useState<Section>('overview')
  const [keepConfigEditor, setKeepConfigEditor] = useState(false)
  const [configDraft, setConfigDraft] = useState<EditorDraft>()
  const [recoveryToLoad, setRecoveryToLoad] = useState<ConfigurationRecovery>()
  const keepEditsButton = useRef<HTMLButtonElement>(null)
  const configHeading = useRef<HTMLHeadingElement>(null)
  const focusConfiguration = useRef(false)
  const operationHeading = useRef<HTMLHeadingElement>(null)
  const [operationFocus, setOperationFocus] = useState(0)
  const refocus = useRef<HTMLElement>(undefined)
  const [working, setWorking] = useState(false)
  const [actionError, setActionError] = useState<string>()
  const [confirmRemoval, setConfirmRemoval] = useState(false)
  const [submitted, setSubmitted] = useState<{ id: string; previousID?: string }>()
  const instance = query.data
  const host = hosts.find((entry) => entry.id === instance?.hostId)
  const awaitingInstance = submitted && instance?.operationId === submitted.previousID
  const operationID = awaitingInstance ? submitted.id : instance?.operationId
  const operation = useQuery<Operation>(operationID ? `/operations/${key(operationID)}` : '', 1600, undefined, operationPolling)
  const historicalRecovery = recovery && recovery.operationId !== operationID ? recovery : undefined
  const historicalDetails = useQuery<Operation>(instance && historicalRecovery
    ? `/operations/${key(historicalRecovery.operationId)}` : '', 1600, undefined, operationPolling)
  const recoveryDetails = historicalRecovery ? historicalDetails.data : operation.data
  const recoveryStatus = recovery && (
    (recovery.operationId === instance?.operationId ? terminalStatus(instance.operationStatus) : undefined)
    ?? (recovery.operationId === recoveryDetails?.id ? terminalStatus(recoveryDetails.status) : undefined)
    ?? (recovery.failed ? 'failed' : undefined)
  )
  const failedRecovery = recoveryStatus === 'failed' ? recovery : undefined
  const listedStatus = awaitingInstance ? undefined : instance?.operationStatus
  const detailedStatus = operation.data?.status
  // The two reads can arrive in either order. For this ID, neither can undo a claim or a terminal result.
  const operationStatus = terminalStatus(listedStatus) ?? terminalStatus(detailedStatus) ??
    (listedStatus === 'running' || detailedStatus === 'running' ? 'running' : listedStatus ?? detailedStatus ?? (awaitingInstance ? 'queued' : undefined))
  const busy = working || awaitingInstance || pending(instance?.operationStatus)
  const stale = hostStatusUnavailable || host?.connectionStatus !== 'online' || host.runtimeStatus !== 'ready'
  const removed = instance?.desiredState === 'uninstalled' && instance?.observedState === 'uninstalled'
  const removing = instance?.desiredState === 'uninstalled'
  const retained = useQuery<RetainedData[]>(removed && host?.dataInheritanceSupported && host.managementStatus === 'active' && !hostStatusUnavailable
    ? `/hosts/${key(instance.hostId)}/retained-data?packageId=${key(instance.packageId)}` : '')
  const retryStart = operation.data?.status === 'failed' &&
    (['install', 'start'].includes(operation.data.type) || operation.data.errorCode === 'ROLLBACK_FAILED')
  const alreadyRunning = instance?.desiredState === 'running' && ['running', 'healthy'].includes(instance.observedState)
  const refreshInstance = query.retry

  function queued(accepted: Accepted) {
    setSubmitted({ id: accepted.operationId, previousID: instance?.operationId })
    setSection((current) => current === 'terminal' ? current : 'overview')
    setOperationFocus((request) => request + 1)
    query.retry()
  }

  function showConfiguration(restoreFocus = false) {
    focusConfiguration.current = restoreFocus
    setKeepConfigEditor(true)
    setSection('configuration')
  }

  function loadFailedDraft(selected: ConfigurationRecovery) {
    setConfigDraft({ ...selected.draft, recoveryId: selected.operationId })
    setRecoveryToLoad(undefined)
    showConfiguration(true)
  }

  function continueFailedConfiguration() {
    if (!failedRecovery) return
    if (configDraft?.recoveryId === failedRecovery.operationId) showConfiguration(true)
    else if (hasConfigDraft(configDraft)) setRecoveryToLoad(failedRecovery)
    else loadFailedDraft(failedRecovery)
  }

  function discardConfiguration() {
    const recoveryId = configDraft?.recoveryId
    setConfigDraft(undefined)
    if (recoveryId) {
      updateRecovery(id, (current) => current?.operationId === recoveryId ? undefined : current)
    }
  }

  function startConfigurationSubmission() {
    const remember = trackSubmission(id)
    return (accepted: Accepted, draft: ConfigDraft) => {
      remember({ operationId: accepted.operationId, draft })
      setConfigDraft(undefined)
      setKeepConfigEditor(false)
      queued(accepted)
    }
  }

  // Keep the submission visible while the instance query still holds the previous operation.
  useEffect(() => {
    if (submitted && instance?.operationId !== submitted.previousID) setSubmitted(undefined)
  }, [instance?.operationId, submitted])

  useEffect(() => {
    if (operation.data?.status && !pending(operation.data.status)) refreshInstance()
  }, [operation.data?.id, operation.data?.status, refreshInstance])

  useEffect(() => {
    if (!recovery || recovery.failed || !recoveryStatus) return
    updateRecovery(id, (current) => {
      if (current?.operationId !== recovery.operationId) return current
      return recoveryStatus === 'failed' ? { ...current, failed: true } : undefined
    })
  }, [id, recovery, recoveryStatus, updateRecovery])

  useLayoutEffect(() => {
    if (recoveryToLoad) {
      keepEditsButton.current?.focus()
      return
    }
    if (section !== 'configuration' || !focusConfiguration.current) return
    focusConfiguration.current = false
    configHeading.current?.focus()
  }, [section, recoveryToLoad])

  async function action(kind: 'start' | 'stop' | 'restart' | 'uninstall') {
    const trigger = document.activeElement instanceof HTMLElement ? document.activeElement : undefined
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
      // Disabling the trigger during the request dropped its focus.
      refocus.current = trigger
    } finally {
      setWorking(false)
    }
  }

  // Each accepted request moves focus once, after its section change commits.
  useLayoutEffect(() => {
    if (operationFocus && section === 'overview' && focusLost()) operationHeading.current?.focus()
  }, [operationFocus])

  useLayoutEffect(() => {
    const element = refocus.current
    if (working || !element) return
    refocus.current = undefined
    if (element.isConnected && !element.matches(':disabled') && focusLost()) element.focus()
  }, [working])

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
          if (value === 'configuration') showConfiguration()
          else setSection(value)
        }}>{label}</button>)}
      </div>
      {section === 'overview' && <>
        <DeploymentTrace instance={instance} operation={operation.data} operationStatus={operationStatus} host={host} stale={stale} />
        {operation.error && <Notice retry={operation.retry}>Could not load operation details. {operation.error}</Notice>}
        {operationID && <OperationPanel id={operationID} operation={operation.data} status={operationStatus}
          host={hostStatusUnavailable ? undefined : host} instanceId={id} headingRef={operationHeading} />}
        {historicalDetails.error && <Notice retry={historicalDetails.retry}>Could not load the configuration operation details. {historicalDetails.error}</Notice>}
        {failedRecovery && !removing && <div className="instance-footer">
          {historicalRecovery && <DetailLink href={operationHref(historicalRecovery.operationId, id)}>View failed configuration operation</DetailLink>}
          <button type="button" className="button" disabled={working} onClick={continueFailedConfiguration}>Continue editing failed configuration</button>
        </div>}
        {!!instance.services?.length && <InstanceServices services={instance.services} stale={stale} />}
        <div className="two-panels overview-panels">
          <Panel heading="Deployment">
            <dl className="key-values">
              <div><dt>Compose project</dt><dd className="mono">{instance.composeProject}</dd></div>
              {instance.source && <div><dt>Package source</dt><dd>
                <span>{instance.source.name}</span>
                {instance.source.repositoryUrl && <small>{instance.source.repositoryUrl}</small>}
                {instance.source.ref && <small>{instance.source.ref}</small>}
              </dd></div>}
              {instance.source?.commit && <div><dt>Git commit</dt><dd><code>{instance.source.commit}</code></dd></div>}
              <div><dt>Release</dt><dd className="mono">{instance.currentReleaseId || missing}</dd></div>
              <div><dt>Generation</dt><dd>{instance.deploymentGeneration}</dd></div>
              <InstancePorts ports={instance.ports ?? []} hostName={host?.name ?? instance.hostId} />
              <div><dt>Last update</dt><dd>{dateTime(instance.updatedAt)}</dd></div>
            </dl>
          </Panel>
          <InstanceResources path={path} stale={stale} />
        </div>
        {!removed && <div className="instance-footer">
          <button className="button danger" type="button" disabled={busy} onClick={() => { setActionError(undefined); setConfirmRemoval(true) }}><Trash2 size={15} /> Uninstall app</button>
        </div>}
        {removed && retained.error && <Notice retry={retained.retry}>{retained.error}</Notice>}
        {removed && !retained.error && retained.data?.some((source) => source.instanceId === instance.id) && <div className="instance-footer">
          <a className="button primary" href={`#/catalog?${new URLSearchParams({ reuseFrom: instance.id, host: instance.hostId, package: instance.packageId })}`}>Reinstall with retained data</a>
        </div>}
      </>}
      {keepConfigEditor && <div hidden={section !== 'configuration'}>
        <ConfigEditor key={configDraft?.recoveryId} instance={instance} disabled={busy || removing} working={working} setWorking={setWorking}
          heading={configHeading} draft={configDraft} setDraft={setConfigDraft} onDiscard={discardConfiguration}
          onSubmitStart={startConfigurationSubmission} refreshInstance={refreshInstance} instanceError={query.error} />
      </div>}
      {section === 'logs' && <Logs path={path} stale={stale} />}
      {section === 'terminal' && <ContainerTerminal path={path} />}
    </>}
    {recoveryToLoad && <Modal heading="Switch to failed configuration draft?" onClose={() => setRecoveryToLoad(undefined)}>
      <p className="dialog-copy">Loading the failed draft replaces your current unsaved edits.</p>
      <div className="form-actions">
        <button ref={keepEditsButton} type="button" className="button" onClick={() => {
          setRecoveryToLoad(undefined)
          showConfiguration(true)
        }}>Keep current edits</button>
        <button type="button" className="button primary" onClick={() => loadFailedDraft(recoveryToLoad)}>Load failed draft</button>
      </div>
    </Modal>}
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

function ConfigEditor({ instance, disabled, working, setWorking, heading, draft, setDraft, onDiscard, onSubmitStart, refreshInstance, instanceError }: {
  instance: Instance; disabled: boolean; working: boolean; setWorking: (working: boolean) => void;
  heading: RefObject<HTMLHeadingElement | null>; draft?: EditorDraft
  setDraft: (update: (prior?: EditorDraft) => EditorDraft) => void; onDiscard: () => void
  onSubmitStart: () => (accepted: Accepted, draft: ConfigDraft) => void
  refreshInstance: () => void; instanceError?: string
}) {
  const fields = instance.configFields ?? []
  const [error, setError] = useState<string>()
  const [rejectedRevision, setRejectedRevision] = useState<number>()
  const applyButton = useRef<HTMLButtonElement>(null)
  const refocus = useRef<'apply' | 'heading'>(undefined)
  const base = instance.config ?? {}
  // Preserve typed text such as "01" only for the revision being edited.
  // A refresh must carry forward semantic changes, not formatting differences.
  const inputs = draft?.input?.revision === instance.revision ? draft.input.values : draft?.config
  const patch = configPatch(draft?.config ?? {}, base, fields)
  const changed = Object.keys(patch).length > 0
  const revision = draft?.revision ?? instance.revision
  const stale = changed && instance.revision !== revision
  const waitingForRevision = instance.revision === rejectedRevision
  const canApply = changed && !disabled && !working && !stale && !waitingForRevision

  function update(name: string, value?: ConfigValue) {
    setError(undefined)
    setDraft((prior) => {
      const values = { ...(prior?.input?.revision === instance.revision ? prior.input.values : prior?.config) }
      if (value === undefined || value === base[name]) delete values[name]
      else values[name] = value
      const previousRevision = prior && Object.keys(configPatch(prior.config, base, fields)).length
        ? prior.revision : instance.revision
      return { ...prior, config: configPatch(values, base, fields), revision: previousRevision, input: { revision: instance.revision, values } }
    })
  }

  function keepEditsOnCurrentRevision() {
    setError(undefined)
    setDraft((prior) => ({ ...prior, config: patch, revision: instance.revision, input: undefined }))
    window.requestAnimationFrame(() => applyButton.current?.focus())
  }

  async function save() {
    if (!canApply) return
    const onQueued = onSubmitStart()
    setWorking(true)
    setError(undefined)
    try {
      const body = encodeConfigRequest({ config: patch, expectedRevision: revision }, fields)
      const accepted = await api<Accepted>(`/instances/${key(instance.id)}/config`, { method: 'PATCH', body })
      const config: Config = {}
      let reenterSecrets = false
      for (const field of fields) {
        const value = patch[field.key]
        if (value === undefined) continue
        if (isSecret(field)) reenterSecrets = true
        else config[field.key] = value
      }
      onQueued(accepted, { config, revision, reenterSecrets })
    } catch (failure) {
      if (failure instanceof APIError && failure.code === 'REVISION_CONFLICT') {
        setRejectedRevision(revision)
        refreshInstance()
        // Apply stays disabled until the edits are kept on the new revision.
        refocus.current = 'heading'
      } else {
        setError(failure instanceof Error ? failure.message : 'Configuration could not be queued.')
        refocus.current = 'apply'
      }
    } finally {
      setWorking(false)
    }
  }

  // The disabled button lost focus while the request ran.
  useLayoutEffect(() => {
    const target = refocus.current
    if (working || !target) return
    refocus.current = undefined
    if (focusLost()) (target === 'apply' ? applyButton : heading).current?.focus()
  }, [working, heading])

  return <section className="settings-region" aria-label="Application configuration">
    <div><h2 ref={heading} tabIndex={-1}>Deployment configuration</h2><p>Revision {instance.revision}</p>
      {draft?.reenterSecrets ? <Help>Re-enter any secret changes you want to apply.</Help>
        : (instance.configuredSecrets?.length ?? 0) > 0 && <Help>Enter a new value to replace a configured secret.</Help>}
    </div>
    <div className="settings-panel">
      {fields.length ? <Form onSubmit={save} error={error}>
        {waitingForRevision && !instanceError && <Loading label="Loading the latest configuration…" />}
        {stale && <Notice>Configuration was updated elsewhere. Compare your edits with the current values before keeping them.</Notice>}
        <fieldset disabled={disabled || working}>
          <legend className="sr-only">Configuration fields</legend>
          {!!instance.ports?.length && fields.some((field) => field.type === 'integer' && !field.immutable)
            && <PortsInUse hostId={instance.hostId} except={instance.id} />}
          {fields.map((field) => {
            const secret = isSecret(field)
            return <ConfigInput key={field.key} field={field} current={base[field.key]} value={inputs?.[field.key] ?? (secret ? undefined : base[field.key] ?? field.default)}
              onChange={(value) => update(field.key, value)}
              editing configured={instance.configuredSecrets?.includes(field.key)} showCurrent={stale && Object.hasOwn(patch, field.key)} />
          })}
        </fieldset>
        {disabled && <p className="inline-empty">Configuration is unavailable while an operation is pending or the application is removed.</p>}
        <div className="form-actions">
          {hasConfigDraft(draft) && <button type="button" className="button" disabled={working} onClick={() => { setError(undefined); onDiscard() }}>Discard changes</button>}
          {stale && <button type="button" className="button" disabled={disabled || working} onClick={keepEditsOnCurrentRevision}>Keep edits on revision {instance.revision}</button>}
          <button ref={applyButton} className="button primary" type="submit" disabled={!canApply} onKeyDown={(event) => {
            // A held Enter can repeat after focus moves here from Keep edits.
            if (event.key === 'Enter' && event.repeat) event.preventDefault()
          }}>{working ? 'Submitting…' : 'Apply configuration'}</button>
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

function queuedReason(host: Host) {
  if (host.connectionStatus === 'offline') {
    return !host.lastSeen && host.runtimeStatus === 'unknown'
      ? 'Waiting for the Agent to send its first heartbeat.'
      : 'The target Host is offline.'
  }
  if (host.connectionStatus === 'online' && host.runtimeStatus === 'not_ready') {
    return 'Docker is not ready on the target Host.'
  }
}

function OperationPanel({ id, operation, status, host, instanceId, headingRef }: {
  id: string; operation?: Operation; status?: string; host?: Host; instanceId?: string
  headingRef?: RefObject<HTMLHeadingElement | null>
}) {
  const events = useQuery<OperationEvent[] | null>(`/operations/${key(id)}/events`, terminalStatus(status) ? 0 : 1600)
  const history = events.data ?? []
  const visible = instanceId ? history.slice(-4) : history
  const failure = operation?.failure ?? history.at(-1)?.failure
  const reason = status === 'queued' && host ? queuedReason(host) : undefined
  const genericWait = status === 'queued' && !reason && !visible.some((event) => event.phase === 'queued' && event.message)
  return <Panel heading={instanceId ? 'Latest operation' : 'Operation events'} className="operation-panel" headingRef={headingRef}
    action={instanceId && <DetailLink href={operationHref(id, instanceId)}>View operation</DetailLink>}>
    {operation && <div className="operation-summary">
      <Activity size={16} /><strong>{title(operation.type)}</strong><Status value={status} />
      {operation.status === status && operation.phase && operation.phase !== status && <small>{title(operation.phase)}</small>}
    </div>}
    {reason && host && <p className="inline-empty" role="status">{reason} <a className="text-link" href={`#/hosts/${key(host.id)}`}>View target Host</a></p>}
    {genericWait && <p className="inline-empty">Waiting for the target agent.</p>}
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
    </ol> : status !== 'queued' && <p className="inline-empty">No operation events reported.</p>)}
    {instanceId && <div className="instance-footer"><DetailLink href={historyHref(instanceId)}>Operation history</DetailLink></div>}
  </Panel>
}

export function OperationPage({ id, hosts, hostStatusUnavailable, returnInstanceId, fromHistory }: {
  id: string; hosts: Host[]; hostStatusUnavailable: boolean; returnInstanceId?: string; fromHistory: boolean
}) {
  const query = useQuery<Operation>(`/operations/${key(id)}`, 1600, undefined, operationPolling)
  const operation = query.data
  const host = hosts.find((entry) => entry.id === operation?.hostId)
  const instanceId = operation?.instanceId ?? returnInstanceId
  return <>
    <Header heading={operation ? `${title(operation.type)} operation` : 'Operation'}
      back={fromHistory ? [historyHref(returnInstanceId), 'Operation history']
        : instanceId ? [`#/instances/${key(instanceId)}`, instanceId] : ['#/apps', 'Applications']} sub={<code>{id}</code>} />
    {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
    {!operation && !query.error && <Loading label="Loading operation…" />}
    {operation && <>
      <Panel heading="Execution">
        <dl className="key-values operation-details">
          <div><dt>Target host</dt><dd><a className="text-link" href={`#/hosts/${key(operation.hostId)}`}>{host?.name ?? operation.hostId}</a></dd></div>
          {fromHistory && <div><dt>Application</dt><dd><a className="text-link" href={`#/instances/${key(operation.instanceId)}`}>{operation.instanceId}</a></dd></div>}
          <div><dt>Deployment generation</dt><dd>{operation.deploymentGeneration}</dd></div>
          <div><dt>Queued</dt><dd>{dateTime(operation.createdAt)}</dd></div>
          <div><dt>Started</dt><dd>{dateTime(operation.startedAt)}</dd></div>
          <div><dt>Finished</dt><dd>{dateTime(operation.finishedAt)}</dd></div>
        </dl>
      </Panel>
      <OperationPanel id={id} operation={operation} status={operation.status} host={hostStatusUnavailable ? undefined : host} />
    </>}
  </>
}
