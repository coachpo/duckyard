import { GitBranch, Plus } from 'lucide-react'
import { useLayoutEffect, useRef, useState } from 'react'
import { dateTime, key, useQuery, write } from './api'
import type { Marketplace, PackageSource } from './api'
import { Empty, Form, FormActions, Header, Loading, Modal, Notice } from './components'

export function sourceLabel(source: PackageSource) {
  return [source.name, source.repositoryUrl, source.ref, source.commit?.slice(0, 12)].filter(Boolean).join(' · ')
}

export function MarketplacesPage() {
  const query = useQuery<Marketplace[]>('/marketplaces')
  const [adding, setAdding] = useState(false)
  const [announcement, announce] = useState('')
  const addButton = useRef<HTMLButtonElement>(null)

  return <>
    <Header heading="Marketplaces" back={['#/catalog', 'Catalog']}
      action={<button ref={addButton} type="button" className="button primary marketplace-add" onClick={() => setAdding(true)}><Plus size={17} /> Add Marketplace</button>} />
    <p className="sr-only" role="status">{announcement}</p>
    {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
    {!query.data && !query.error && <Loading label="Loading marketplaces…" />}
    {query.data && (query.data.length ? <ul className="package-list marketplace-list" role="list">
      {query.data.map((source) => <MarketplaceRow key={source.id} source={source} announce={announce} onSync={query.retry} onRemove={() => {
        query.retry()
        window.requestAnimationFrame(() => addButton.current?.focus())
      }} />)}
    </ul> : <Empty title="No marketplaces added" icon={<GitBranch size={26} strokeWidth={1.5} />} />)}
    {adding && <AddMarketplace onClose={() => setAdding(false)} onAdd={() => {
      setAdding(false)
      query.retry()
    }} />}
  </>
}

function AddMarketplace({ onClose, onAdd }: { onClose: () => void; onAdd: () => void }) {
  const urlInput = useRef<HTMLInputElement>(null)
  const [repositoryUrl, setRepositoryURL] = useState('')
  const [ref, setRef] = useState('')
  const [working, setWorking] = useState(false)
  const [error, setError] = useState<string>()

  useLayoutEffect(() => {
    urlInput.current?.focus()
  }, [])

  async function add() {
    setWorking(true)
    setError(undefined)
    try {
      await write<Marketplace>('/marketplaces', 'POST', { repositoryUrl: repositoryUrl.trim(), ref: ref.trim() })
      onAdd()
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : 'The Marketplace could not be added.')
    } finally {
      setWorking(false)
    }
  }

  return <Modal heading="Add Marketplace" onClose={onClose} busy={working}>
    <Form onSubmit={add} error={error}>
      <div className="field">
        <label htmlFor="marketplace-url">Git repository URL</label>
        <input ref={urlInput} id="marketplace-url" name="repositoryUrl" type="text" inputMode="url" required readOnly={working}
          autoCorrect="off" autoCapitalize="none" spellCheck={false} value={repositoryUrl}
          onChange={(event) => setRepositoryURL(event.target.value)} />
      </div>
      <div className="field">
        <label htmlFor="marketplace-ref">Branch, tag, or commit (optional)</label>
        <input id="marketplace-ref" name="ref" readOnly={working} autoCorrect="off" autoCapitalize="none"
          spellCheck={false} value={ref} onChange={(event) => setRef(event.target.value)} aria-describedby="marketplace-ref-help" />
        <small id="marketplace-ref-help">Leave empty to use the repository’s default branch.</small>
      </div>
      <FormActions cancel={onClose} submit="Add Marketplace" working={working} />
    </Form>
  </Modal>
}

type SyncResult = { basedOn: Pick<Marketplace, 'syncedAt' | 'syncError'> } & (
  { updated: Marketplace } | { error: string }
)

function MarketplaceRow({ source, announce, onSync, onRemove }: {
  source: Marketplace; announce: (message: string) => void; onSync: () => void; onRemove: () => void
}) {
  const path = `/marketplaces/${key(source.id)}`
  const [removing, setRemoving] = useState(false)
  const [working, setWorking] = useState(false)
  const [syncResult, setSyncResult] = useState<SyncResult>()
  const [removeError, setRemoveError] = useState<string>()

  async function sync() {
    setWorking(true)
    announce('')
    const basedOn = source
    try {
      const updated = await write<Marketplace>(`${path}/sync`, 'POST')
      setSyncResult({ basedOn, updated })
      announce(`Marketplace synced. ${sourceLabel(updated)}.`)
    } catch (failure) {
      setSyncResult({ basedOn, error: failure instanceof Error ? failure.message : 'The Marketplace could not be synced.' })
    } finally {
      onSync()
      setWorking(false)
    }
  }

  async function remove() {
    setWorking(true)
    setRemoveError(undefined)
    try {
      await write(path, 'DELETE')
      setRemoving(false)
      onRemove()
    } catch (failure) {
      setRemoveError(failure instanceof Error ? failure.message : 'The Marketplace could not be removed.')
    } finally {
      setWorking(false)
    }
  }

  const syncing = working && !removing
  const result = syncResult?.basedOn.syncedAt === source.syncedAt &&
    syncResult.basedOn.syncError === source.syncError ? syncResult : undefined
  const current = result && 'updated' in result ? result.updated : source
  const syncError = !working && (result && 'error' in result ? result.error : current.syncError)
  const label = sourceLabel(current)
  return <li className="package-row marketplace-row">
    <GitBranch className="row-icon" size={20} aria-hidden="true" />
    <div>
      <h2>{current.name}</h2>
      <p>{current.repositoryUrl}</p>
      <small>{current.ref || 'Default branch'} · <code title={current.commit}>{current.commit.slice(0, 12)}</code></small>
      <small>Last synced {dateTime(current.syncedAt)}</small>
    </div>
    <div className="marketplace-actions">
      <a className="button" href={`#/catalog?sourceId=${key(current.id)}`} aria-label={`Browse packages from ${label}`}>Browse packages</a>
      <button type="button" className="button" aria-disabled={working} aria-label={`${syncing ? 'Syncing' : 'Sync'} ${label}`} onClick={() => {
        if (!working) void sync()
      }}>{syncing ? 'Syncing…' : 'Sync'}</button>
      <button type="button" className="button danger" aria-disabled={working} aria-label={`Remove ${label}`} onClick={() => {
        if (working) return
        setRemoveError(undefined)
        setRemoving(true)
      }}>Remove</button>
    </div>
    {syncError && <Notice>{syncError}</Notice>}
    {removing && <Modal heading={`Remove ${current.name}?`} onClose={() => setRemoving(false)} busy={working}>
      <Form onSubmit={remove} error={removeError}>
        <p className="dialog-copy package-origin">{label}</p>
        <p className="dialog-copy">Packages from this Marketplace will be removed from the Catalog. Installed applications will still be available.</p>
        <FormActions cancel={() => setRemoving(false)} submit="Remove Marketplace" working={working} />
      </Form>
    </Modal>}
  </li>
}
