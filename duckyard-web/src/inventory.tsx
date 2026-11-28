import { Boxes, Package, Plus, Search, Server, Unplug } from 'lucide-react'
import { parse as parseJSON } from 'lossless-json'
import { useLayoutEffect, useMemo, useRef, useState } from 'react'
import { api, dateTime, hostPorts, key, missing, title, useQuery, write } from './api'
import type { Accepted, AppPackage, Enrollment, Host, Instance, RetainedData } from './api'
import { ConfigInput, DetailLink, Empty, Form, FormActions, Header, Help, Loading, Modal, Notice, Panel, PortsInUse, ResourceView, Status } from './components'
import { decodeConfigResponse, encodeConfigRequest } from './config'
import type { Config, ConfigValue } from './config'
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
  compose_version_unsupported: 'This host requires Docker Compose v2.',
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
        action={<a className="button primary" href="#/catalog"><Plus size={17} /> Install app</a>}
      />
      <div className="tabs" role="group" aria-label="Filter applications by state">
        {appStates.map(([value, label]) => (
          <button className={filter === value ? 'selected' : ''} key={value} type="button" onClick={() => setFilter(value)} aria-pressed={filter === value}>{label}</button>
        ))}
      </div>
      <div className="toolbar">
        <label className="search-field"><Search size={16} /><input placeholder="Find an application…" type="search" aria-label="Find an application" value={search} onChange={(event) => setSearch(event.target.value)} /></label>
        {query.data !== undefined && (term || filter !== 'all') && <span>{rows.length} {rows.length === 1 ? 'match' : 'matches'}</span>}
      </div>
      {filter === 'attention' && hostStatusUnavailable && (hostError
        ? <Notice retry={retryHosts}>Host status unavailable. Results may be incomplete.</Notice>
        : <Loading label="Checking host status…" />)}
      {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
      {query.data === undefined && !query.error && <Loading label="Loading applications…" />}
      {query.data !== undefined && (rows.length > 0 ? <InstanceTable apps={rows} hosts={hosts} /> : (
        <Empty icon={<Boxes size={26} strokeWidth={1.5} />} title={all.length ? 'No matching applications' : 'No applications installed'}>
          {all.length ? <button type="button" className="button" onClick={() => { setSearch(''); setFilter('all') }}>Clear filters</button>
            : <p>Choose a package from the Catalog and select a host.</p>}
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

export function CatalogPage({ hostQuery }: { hostQuery: HostQuery }) {
  const query = useQuery<AppPackage[] | null>('/apps', 0, decodeConfigResponse)
  const [selected, setSelected] = useState<AppPackage>()
  const [search, setSearch] = useState('')
  const apps = query.data ?? []
  const term = search.trim().toLowerCase()
  const visible = apps.filter(({ metadata, source }) => [metadata.name, metadata.id, metadata.category, metadata.description, sourceLabel(source)].some((value) => value?.toLowerCase().includes(term)))
  return (
    <>
      <Header heading="Catalog" action={<a className="button" href="#/catalog/marketplaces">Marketplaces</a>} />
      <div className="toolbar">
        <label className="search-field"><Search size={16} /><input type="search" aria-label="Find a package" placeholder="Find a package…" value={search} onChange={(event) => setSearch(event.target.value)} /></label>
        <span>{query.data !== undefined && `${visible.length} ${visible.length === 1 ? 'package' : 'packages'}`}</span>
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
      ) : <Empty icon={<Package size={26} strokeWidth={1.5} />} title={apps.length ? 'No matching packages' : 'No packages available'}>{apps.length
          ? <button className="button" onClick={() => setSearch('')}>Clear search</button>
          : <p>Add a Marketplace to browse its packages.</p>}</Empty>)}
      {selected && <InstallDialog app={selected} hostQuery={hostQuery} onClose={() => setSelected(undefined)} />}
    </>
  )
}

function InstallDialog({ app, hostQuery, onClose }: { app: AppPackage; hostQuery: HostQuery; onClose: () => void }) {
  const fields = app.spec.config ?? []
  const hosts = hostQuery.data ?? []
  const [instanceId, setInstanceID] = useState(() => app.metadata.id.replace(/-+/g, '-').replace(/-$/, ''))
  const [hostId, setHostId] = useState('')
  const [inheritDataFrom, setInheritDataFrom] = useState('')
  const [config, setConfig] = useState<Config>({})
  const [working, setWorking] = useState(false)
  const [error, setError] = useState<string>()
  const request = useRef<{ signature: string; token: string }>(undefined)
  const eligible = hosts.filter((host) => host.managementStatus === 'active')
  const host = hosts.find((entry) => entry.id === hostId)
  const retained = useQuery<RetainedData[]>(hostId ? `/hosts/${key(hostId)}/retained-data?packageId=${key(app.metadata.id)}` : '')

  function update(name: string, value?: ConfigValue) {
    setConfig((prior) => ({ ...prior, [name]: value }))
  }

  async function install() {
    if (retained.loading) return
    setWorking(true)
    setError(undefined)
    try {
      const body = encodeConfigRequest({
        sourceId: app.source.id, appId: app.metadata.id, version: app.metadata.version, instanceId, hostId, config,
        ...(inheritDataFrom ? { inheritDataFrom } : {}),
      }, fields)
      if (request.current?.signature !== body) request.current = { signature: body, token: crypto.randomUUID() }
      const accepted = await api<Accepted>('/instances', { method: 'POST', body, headers: { 'Idempotency-Key': request.current.token } })
      onClose()
      window.location.hash = `/instances/${key(accepted.instanceId)}`
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : 'Installation could not be queued.')
    } finally {
      setWorking(false)
    }
  }

  return (
    <Modal heading={`Install ${app.metadata.name}`} onClose={onClose} busy={working}>
      <Form onSubmit={install} error={error}>
        <p className="dialog-copy package-origin">{app.metadata.version} · {sourceLabel(app.source)}</p>
        <fieldset disabled={working}>
          <legend className="sr-only">Installation settings</legend>
          <div className="field">
            <label htmlFor="host-target">Target host</label>
            <select id="host-target" aria-describedby="host-port-hint" required value={hostId} onChange={(event) => {
              setHostId(event.target.value)
              setInheritDataFrom('')
              retained.retry()
            }}>
              <option value="">Select a host</option>
              {hosts.map((host) => <option value={host.id} key={host.id} disabled={host.managementStatus !== 'active'}>
                {hostName(host, hosts)} · {title(host.connectionStatus)} · {title(host.runtimeStatus)}
                {host.managementStatus !== 'active' ? ` · ${title(host.managementStatus)}` : ''}
              </option>)}
            </select>
            {host && (host.connectionStatus === 'offline' || host.runtimeStatus !== 'ready') && <small>Installation will wait until the agent and Docker are available.</small>}
            <PortsInUse hostId={hostId} id="host-port-hint" />
            {hostQuery.error && <Notice retry={hostQuery.retry}>{hostQuery.error}</Notice>}
            {hostQuery.data === undefined && !hostQuery.error && <Loading label="Loading hosts…" />}
            {hostQuery.data !== undefined && !hostQuery.error && !eligible.length && <small>No active hosts. {!working && <a className="text-link" href="#/hosts" onClick={onClose}>View hosts</a>}</small>}
          </div>
          <div className="field">
            <label htmlFor="instance-id">Instance ID</label>
            <input id="instance-id" required maxLength={63} pattern="[a-z0-9]+(?:-[a-z0-9]+)*" value={instanceId} onChange={(event) => setInstanceID(event.target.value)} aria-describedby="instance-rule" />
            <small id="instance-rule">Use lowercase letters and digits, with single hyphens between groups.</small>
          </div>
          {retained.loading && <Loading label="Checking for retained data…" />}
          {!retained.loading && retained.error && <Notice retry={retained.retry}>Could not load retained data. {retained.error}</Notice>}
          {!retained.loading && !retained.error && !!retained.data?.length && <div className="field">
            <label htmlFor="inherit-data">Reuse data</label>
            <select id="inherit-data" name="inheritDataFrom" value={inheritDataFrom} onChange={(event) => setInheritDataFrom(event.target.value)}
              aria-describedby={inheritDataFrom ? 'inherit-data-ownership' : undefined}>
              <option value="">Start with empty data</option>
              {retained.data.map((source) => <option key={source.instanceId} value={source.instanceId}>
                {source.instanceId} · {source.packageVersion}
              </option>)}
            </select>
            {inheritDataFrom && <small id="inherit-data-ownership">Queuing this installation assigns the data to the new instance, even if installation fails.</small>}
          </div>}
          {fields.length > 0 && <fieldset><legend>Configuration</legend>
            {fields.map((field) => <ConfigInput key={field.key} field={field} value={Object.hasOwn(config, field.key) ? config[field.key] : field.default}
              onChange={(value) => update(field.key, value)} />)}
          </fieldset>}
        </fieldset>
        <FormActions cancel={onClose} submit={inheritDataFrom ? 'Install and reuse data' : 'Install application'} working={working}
          disabled={retained.loading || !hostId || host?.managementStatus !== 'active'} />
      </Form>
    </Modal>
  )
}

