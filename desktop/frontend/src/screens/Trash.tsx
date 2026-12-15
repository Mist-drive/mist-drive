import TrashView, { type TrashApi } from '@shared/components/TrashView'
import { startLoading, endLoading } from '@shared/lib/loading'
import { EmptyTrash, ListTrash, PurgeTrash, RestoreTrash } from '../../wailsjs/go/main/App'
import { EventsOn } from '../../wailsjs/runtime/runtime'
import { is401, notifySessionExpired } from '../session'

async function call<T>(fn: () => Promise<T>): Promise<T> {
  startLoading()
  try { return await fn() }
  catch (e) { if (is401(e)) notifySessionExpired(); throw e }
  finally { endLoading() }
}

const trashApi: TrashApi = {
  list: () => call(ListTrash),
  restore: (path, at) => call(() => RestoreTrash(path, at)),
  purge: (path, at) => call(() => PurgeTrash(path, at)),
  empty: () => call(EmptyTrash),
  subscribe: (cb) => {
    const offChange = EventsOn('files-changed', () => cb())
    const offErr = EventsOn('trash-error', (message: string, path: string) => cb(`${path}: ${message}`))
    return () => { offChange(); offErr() }
  },
}

export default function Trash({ onQuotaChange }: { onQuotaChange?: () => void }) {
  return <TrashView api={trashApi} onChange={onQuotaChange} />
}
