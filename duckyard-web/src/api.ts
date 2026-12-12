import { useCallback, useEffect, useRef, useState } from 'react'
import type { Config, ConfigField } from './config'

export interface PackageSource {
  id: string
  name: string
  repositoryUrl?: string
  ref?: string
  commit?: string
}

export interface Marketplace extends PackageSource {
  repositoryUrl: string
  commit: string
  syncedAt: string
  syncError?: string
  syncRevision: number
}

export interface AppPackage {
  source: PackageSource
  requiresManagedStartup: boolean
  apiVersion: string
  kind: 'App'
  metadata: {
    id: string
    version: string
    name: string
    description?: string
    category?: string
  }
  spec: {
    config?: ConfigField[] | null
    runtime: { type: string; file: string }
  }
}

export interface Resources {
  cpuCores?: number
  cpuPercent?: number
  memoryTotal?: number
  memoryUsed?: number
  diskTotal?: number
  diskAvailable?: number
}

export interface Host {
  id: string
  name: string
  connectionStatus: string
  runtimeStatus: string
  managementStatus: string
  runtimeDetail?: string
  managedStartupSupported?: boolean
  dataInheritanceSupported?: boolean
  lastSeen?: string
  agentVersion?: string
  architecture?: string
  os?: string
  resources: Resources
  labels: Record<string, string> | null
}

export interface Instance {
  id: string
  source?: PackageSource
  packageId: string
  packageVersion: string
  hostId: string
  deploymentId: string
  composeProject: string
  deploymentGeneration: number
  desiredState: string
  observedState: string
  health: string
  services?: ServiceReport[]
  currentReleaseId: string
  revision: number
  config: Config | null
  configFields: ConfigField[] | null
  configuredSecrets: string[] | null
  operationId?: string
  operationStatus?: string
  ports?: PublishedPort[]
  pendingPorts?: PublishedPort[]
  updatedAt: string
}

export interface PublishedPort {
  service: string
  host: string
  published: number
  target: number
  protocol: string
}

export function hostPorts(apps: Instance[], includePending = false) {
  return apps.flatMap((app) => {
    const current = app.ports ?? []
    const ports = includePending ? current.concat(app.pendingPorts ?? []) : current
    return ports.map((port) => ({ ...port, instance: app.id }))
  }).sort((a, b) => a.published - b.published || a.protocol.localeCompare(b.protocol))
}

export interface ServiceReport {
  service: string
  init?: boolean
  state: string
  health?: string
  exitCode?: number
}

interface OperationFailure {
  service: string
  phase: string
  reason: string
  exitCode?: number
  diagnostic?: string
}

export interface Operation {
  id: string
  type: string
  instanceId: string
  hostId: string
  deploymentGeneration: number
  status: string
  phase: string
  errorCode?: string
  error?: string
  failure?: OperationFailure
  createdAt: string
  startedAt?: string
  finishedAt?: string
}

export interface OperationEvent {
  deploymentGeneration: number
  phase: string
  message?: string
  failure?: OperationFailure
  at: string
}

export interface LogLine {
  service: string
  line: string
}

export interface Accepted {
  operationId: string
  instanceId: string
  status: string
}

export interface RetainedData {
  instanceId: string
  deploymentId: string
  packageVersion: string
  updatedAt: string
}

export interface Enrollment {
  token: string
  expiresAt: string
}

export class APIError extends Error {
  constructor(readonly status: number, readonly code: string | undefined, message: string, readonly marketplace?: Marketplace) {
    super(message)
    this.name = 'APIError'
  }
}

type ResponseDecoder = (text: string) => unknown
let sessionRevision = 0