export function HostsPage({ hosts, loaded, error, retry }: { hosts: Host[]; loaded: boolean; error?: string; retry: () => void }) {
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
      {enroll && <EnrollDialog onClose={() => setEnroll(false)} />}
    </>
  )
}

function EnrollDialog({ onClose }: { onClose: () => void }) {
  const [name, setName] = useState('')
  const [working, setWorking] = useState(false)
  const [error, setError] = useState<string>()
  const [result, setResult] = useState<Enrollment>()
  const [copyFeedback, setCopyFeedback] = useState<'copied' | 'unavailable'>()
  const tokenInput = useRef<HTMLInputElement>(null)

  useLayoutEffect(() => {
    if (result) tokenInput.current?.focus()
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
      <Help>Use this token with <code>duckyard-agent --enrollment-token</code> on {name.trim()}.</Help>
      {copyFeedback === 'unavailable' && <Notice>Clipboard unavailable. Select and copy the token from the field.</Notice>}
      <div className="form-actions">
        <span className="copy-status" role="status">{copyFeedback === 'copied' && 'Copied'}</span>
        <button className="button" type="button" onClick={onClose}>Done</button>
        <button className="button primary" type="button" onClick={copy}>Copy token</button>
      </div>
    </div> : <Form onSubmit={create} error={error}>
      <div className="field"><label htmlFor="host-name">Host name</label><input id="host-name" readOnly={working} required maxLength={128} value={name} onChange={(event) => setName(event.target.value)} /></div>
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
