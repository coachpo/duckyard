import { Boxes, Package, Plus, Search, Server, Unplug } from 'lucide-react'
import { parse as parseJSON } from 'lossless-json'
import { useLayoutEffect, useMemo, useRef, useState } from 'react'
import { api, APIError, dateTime, hostPorts, key, missing, title, useQuery, write } from './api'
import type { Accepted, AppPackage, Enrollment, Host, Instance, RetainedData } from './api'
import { ConfigInput, DetailLink, Empty, Form, FormActions, Header, Help, Loading, Modal, Notice, Panel, PortsInUse, ResourceView, Status } from './components'
import { decodeConfigResponse, encodeConfigRequest, isSecret } from './config'
import type { Config, ConfigField, ConfigValue } from './config'
import { sourceLabel } from './marketplaces'

const appStates = [
  ['all', 'All'],
  ['running', 'Running'],
  ['stopped', 'Stopped'],
  ['attention', 'Needs attention'],
] as const
type AppFilter = (typeof appStates)[number][0]
const runtimeHints: Record<string, string> = {
  docker_unavailable: 'The agent cannot reach Docker Engine.',
  compose_unavailable: 'Docker Compose is unavailable on this host.',
  compose_version_unsupported: 'This host requires Docker Compose v2 or v5.',
}

function hostName(host: Host, hosts: Host[]) {
  return hosts.some((other) => other.id !== host.id && other.name === host.name)
    ? `${host.name} · ${host.id.slice(-8)}`
    : host.name
}

function needsAttention(instance: Instance, host?: Host) {
  return instance.operationStatus === 'failed'
    || host?.connectionStatus.toLowerCase() === 'offline'
    || host?.runtimeStatus.toLowerCase().replace(/[-_\s]/g, '') === 'notready'
    || ['failed', 'error', 'missing', 'degraded'].includes(instance.observedState)
    || instance.health === 'unhealthy'
}