export async function api<T>(path: string, options: RequestInit = {}, decode?: ResponseDecoder): Promise<T> {
  const requestSession = sessionRevision
  const headers = new Headers(options.headers)
  headers.set('Accept', 'application/json')
  if (options.body) headers.set('Content-Type', 'application/json')

  const response = await fetch(`/api/v1${path}`, {
    ...options,
    headers,
    credentials: 'same-origin',
    cache: 'no-store',
  })
  if (!response.ok) {
    const body: unknown = await response.json().catch(() => undefined)
    const problem: { code?: string; detail?: string; title?: string; marketplace?: Marketplace } =
      body && typeof body === 'object' ? body : {}
    if (response.status === 401 && path !== '/session'
      && requestSession === sessionRevision && !options.signal?.aborted) {
      window.dispatchEvent(new Event('duckyard:sign-in-required'))
    }
    // A proxy's own error page carries no problem details, and HTTP/2 has no status text.
    const message = problem.detail || problem.title || `The request failed with HTTP ${response.status}.`
    throw new APIError(response.status, problem.code, message, problem.marketplace)
  }
  // A reply to a request sent with the previous session cannot invalidate a new sign-in.
  if (path === '/session' && options.method === 'POST') sessionRevision++
  if (response.status === 204 || response.headers.get('content-length') === '0') return undefined as T
  return decode ? decode(await response.text()) as T : response.json()
}

export function write<T>(path: string, method: 'POST' | 'PATCH' | 'DELETE', body?: unknown, headers?: HeadersInit) {
  return api<T>(path, { method, body: body === undefined ? undefined : JSON.stringify(body), headers })
}

interface QueryState<T> {
  path: string
  request?: number
  data?: T
  error?: string
}

interface QueryOptions<T> {
  pollWhile?: (data: T) => boolean
}

export function useQuery<T>(path: string, interval = 0, decode?: ResponseDecoder, { pollWhile }: QueryOptions<T> = {}) {
  const [request, setRequest] = useState(0)
  const [state, setState] = useState<QueryState<T>>({ path })
  const active = useRef<AbortController>(undefined)
  const retry = useCallback(() => {
    active.current?.abort()
    setRequest((value) => value + 1)
  }, [])
  // Keep the confirmed write visible if re-reading the collection fails.
  const refreshAfterWrite = useCallback((update: (data?: T) => T) => {
    retry()
    setState((prior) => ({ path, data: update(prior.path === path ? prior.data : undefined) }))
  }, [path, retry])
  useEffect(() => {
    if (!path) return
    const controller = new AbortController()
    active.current = controller
    let timer: number | undefined

    async function refresh() {
      let keepPolling = Boolean(interval)
      try {
        const data = await api<T>(path, { signal: controller.signal }, decode)
        if (!controller.signal.aborted) {
          if (keepPolling && pollWhile) keepPolling = pollWhile(data)
          setState({ path, request, data })
        }
      } catch (error) {
        if (!controller.signal.aborted) {
          setState((prior) => ({
            ...(prior.path === path ? prior : {}),
            path,
            request,
            error: error instanceof Error ? error.message : 'The request failed.',
          }))
        }
      } finally {
        if (keepPolling && !controller.signal.aborted) timer = window.setTimeout(refresh, interval)
      }
    }

    void refresh()
    return () => {
      controller.abort()
      window.clearTimeout(timer)
    }
  }, [path, interval, request, decode, pollWhile])

  const { request: settledRequest, ...result } = state
  return {
    ...(result.path === path ? result : { path }),
    loading: !!path && (result.path !== path || settledRequest !== request),
    retry,
    refreshAfterWrite,
  }
}

export const key = encodeURIComponent
export const pending = (state?: string) => state === 'queued' || state === 'running'
export const missing = '—'

export function title(value?: string) {
  if (!value) return 'Unknown'
  const text = value.replace(/[_-]/g, ' ')
  if (text.toLowerCase() === 'notready') return 'Not ready'
  return text.charAt(0).toUpperCase() + text.slice(1)
}

export function dateTime(value?: string) {
  if (!value) return missing
  const time = new Date(value)
  return Number.isNaN(time.valueOf()) ? missing : time.toLocaleString(undefined, {
    month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit',
  })
}

export function bytes(value?: number) {
  if (value === undefined) return missing
  if (value === 0) return '0 B'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  const unit = Math.min(Math.floor(Math.log(value) / Math.log(1024)), units.length - 1)
  return `${(value / 1024 ** unit).toLocaleString(undefined, { maximumFractionDigits: 1 })} ${units[unit]}`
}
