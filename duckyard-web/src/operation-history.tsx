import { RotateCw } from 'lucide-react'
import { dateTime, key, pending, title, useQuery } from './api'
import type { Operation } from './api'
import { Header, Loading, Notice, Status } from './components'

export function historyHref(instanceId?: string) {
  return instanceId ? `#/operations?instance=${key(instanceId)}` : '#/operations'
}

export function operationHref(operationId: string, instanceId?: string, fromHistory = false) {
  const params = new URLSearchParams()
  if (instanceId) params.set('instance', instanceId)
  if (fromHistory) params.set('from', 'history')
  return `#/operations/${key(operationId)}?${params}`
}

const polling = { pollWhile: (items: Operation[]) => items.some((item) => pending(item.status)) }

export function OperationHistoryPage({ instanceId }: { instanceId?: string }) {
  const path = instanceId ? `/operations?instanceId=${key(instanceId)}` : '/operations'
  const query = useQuery<Operation[]>(path, 3000, undefined, polling)
  return <>
    <Header heading="Operation history"
      back={instanceId ? [`#/instances/${key(instanceId)}`, instanceId] : ['#/apps', 'Applications']}
      sub={query.data?.length === 100 ? 'Showing the 100 most recent operations.' : undefined}
      action={<button type="button" className="icon-button" aria-label="Refresh operations" onClick={query.retry}><RotateCw size={16} /></button>} />
    {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
    {!query.data && !query.error && <Loading label="Loading operation history…" />}
    {query.data && (query.data.length ? <div className="table-wrap">
      <table className="operation-history">
        <caption className="sr-only">Recent operations</caption>
        <thead><tr>
          <th scope="col">Operation</th>
          {!instanceId && <th scope="col">Application</th>}
          <th scope="col">Generation</th><th scope="col">Status</th><th scope="col">Queued</th>
        </tr></thead>
        <tbody>
          {query.data.map((item) => <tr key={item.id}>
            <th scope="row">
              <a className="text-link" href={operationHref(item.id, instanceId, true)}
                aria-label={`${title(item.type)} ${item.instanceId}, generation ${item.deploymentGeneration}`}>{title(item.type)}</a>
            </th>
            {!instanceId && <td data-label="Application"><a className="text-link" href={`#/instances/${key(item.instanceId)}`}>{item.instanceId}</a></td>}
            <td data-label="Generation">{item.deploymentGeneration}</td>
            <td data-label="Status">
              <Status value={item.status} />
              {item.errorCode && <small><code>{item.errorCode}</code></small>}
            </td>
            <td data-label="Queued"><time dateTime={item.createdAt}>{dateTime(item.createdAt)}</time></td>
          </tr>)}
        </tbody>
      </table>
    </div> : !query.error && <p className="inline-empty">No operations found.</p>)}
  </>
}