export function AppsPage({ hosts, hostStatusUnavailable, hostError, retryHosts }: {
  hosts: Host[]; hostStatusUnavailable: boolean; hostError?: string; retryHosts: () => void
}) {
  const query = useQuery<Instance[] | null>('/instances', 3500, decodeConfigResponse)
  const [search, setSearch] = useState('')
  const [filter, setFilter] = useState<AppFilter>('all')
  const hostById = useMemo(() => new Map(hosts.map((host) => [host.id, host])), [hosts])
  const all = query.data ?? []
  const needsFirstHost = !hostStatusUnavailable && hosts.length === 0
  const showHostStatus = hostStatusUnavailable && (filter === 'attention' || (query.data !== undefined && all.length === 0))
  const term = search.trim().toLowerCase()
  const rows = all.filter((app) => {
    const host = hostById.get(app.hostId)
    if (term && ![app.id, app.packageId, host?.name, app.hostId].some((value) => value?.toLowerCase().includes(term))) return false
    if (filter === 'all') return true
    if (filter === 'attention') return needsAttention(app, host)
    return app.observedState === filter
  })
  const placements = new Set(all.map((app) => app.hostId)).size
  return (
    <>
      <Header
        heading="Applications"
        sub={query.data !== undefined && all.length > 0 ? `${all.length} ${all.length === 1 ? 'application' : 'applications'} across ${placements} ${placements === 1 ? 'host' : 'hosts'}` : 'Manage applications across your hosts.'}
        action={needsFirstHost
          ? <a className="button primary" href="#/hosts?register=1"><Plus size={17} /> Register host</a>
          : hosts.length > 0 && <a className="button primary" href="#/catalog"><Plus size={17} /> Install app</a>}
      />
      <div className="tabs" role="group" aria-label="Filter applications by state">
        {appStates.map(([value, label]) => (
          <button className={filter === value ? 'selected' : ''} key={value} type="button" onClick={() => setFilter(value)} aria-pressed={filter === value}>{label}</button>
        ))}
      </div>
      <div className="toolbar">
        <label className="search-field"><Search size={16} /><input placeholder="Find an application…" type="search" aria-label="Find an application" value={search} onChange={(event) => setSearch(event.target.value)} /></label>
        {query.data !== undefined && (term || filter !== 'all') && <span>{rows.length} {rows.length === 1 ? 'match' : 'matches'}</span>}
        {!needsFirstHost && <DetailLink href="#/operations">Operation history</DetailLink>}
      </div>
      {showHostStatus && (hostError
        ? <Notice retry={retryHosts}>Host status unavailable.{filter === 'attention' && ' Results may be incomplete.'}</Notice>
        : <Loading label="Checking host status…" />)}
      {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
      {query.data === undefined && !query.error && <Loading label="Loading applications…" />}
      {query.data !== undefined && (rows.length > 0 ? <InstanceTable apps={rows} hosts={hosts} /> : (
        <Empty icon={<Boxes size={26} strokeWidth={1.5} />} title={all.length ? 'No matching applications' : 'No applications installed'}>
          {all.length ? <button type="button" className="button" onClick={() => { setSearch(''); setFilter('all') }}>Clear filters</button>
            : needsFirstHost ? <p>Register a Linux host before installing your first application.</p>
            : hosts.length > 0 && <p>Choose a package from the Catalog and select a host.</p>}
        </Empty>
      ))}
    </>
  )
}

export function InstanceTable({ apps, hosts }: { apps: Instance[]; hosts: Host[] }) {
  const hostById = new Map(hosts.map((host) => [host.id, host]))
  return (
    <div className="table-wrap">
      <table>
        <thead><tr><th>Application</th><th>Host</th><th>Desired</th><th>Observed</th><th>Health</th><th><span className="sr-only">Details</span></th></tr></thead>
        <tbody>
          {apps.map((app) => {
            const host = hostById.get(app.hostId)
            const hostNote = host?.connectionStatus === 'offline' ? 'Offline'
              : host?.runtimeStatus === 'not_ready' ? 'Docker not ready' : undefined
            const href = `#/instances/${key(app.id)}`
            return <tr key={app.id}>
              <th scope="row"><a className="row-title" href={href}><Boxes className="row-icon" size={17} /><span>{app.id}<small>{app.packageId} · {app.packageVersion}</small>{app.operationStatus === 'failed' && <small className="row-failure">Latest operation failed</small>}</span></a></th>
              <td data-label="Host"><a className="text-link" href={`#/hosts/${key(app.hostId)}`}>{host ? hostName(host, hosts) : app.hostId}</a>{hostNote && <small className="row-note">{hostNote}</small>}</td>
              <td data-label="Desired"><Status value={app.desiredState} /></td>
              <td data-label="Observed"><Status value={app.observedState} /></td>
              <td data-label="Health"><Status value={app.health} /></td>
              <td className="row-action"><DetailLink href={href} label={`Open ${app.id}`} /></td>
            </tr>
          })}
        </tbody>
      </table>
    </div>
  )
}

type HostQuery = ReturnType<typeof useQuery<Host[] | null>>
type CatalogQuery = ReturnType<typeof useQuery<AppPackage[] | null>>
type ReinstallSource = { instanceId: string; hostId: string; packageId: string }

export function CatalogPage({ hostQuery, reuse, sourceId }: { hostQuery: HostQuery; reuse?: ReinstallSource; sourceId?: string }) {
  const query = useQuery<AppPackage[] | null>('/apps', 0, decodeConfigResponse)
  const [selected, setSelected] = useState<AppPackage>()
  const [search, setSearch] = useState('')
  const apps = query.data ?? []
  const hosts = hostQuery.data ?? []
  const originalHost = hosts.find((host) => host.id === reuse?.hostId)
  const scoped = sourceId !== undefined
  const choices = reuse ? apps.filter(({ metadata }) => metadata.id === reuse.packageId)
    : scoped ? apps.filter(({ source }) => source.id === sourceId) : apps
  const marketplace = scoped ? choices[0]?.source : undefined
  const term = search.trim().toLowerCase()
  const visible = choices.filter(({ metadata, source }) => [metadata.name, metadata.id, metadata.category, metadata.description, sourceLabel(source)].some((value) => value?.toLowerCase().includes(term)))
  return (
    <>
      <Header heading={reuse ? 'Reinstall with retained data' : 'Catalog'}
        back={reuse || scoped ? ['#/catalog', 'All packages'] : undefined}
        sub={reuse ? <>Choose a package version to reuse data from <strong>{reuse.instanceId}</strong> on <strong>{originalHost ? hostName(originalHost, hosts) : reuse.hostId}</strong>.</>
          : marketplace && <>Packages from <strong>{marketplace.name}</strong></>}
        action={<a className="button" href="#/catalog/marketplaces">Marketplaces</a>} />
      <div className="toolbar">
        <label className="search-field"><Search size={16} /><input type="search" aria-label="Find a package" placeholder="Find a package…" value={search} onChange={(event) => setSearch(event.target.value)} /></label>
        <span role="status">{query.data !== undefined && `${visible.length} ${visible.length === 1 ? 'package' : 'packages'}`}</span>
      </div>
      {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
      {query.data === undefined && !query.error && <Loading label="Loading packages…" />}
      {query.data !== undefined && (visible.length ? (
        <div className="package-list">
          {visible.map((app) => <article className="package-row" key={`${app.source.id}/${app.metadata.id}@${app.metadata.version}`}>
            <Package className="row-icon" size={20} />
            <div>
              <h2>{app.metadata.name}</h2>
              {app.metadata.description && <p>{app.metadata.description}</p>}
              <small>{[app.metadata.category && title(app.metadata.category), app.metadata.version, app.spec.runtime.type === 'docker-compose' ? 'Docker Compose' : title(app.spec.runtime.type)].filter(Boolean).join(' · ')}</small>
              <small>{sourceLabel(app.source)}</small>
            </div>
            <button type="button" className="button" onClick={() => setSelected(app)}>Install<span className="sr-only"> {app.metadata.name} {app.metadata.version} from {sourceLabel(app.source)}</span></button>
          </article>)}
        </div>
      ) : <Empty icon={<Package size={26} strokeWidth={1.5} />} title={choices.length ? 'No matching packages' : scoped ? 'No packages from this Marketplace' : 'No packages available'}>{choices.length
          ? <button type="button" className="button" onClick={() => setSearch('')}>Clear search</button>
          : !scoped && <p>{reuse ? 'No versions of this package are available in the Catalog.' : 'Add a Marketplace to browse its packages.'}</p>}</Empty>)}
      {selected && <InstallDialog initialApp={selected} catalog={query} hostQuery={hostQuery} reuse={reuse} onClose={() => setSelected(undefined)} />}
    </>
  )
}

function reviewConfig(config: Config, previous: ConfigField[], current: ConfigField[]) {
  const previousTypes = new Map(previous.map((field) => [field.key, field.type]))
  const draft: Config = {}
  for (const field of current) {
    const value = config[field.key]
    if (previousTypes.get(field.key) !== field.type || isSecret(field) || value === undefined) continue
    if (field.type === 'enum' && (typeof value !== 'string' || !field.options?.includes(value))) continue
    if (field.required && value === '' && field.type !== 'enum') continue
    draft[field.key] = value
  }
  return draft
}

function reusedInstanceId(source: string) {
  const match = /^(.+)-reused(?:-([0-9]+))?$/.exec(source)
  const next = match ? `-reused-${BigInt(match[2] ?? 1) + 1n}` : '-reused'
  const suffix = next.length < 63 ? next : '-reused'
  return (match?.[1] ?? source).slice(0, 63 - suffix.length).replace(/-$/, '') + suffix
}

function InstallDialog({ initialApp, catalog, hostQuery, reuse, onClose }: {
  initialApp: AppPackage; catalog: CatalogQuery; hostQuery: HostQuery; reuse?: ReinstallSource; onClose: () => void
}) {
  const [app, setApp] = useState(initialApp)
  const fields = app.spec.config ?? []
  const hosts = hostQuery.data ?? []
  const [customId, setCustomId] = useState<string>()
  const [rejectedId, setRejectedId] = useState<string>()
  const idInput = useRef<HTMLInputElement>(null)
  const [hostId, setHostId] = useState(reuse?.hostId ?? '')
  const [inheritDataFrom, setInheritDataFrom] = useState('')
  const [config, setConfig] = useState<Config>({})
  const [working, setWorking] = useState(false)
  const [error, setError] = useState<string>()
  const [claimError, setClaimError] = useState<string>()
  const [review, setReview] = useState<'current' | 'stale' | 'reviewed' | 'secrets-cleared'>('current')
  const [submission, setSubmission] = useState<{ body: string; token: string; unconfirmed: boolean }>()
  const packageOrigin = useRef<HTMLParagraphElement>(null)
  const host = hosts.find((entry) => entry.id === hostId)
  const hostOptions = reuse ? hosts.filter((entry) => entry.id === hostId) : hosts
  const hostsLoaded = hostQuery.data !== undefined && !hostQuery.error
  const noActiveHosts = hostsLoaded && !hosts.some((entry) => entry.managementStatus === 'active')
  const supportsReuse = host?.dataInheritanceSupported === true
  // Without the capability, retained data is only looked up to explain why it cannot be chosen.
  const lookupRetained = Boolean(host) && (supportsReuse || !reuse)
  const retained = useQuery<RetainedData[]>(lookupRetained ? `/hosts/${key(hostId)}/retained-data?packageId=${key(app.metadata.id)}` : '')
  const checkingRetained = supportsReuse && retained.loading
  const retainedSources = retained.loading || retained.error || !supportsReuse ? [] : retained.data ?? []
  const unusableRetained = !supportsReuse && !retained.loading && !retained.error && Boolean(retained.data?.length)
  const requestedSource = reuse?.instanceId ?? inheritDataFrom
  const defaultId = app.metadata.id.replace(/-+/g, '-').replace(/-$/, '')
  const instanceId = customId ?? (reuse || requestedSource === defaultId ? reusedInstanceId(requestedSource) : defaultId)
  const showIdError = instanceId === rejectedId
  const body = useMemo(() => {
    try {
      return encodeConfigRequest({
        sourceId: app.source.id, appId: app.metadata.id, version: app.metadata.version, instanceId, hostId, config,
        expectedSourceCommit: app.source.commit,
        ...(requestedSource ? { inheritDataFrom: requestedSource } : {}),
      }, app.spec.config ?? [])
    } catch (failure) {
      return failure instanceof Error ? failure : new Error('Check the configuration values.')
    }
  }, [app, instanceId, hostId, config, requestedSource])
  // An exact replay can retrieve a queued operation even after a later
  // heartbeat no longer advertises the capability needed for a new install.
  const previous = submission?.body === body ? submission : undefined
  const startupBlocked = !previous?.unconfirmed && host?.managementStatus === 'active' && app.requiresManagedStartup && !host.managedStartupSupported
  const availableSources = retainedSources.filter(({ instanceId }) =>
    (!reuse || instanceId === reuse.instanceId) && (!claimError || instanceId !== requestedSource))
  const sourceSelected = availableSources.some((source) => source.instanceId === requestedSource)
  const reuseBlocked = Boolean(requestedSource && !sourceSelected && !previous?.unconfirmed)
  const reuseError = claimError ?? (reuseBlocked && supportsReuse && !retained.loading && !retained.error
    ? 'The selected retained data is no longer available on this host.' : undefined)
  const snapshotChanged = review === 'stale'
  const canInstall = !snapshotChanged && (previous?.unconfirmed ||
    (!checkingRetained && host?.managementStatus === 'active' && !startupBlocked && !reuseBlocked))
  const refreshedApp = snapshotChanged && !catalog.loading && !catalog.error && catalog.data?.find((candidate) =>
    candidate.source.id === app.source.id && candidate.metadata.id === app.metadata.id && candidate.metadata.version === app.metadata.version)

  function update(name: string, value?: ConfigValue) {
    setConfig((prior) => ({ ...prior, [name]: value }))
  }

  function chooseData(sourceId: string) {
    setInheritDataFrom(sourceId)
    setClaimError(undefined)
  }

  function reviewPackage(updated: AppPackage) {
    const changed = app.source.commit !== updated.source.commit
    if (changed) {
      setConfig((prior) => reviewConfig(prior, fields, updated.spec.config ?? []))
    }
    setApp(updated)
    setReview(changed && fields.some((field) => isSecret(field) && config[field.key] !== undefined) ? 'secrets-cleared' : 'reviewed')
    window.requestAnimationFrame(() => packageOrigin.current?.focus())
  }

  async function install() {
    if (working || !canInstall) return
    if (showIdError || (!previous?.unconfirmed && retained.data?.some((source) => source.instanceId === instanceId))) {
      setRejectedId(instanceId)
      idInput.current?.focus()
      return
    }
    if (body instanceof Error) {
      setError(body.message)
      return
    }
    setWorking(true)
    setError(undefined)
    const token = previous?.token ?? crypto.randomUUID()
    try {
      const accepted = await api<Accepted>('/instances', { method: 'POST', body, headers: { 'Idempotency-Key': token } })
      onClose()
      window.location.hash = `/instances/${key(accepted.instanceId)}`
    } catch (failure) {
      if (app.source.commit && failure instanceof APIError && (failure.code === 'CATALOG_SNAPSHOT_CHANGED' || failure.code === 'APP_NOT_FOUND')) {
        setSubmission(undefined)
        setReview('stale')
        catalog.retry()
      } else {
        setSubmission({ body, token, unconfirmed: !(failure instanceof APIError) || failure.status >= 500 })
        if (failure instanceof APIError && failure.code === 'INHERIT_SOURCE_CLAIMED') {
          setClaimError(failure.message)
          retained.retry()
        } else {
          setError(failure instanceof Error ? failure.message : 'Installation could not be queued.')
        }
      }
    } finally {
      setWorking(false)
    }
  }

  return (
    <Modal heading={`Install ${app.metadata.name}`} onClose={onClose} busy={working}>
      <Form onSubmit={install} error={error}>
        <p className="dialog-copy package-origin" ref={packageOrigin} tabIndex={-1}>{app.metadata.version} · {sourceLabel(app.source)}</p>
        {snapshotChanged && <>
          <Notice>The Catalog changed while this form was open.</Notice>
          {catalog.loading ? <Loading label="Reloading the Catalog…" /> : catalog.error
            ? <Notice retry={catalog.retry}>{catalog.error}</Notice>
            : refreshedApp ? <button type="button" className="button" onClick={() => reviewPackage(refreshedApp)}>Review updated package</button>
              : <Notice>This version is no longer available from the selected source. Close this form and choose another package.</Notice>}
        </>}
        {(review === 'reviewed' || review === 'secrets-cleared') && <p className="dialog-copy" role="status">
          Review the updated configuration before installing.{review === 'secrets-cleared' && ' Re-enter any secrets you still want to use.'}
        </p>}
        <fieldset disabled={working || snapshotChanged}>
          <legend className="sr-only">Installation settings</legend>
          <div className="field">
            <label htmlFor="host-target">Target host</label>
            <select id="host-target" name="hostId" aria-describedby={startupBlocked ? 'startup-requirement host-port-hint' : 'host-port-hint'}
              required disabled={Boolean(reuse)} value={hostId} onChange={(event) => {
                setHostId(event.target.value)
                chooseData('')
                retained.retry()
              }}>
              <option value="">Select a host</option>
              {hostOptions.map((host) => <option value={host.id} key={host.id} disabled={host.managementStatus !== 'active'}>
                {hostName(host, hosts)} · {title(host.connectionStatus)} · {title(host.runtimeStatus)}
                {host.managementStatus !== 'active' ? ` · ${title(host.managementStatus)}` : ''}
              </option>)}
            </select>
            {startupBlocked ? <small id="startup-requirement" role="status">This package requires managed startup. Check the Agent version and wait for the host to report support.</small>
              : hostsLoaded && host?.managementStatus === 'active' && (host.connectionStatus === 'offline' || host.runtimeStatus !== 'ready') && <small>Installation will wait until the agent and Docker are available.</small>}
            <PortsInUse hostId={host?.id ?? ''} id="host-port-hint" />
            {hostQuery.error && <Notice retry={hostQuery.retry}>{hostQuery.error}</Notice>}
            {hostQuery.data === undefined && !hostQuery.error && <Loading label="Loading hosts…" />}
            {reuse && hostsLoaded && !host && <small>The original host is no longer registered.</small>}
            {reuse && hostsLoaded && host && host.managementStatus !== 'active' && <small>The original host is in maintenance. <a className="text-link" href={`#/hosts/${key(host.id)}`} onClick={onClose}>View host</a></small>}
            {!reuse && noActiveHosts && (hosts.length
              ? <small>No active hosts. {!working && <a className="text-link" href="#/hosts" onClick={onClose}>View hosts</a>}</small>
              : <small>No hosts registered. {!working && <a className="text-link" href="#/hosts?register=1" onClick={onClose}>Register host</a>}</small>)}
            {!previous?.unconfirmed && hostsLoaded && host?.managementStatus === 'active' && !supportsReuse && (reuse || unusableRetained) && <small>This host cannot reuse data. Update its agent or check the agent logs for why it cannot move data.</small>}
          </div>
          <div className="field">
            <label htmlFor="instance-id">Instance ID</label>
            <small id="instance-rule">Use lowercase letters and digits, with single hyphens between groups.</small>
            <input ref={idInput} id="instance-id" name="instanceId" required maxLength={63} pattern="[a-z0-9]+(?:-[a-z0-9]+)*"
              autoCapitalize="none" autoCorrect="off" spellCheck={false} value={instanceId} onChange={(event) => setCustomId(event.target.value)}
              aria-invalid={showIdError} aria-describedby={showIdError ? 'instance-rule instance-id-error' : 'instance-rule'} />
            {showIdError && <Notice><span id="instance-id-error">Choose a new instance ID. This ID belongs to an uninstalled application.</span></Notice>}
          </div>
          {reuseError && <Notice><span id="inherit-data-error">{reuseError}</span></Notice>}
          {checkingRetained && <Loading label="Checking for retained data…" />}
          {supportsReuse && !retained.loading && retained.error && <Notice retry={retained.retry}>Could not load retained data. {retained.error}</Notice>}
          {reuseBlocked && !reuse && !retained.loading && !availableSources.length
            && <button type="button" className="button" onClick={() => chooseData('')}>Start with empty data</button>}
          {(availableSources.length > 0 || (previous?.unconfirmed && requestedSource)) && <div className="field">
            <label htmlFor="inherit-data">Reuse data</label>
            <select id="inherit-data" name="inheritDataFrom" value={requestedSource} disabled={Boolean(reuse)} onChange={(event) => chooseData(event.target.value)}
              aria-invalid={reuseError ? true : undefined}
              aria-describedby={reuseError ? 'inherit-data-error' : sourceSelected ? 'inherit-data-ownership' : undefined}>
              {reuseBlocked && <option value={requestedSource} disabled>{requestedSource} · Unavailable</option>}
              {previous?.unconfirmed && requestedSource && !sourceSelected && <option value={requestedSource}>{requestedSource} · Awaiting confirmation</option>}
              {!reuse && <option value="">Start with empty data</option>}
              {availableSources.map((source) => <option key={source.instanceId} value={source.instanceId}>
                {source.instanceId} · {source.packageVersion}
              </option>)}
            </select>
            {sourceSelected && <small id="inherit-data-ownership">Queuing this installation assigns the data to the new instance, even if installation fails.</small>}
          </div>}
          {fields.length > 0 && <fieldset><legend>Configuration</legend>
            {fields.map((field) => <ConfigInput key={`${field.key}/${field.type}`} field={field} value={Object.hasOwn(config, field.key) ? config[field.key] : field.default}
              onChange={(value) => update(field.key, value)} />)}
          </fieldset>}
        </fieldset>
        <FormActions cancel={onClose} submit={requestedSource ? 'Install and reuse data' : 'Install application'} working={working} disabled={!canInstall} />
      </Form>
    </Modal>
  )
}

export function HostsPage({ hosts, loaded, error, retry, startRegistration }: {
  hosts: Host[]; loaded: boolean; error?: string; retry: () => void; startRegistration?: boolean
}) {
  const [enroll, setEnroll] = useState(false)
  return (
    <>
      <Header heading="Hosts" sub={loaded && hosts.length ? `${hosts.filter((host) => host.connectionStatus === 'online').length} of ${hosts.length} online` : 'Agent connections, Docker readiness, and host resources.'}
        action={<button type="button" className="button primary" onClick={() => setEnroll(true)}><Plus size={17} /> Register host</button>} />
      {error && <Notice retry={retry}>{error}</Notice>}
      {!loaded && !error && <Loading label="Loading hosts…" />}
      {loaded && (hosts.length ? <div className="table-wrap">
        <table>
          <thead><tr><th>Host</th><th>Agent</th><th>Docker</th><th>Management</th><th>Last seen</th><th><span className="sr-only">Details</span></th></tr></thead>
          <tbody>
            {hosts.map((host) => <tr key={host.id}>
              <th scope="row"><a className="row-title" href={`#/hosts/${key(host.id)}`}><Server className="row-icon" size={17} /><span>{hostName(host, hosts)}<small>{[host.os, host.architecture].filter(Boolean).join(' / ') || host.id}</small></span></a></th>
              <td data-label="Agent"><Status value={host.connectionStatus} /></td>
              <td data-label="Docker"><Status value={host.runtimeStatus} /></td>
              <td data-label="Management"><Status value={host.managementStatus} /></td>
              <td data-label="Last seen">{dateTime(host.lastSeen)}</td>
              <td className="row-action"><DetailLink href={`#/hosts/${key(host.id)}`} label={`Open ${hostName(host, hosts)}`} /></td>
            </tr>)}
          </tbody>
        </table>
      </div> : <Empty title="No hosts registered" icon={<Unplug size={26} strokeWidth={1.5} />}><p>Generate a one-time token to connect your first Linux agent.</p></Empty>)}
      {(enroll || startRegistration) && <EnrollDialog onClose={() => {
        setEnroll(false)
        if (startRegistration) window.location.replace('#/hosts')
      }} />}
    </>
  )
}

const enrollmentCommand = String.raw`./duckyard-agent \
  --server https://duckyard.example:8443 \
  --ca ./ca.crt \
  --state-dir ./duckyard-agent-state \
  --enrollment-token-file ./enrollment-token`

function EnrollDialog({ onClose }: { onClose: () => void }) {
  const [name, setName] = useState('')
  const [working, setWorking] = useState(false)
  const [error, setError] = useState<string>()
  const [result, setResult] = useState<Enrollment>()
  const [copyFeedback, setCopyFeedback] = useState<'copied' | 'unavailable'>()
  const nameInput = useRef<HTMLInputElement>(null)
  const tokenInput = useRef<HTMLInputElement>(null)

  useLayoutEffect(() => {
    (result ? tokenInput : nameInput).current?.focus()
  }, [result])

  async function create() {
    setWorking(true)
    setError(undefined)
    try {
      setResult(await write<Enrollment>('/hosts/enrollment-tokens', 'POST', { name: name.trim() }))
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : 'A token could not be created.')
    } finally {
      setWorking(false)
    }
  }

  async function copy() {
    if (!result) return
    setCopyFeedback(undefined)
    try {
      await navigator.clipboard.writeText(result.token)
      setCopyFeedback('copied')
    } catch {
      setCopyFeedback('unavailable')
    }
  }

  return <Modal heading="Register host" onClose={onClose} busy={working}>
    {result ? <div className="form-grid">
      <div className="field"><label htmlFor="enrollment-token">One-time enrollment token</label><input ref={tokenInput} id="enrollment-token" className="mono" readOnly value={result.token} onFocus={(event) => event.target.select()} aria-describedby="token-expiry" /><small id="token-expiry">Expires {dateTime(result.expiresAt)}.</small></div>
      <div className="field">
        <label htmlFor="enrollment-command">Agent startup command</label>
        <textarea id="enrollment-command" className="mono" rows={5} readOnly value={enrollmentCommand}
          aria-describedby="enrollment-guide" onFocus={(event) => event.target.select()} />
        <small id="enrollment-guide">Run the Linux Agent on {name.trim()} using a Server HTTPS address this host can reach. Use the CA that verifies that address. For the built-in Server certificate, copy <code>ca.crt</code> from the Server. Save the token in <code>enrollment-token</code> with mode <code>0600</code>.</small>
      </div>
      <Help>In Hosts, wait for the Agent to show Online and Docker to show Ready before installing an app.</Help>
      {copyFeedback === 'unavailable' && <Notice>Clipboard unavailable. Select and copy the token from the field.</Notice>}
      <div className="form-actions">
        <span className="copy-status" role="status">{copyFeedback === 'copied' && 'Copied'}</span>
        <button className="button" type="button" onClick={onClose}>Done</button>
        <button className="button primary" type="button" onClick={copy}>Copy token</button>
      </div>
    </div> : <Form onSubmit={create} error={error}>
      <div className="field"><label htmlFor="host-name">Host name</label><input ref={nameInput} id="host-name" readOnly={working} required maxLength={128} value={name} onChange={(event) => setName(event.target.value)} /></div>
      <FormActions cancel={onClose} submit="Generate token" working={working} disabled={!name.trim()} />
    </Form>}
  </Modal>
}

export function HostPage({ id }: { id: string }) {
  const path = `/hosts/${key(id)}`
  const query = useQuery<Host>(path, 3500)
  const apps = useQuery<Instance[] | null>(`${path}/instances`, 3500, decodeConfigResponse)
  const [editing, setEditing] = useState(false)
  const host = query.data
  return <>
    <Header heading={host?.name ?? 'Host'} back={['#/hosts', 'Hosts']} sub={host ? [host.os, host.architecture].filter(Boolean).join(' / ') : undefined}
      action={host && <button className="button" type="button" onClick={() => setEditing(true)}>Edit host</button>} />
    {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
    {!host && !query.error && <Loading label="Loading host…" />}
    {host && <>
      <div className="two-panels">
        <Panel heading="Host status">
          <dl className="key-values">
            <div><dt>Host ID</dt><dd className="mono">{host.id}</dd></div>
            <div><dt>Agent connection</dt><dd><Status value={host.connectionStatus} /></dd></div>
            <div><dt>Docker runtime</dt><dd><Status value={host.runtimeStatus} /></dd></div>
            <div><dt>Management</dt><dd><Status value={host.managementStatus} /></dd></div>
            <div><dt>Last heartbeat</dt><dd>{dateTime(host.lastSeen)}</dd></div>
            <div><dt>Agent version</dt><dd>{host.agentVersion || missing}</dd></div>
          </dl>
          {host.runtimeDetail && <p className="runtime-detail">{runtimeHints[host.runtimeDetail] ?? title(host.runtimeDetail)}</p>}
        </Panel>
        <Panel heading="Host resources">
          <ResourceView resources={host.resources ?? {}} host />
          {host.connectionStatus === 'offline' && <p className="inline-empty">Last reported by the agent.</p>}
          {host.labels && Object.keys(host.labels).length > 0 && <dl className="key-values host-labels">
            {Object.entries(host.labels).map(([name, value]) => <div key={name}><dt>{name}</dt><dd>{value}</dd></div>)}
          </dl>}
        </Panel>
      </div>
      <Panel heading="Applications on this host" className="panel-table">
        {apps.error && <Notice retry={apps.retry}>{apps.error}</Notice>}
        {apps.data === undefined && !apps.error && <Loading label="Loading applications…" />}
        {apps.data !== undefined && (apps.data?.length ? <InstanceTable apps={apps.data} hosts={[host]} /> : <p className="inline-empty">No applications are assigned to this host.</p>)}
      </Panel>
      {!!apps.data?.length && <HostPorts apps={apps.data} />}
      {editing && <HostEditDialog host={host} onClose={() => setEditing(false)} onSaved={() => { setEditing(false); query.retry() }} />}
    </>}
  </>
}

function HostPorts({ apps }: { apps: Instance[] }) {
  const ports = hostPorts(apps)
  if (!ports.length) return null
  return <Panel heading="Published ports" className="panel-table">
    <div className="table-wrap">
      <table>
        <thead><tr><th>Port</th><th>Address</th><th>Application</th><th>Target</th></tr></thead>
        <tbody>
          {ports.map((port) => <tr key={`${port.instance}/${port.service}/${port.published}/${port.protocol}`}>
            <th scope="row" className="mono">{port.published}/{port.protocol}</th>
            <td data-label="Address" className="mono">{port.host}</td>
            <td data-label="Application"><a className="text-link" href={`#/instances/${key(port.instance)}`}>{port.instance}</a></td>
            <td data-label="Target" className="mono">{port.service}:{port.target}</td>
          </tr>)}
        </tbody>
      </table>
    </div>
  </Panel>
}

function HostEditDialog({ host, onClose, onSaved }: { host: Host; onClose: () => void; onSaved: () => void }) {
  const [initial] = useState(() => ({
    management: host.managementStatus,
    labels: host.labels ?? {},
  }))
  const [managementStatus, setManagement] = useState(initial.management)
  const initialText = JSON.stringify(initial.labels, null, 2)
  const [labels, setLabels] = useState(initialText)
  const [working, setWorking] = useState(false)
  const [error, setError] = useState<string>()
  const parsed = labels === initialText ? initial.labels : parseLabels(labels)
  const labelsChanged = !parsed || Object.keys(parsed).length !== Object.keys(initial.labels).length
    || Object.entries(parsed).some(([key, value]) => initial.labels[key] !== value)
  const changed = managementStatus !== initial.management || labelsChanged

  async function save() {
    setError(undefined)
    const patch: Partial<Pick<Host, 'managementStatus' | 'labels'>> = {}
    if (managementStatus !== initial.management) patch.managementStatus = managementStatus
    if (!parsed) {
      setError('Enter a JSON object with string values and no conflicting keys.')
      return
    }
    if (labelsChanged) patch.labels = parsed
    setWorking(true)
    try {
      await write<Host>(`/hosts/${key(host.id)}`, 'PATCH', patch)
      onSaved()
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : 'Host settings could not be saved.')
    } finally {
      setWorking(false)
    }
  }

  return <Modal heading={`Edit ${host.name}`} onClose={onClose} busy={working}>
    <Form onSubmit={save} error={error}>
      <div className="field"><label htmlFor="host-management">Management state</label><select id="host-management" disabled={working} value={managementStatus} onChange={(event) => setManagement(event.target.value)} aria-describedby="management-guide">
        <option value="active">Active</option><option value="maintenance">Maintenance</option>
      </select><small id="management-guide">Maintenance blocks new installs on this host.</small></div>
      <div className="field"><label htmlFor="host-labels">Labels</label><textarea id="host-labels" className="mono" readOnly={working} rows={4} value={labels} onChange={(event) => setLabels(event.target.value)} aria-describedby="labels-guide" /><small id="labels-guide">A JSON object with string values.</small></div>
      <FormActions cancel={onClose} submit="Save host" working={working} disabled={!changed} />
    </Form>
  </Modal>
}

function parseLabels(text: string): Record<string, string> | undefined {
  try {
    const value = parseJSON(text)
    if (value && typeof value === 'object' && !Array.isArray(value)
      && Object.values(value).every((label) => typeof label === 'string')) {
      return value as Record<string, string>
    }
  } catch {
    return undefined
  }
}
