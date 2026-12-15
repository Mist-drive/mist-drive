import { useEffect, useRef, useState } from 'react'
import { useConfirm } from '@shared/components/ConfirmDialog'
import { fmt } from '@shared/lib/format'
import { useTranslation } from '@shared/lib/i18n'
import { TreeNode, buildTree, sortedChildren } from '@shared/lib/tree'

// path + deletedAt identify an item: the same path can be deleted several times.
export type TrashItem = { path: string; size: number; deletedAt: number }

// What each app plugs in. Must be a stable reference (module constant).
// at = 0 targets a whole folder.
export type TrashApi = {
  list: () => Promise<{ items: TrashItem[] | null; processing: string[] | null }>
  restore: (path: string, at: number) => Promise<unknown>
  purge: (path: string, at: number) => Promise<unknown>
  empty: () => Promise<unknown>
  // Called on every server push, with a message when a background move failed.
  subscribe: (cb: (error?: string) => void) => () => void
}

// Separates path and deletedAt in tree keys, so versions of one path stay distinct rows.
const SEP = '\u0000'

export default function TrashView({ api, onChange }: { api: TrashApi; onChange?: () => void }) {
  const { t } = useTranslation()
  const confirm = useConfirm()
  const [items, setItems] = useState<TrashItem[]>([])
  const [processing, setProcessing] = useState<string[]>([])
  const [expanded, setExpanded] = useState<Record<string, boolean>>({})
  const [busy, setBusy] = useState(false)
  const [loaded, setLoaded] = useState(false)
  const [err, setErr] = useState<string | null>(null)

  // Single-flight like the Files page: one refresh running, one queued.
  const refreshing = useRef(false)
  const queued = useRef(false)
  const refresh = async () => {
    if (refreshing.current) { queued.current = true; return }
    refreshing.current = true
    try {
      const r = await api.list()
      setItems(r.items ?? [])
      setProcessing(r.processing ?? [])
      setLoaded(true)
    } catch (e: any) {
      setErr(String(e?.message ?? e))
    } finally {
      refreshing.current = false
      if (queued.current) { queued.current = false; refresh() }
    }
  }
  useEffect(() => {
    refresh()
    return api.subscribe((error) => { if (error) setErr(error); refresh() })
  }, [])

  const run = async (fn: () => Promise<unknown>) => {
    setBusy(true); setErr(null)
    try { await fn() } catch (e: any) { setErr(String(e?.message ?? e)) }
    setBusy(false)
    await refresh()
    onChange?.()
  }
  const onPurge = async (path: string, at: number) => {
    const ok = await confirm({
      title: t('trash.purgeTitle'),
      message: t(at ? 'trash.purgeConfirm' : 'trash.purgeFolderConfirm', { path }),
      confirmText: t('trash.purge'),
      danger: true,
    })
    if (ok) await run(() => api.purge(path, at))
  }
  const onEmpty = async () => {
    const ok = await confirm({
      title: t('trash.empty'),
      message: t('trash.emptyConfirm', { count: items.length }),
      confirmText: t('trash.empty'),
      danger: true,
    })
    if (ok) await run(api.empty)
  }

  const total = items.reduce((n, i) => n + i.size, 0)
  const tree = buildTree(items.map(i => ({
    key: i.path + SEP + i.deletedAt,
    size: i.size,
    lastModified: new Date(i.deletedAt).toISOString(),
  })))

  const iconBtn = { padding: '.3rem .55rem', fontSize: '0.95rem', lineHeight: 1 }
  const rows = (node: TreeNode, depth: number): JSX.Element[] =>
    sortedChildren(node).flatMap((c) => {
      const [path, at] = c.path.split(SEP)
      const open = !!expanded[c.path]
      const proc = processing.some(p => path === p || path.startsWith(p + '/'))
      return [
        <tr key={c.path}>
          <td
            style={{ paddingLeft: `${depth * 1.2 + 0.4}rem`, cursor: c.isDir ? 'pointer' : 'default' }}
            onClick={() => c.isDir && setExpanded(e => ({ ...e, [c.path]: !e[c.path] }))}
          >
            <span className="muted" style={{ display: 'inline-block', width: '1.2rem' }}>{c.isDir ? (open ? '▾' : '▸') : ''}</span>
            <span style={{ display: 'inline-block', width: '1.4rem' }}>{proc ? '⏳' : c.isDir ? (open ? '📂' : '📁') : '📄'}</span>
            {c.isDir ? <strong>{c.name}</strong> : c.name.split(SEP)[0]}
          </td>
          <td className={c.isDir ? 'muted' : undefined}>{fmt(c.size)}</td>
          <td className="muted">{c.lastModified ? new Date(c.lastModified).toLocaleString() : '—'}</td>
          <td>
            <div className="row" style={{ gap: '.4rem', justifyContent: 'flex-end', flexWrap: 'nowrap' }}>
              {proc ? (
                <span className="muted" style={{ fontSize: '0.85rem' }}>{t('status.processingInline')}</span>
              ) : (
                <>
                  <button className="ghost" title={t('trash.restore')} style={iconBtn} disabled={busy}
                    onClick={() => run(() => api.restore(path, Number(at ?? 0)))}>↩</button>
                  <button className="danger" title={t('trash.purge')} style={iconBtn} disabled={busy}
                    onClick={() => onPurge(path, Number(at ?? 0))}>✕</button>
                </>
              )}
            </div>
          </td>
        </tr>,
        ...(c.isDir && open ? rows(c, depth + 1) : []),
      ]
    })

  return (
    <div className="card">
      <div className="row" style={{ justifyContent: 'space-between', alignItems: 'center', marginBottom: '1rem', gap: '.5rem' }}>
        <span className="muted" style={{ fontSize: '0.9rem' }}>
          {t('storage.files', { count: items.length })} · {fmt(total)} · {t('trash.quotaHint')}
        </span>
        <button className="danger" onClick={onEmpty} disabled={busy || items.length === 0}>{t('trash.empty')}</button>
      </div>
      {err && <p className="error">{err}</p>}
      {loaded && items.length === 0 ? (
        <p className="muted" style={{ textAlign: 'center' }}>{t('trash.isEmpty')}</p>
      ) : (
        <table>
          <thead>
            <tr>
              <th>{t('files.name')}</th>
              <th>{t('files.size')}</th>
              <th>{t('trash.deletedAt')}</th>
              <th></th>
            </tr>
          </thead>
          <tbody>{rows(tree, 0)}</tbody>
        </table>
      )}
    </div>
  )
}
