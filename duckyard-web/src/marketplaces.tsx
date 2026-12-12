import { GitBranch, Plus } from 'lucide-react'
import { useLayoutEffect, useRef, useState } from 'react'
import { APIError, dateTime, key, useQuery, write } from './api'
import type { Marketplace, PackageSource } from './api'
import { Empty, Form, FormActions, Header, Loading, Modal, Notice } from './components'

export function sourceLabel(source: PackageSource) {
  return [source.name, source.repositoryUrl, source.ref, source.commit?.slice(0, 12)].filter(Boolean).join(' · ')
}

function sameSnapshot(a: Marketplace, b: Marketplace) {
  return a.id === b.id && a.syncedAt === b.syncedAt && a.commit === b.commit
}

export function MarketplacesPage() {
  const query = useQuery<Marketplace[]>('/marketplaces')
  const [adding, setAdding] = useState(false)
  const [synced, announce] = useState<Marketplace>()
  const addButton = useRef<HTMLButtonElement>(null)

  function onSync(before: Marketplace, updated?: Marketplace) {
    if (!updated) return query.retry()
    // Server timestamps are UTC RFC3339Nano. Drop the trailing Z so that
    // fractional seconds sort correctly without losing sub-ms precision.
    query.refreshAfterWrite((items = []) => items.map((item) => {
      if (item.id !== before.id) return item
      if (updated.syncError) return sameSnapshot(item, before) ? updated : item
      return item.syncedAt.slice(0, -1) < updated.syncedAt.slice(0, -1) ? updated : item
    }))
    if (!updated.syncError) announce(updated)
  }

  return <>
    <Header heading="Marketplaces" back={['#/catalog', 'Catalog']}
      action={<button ref={addButton} type="button" className="button primary marketplace-add" onClick={() => setAdding(true)}><Plus size={17} /> Add Marketplace</button>} />
    <p className="sr-only" role="status">{synced && query.data?.some((item) => sameSnapshot(item, synced) && !item.syncError) &&
      `Marketplace synced. ${sourceLabel(synced)}.`}</p>
    {query.error && <Notice retry={query.retry}>{query.error}</Notice>}
    {!query.data && !query.error && <Loading label="Loading marketplaces…" />}
    {query.data && (query.data.length ? <ul className="package-list marketplace-list" role="list">
      {query.data.map((source) => <MarketplaceRow key={source.id} source={source}
        onSyncStart={() => announce(undefined)} onSync={onSync} onRemove={() => {
          query.refreshAfterWrite((items = []) => items.filter((item) => item.id !== source.id))
          window.requestAnimationFrame(() => addButton.current?.focus())
        }} />)}
    </ul> : !query.error && <Empty title="No marketplaces added" icon={<GitBranch size={26} strokeWidth={1.5} />} />)}
    {adding && <AddMarketplace onClose={() => setAdding(false)} onAdd={(source) => {
      setAdding(false)
      query.refreshAfterWrite((items = []) => items.some((item) => item.id === source.id) ? items : [...items, source])
    }} />}
  </>
}

function AddMarketplace({ onClose, onAdd }: { onClose: () => void; onAdd: (source: Marketplace) => void }) {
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
      const source = await write<Marketplace>('/marketplaces', 'POST', { repositoryUrl: repositoryUrl.trim(), ref: ref.trim() })
      onAdd(source)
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

function MarketplaceRow({ source, onSyncStart, onSync, onRemove }: {
  source: Marketplace; onSyncStart: () => void
  onSync: (before: Marketplace, updated?: Marketplace) => void; onRemove: () => void
}) {
  const path = `/marketplaces/${key(source.id)}`
  const [removing, setRemoving] = useState(false)
  const [working, setWorking] = useState(false)
  const [syncFailure, setSyncFailure] = useState<{ basedOn: Marketplace; error: string }>()
  const [removeError, setRemoveError] = useState<string>()

  async function sync() {
    setWorking(true)
    onSyncStart()
    try {
      const updated = await write<Marketplace>(`${path}/sync`, 'POST')
      setSyncFailure(undefined)
      onSync(source, updated)
    } catch (failure) {
      if (failure instanceof APIError && failure.code === 'MARKETPLACE_SYNC_FAILED') {
        setSyncFailure(undefined)
        onSync(source, { ...source, syncError: failure.message })
      } else {
        setSyncFailure({ basedOn: source, error: failure instanceof Error ? failure.message : 'The Marketplace could not be synced.' })
        onSync(source)
      }
    } finally {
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
  const syncError = !working && (syncFailure && sameSnapshot(syncFailure.basedOn, source) &&
    syncFailure.basedOn.syncError === source.syncError ? syncFailure.error : source.syncError)
  const label = sourceLabel(source)
  return <li className="package-row marketplace-row">
    <GitBranch className="row-icon" size={20} aria-hidden="true" />
    <div>
      <h2>{source.name}</h2>
      <p>{source.repositoryUrl}</p>
      <small>{source.ref || 'Default branch'} · <code title={source.commit}>{source.commit.slice(0, 12)}</code></small>
      <small>Last synced {dateTime(source.syncedAt)}</small>
    </div>
    <div className="marketplace-actions">
      <a className="button" href={`#/catalog?sourceId=${key(source.id)}`} aria-label={`Browse packages from ${label}`}>Browse packages</a>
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
    {removing && <Modal heading={`Remove ${source.name}?`} onClose={() => setRemoving(false)} busy={working}>
      <Form onSubmit={remove} error={removeError}>
        <p className="dialog-copy package-origin">{label}</p>
        <p className="dialog-copy">Packages from this Marketplace will be removed from the Catalog. Installed applications will still be available.</p>
        <FormActions cancel={() => setRemoving(false)} submit="Remove Marketplace" working={working} />
      </Form>
    </Modal>}
  </li>
}
