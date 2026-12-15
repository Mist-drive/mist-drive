import TrashView, { type TrashApi } from '@shared/components/TrashView'
import { api, onEvent } from '../lib/api'

const trashApi: TrashApi = {
  ...api.trash,
  subscribe: (cb) => onEvent((e) => cb(e.type === 'trash-error' ? `${e.path}: ${e.message}` : undefined)),
}

export default function Trash() {
  return <TrashView api={trashApi} />
}
