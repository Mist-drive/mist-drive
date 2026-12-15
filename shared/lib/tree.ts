export interface FileObject {
  key: string
  size: number
  lastModified?: string
}

export type TreeNode = {
  name: string
  path: string
  isDir: boolean
  size: number
  lastModified?: string
  children?: Record<string, TreeNode>
}

const SYNC_MARKER = '/.mistsync'

// Internal marker objects (empty folder, sync root), never shown as files.
export const isMarker = (key: string) => key.endsWith('/.keep') || key.endsWith(SYNC_MARKER)

// Folders some desktop client syncs, flagged by the marker it uploads.
export const syncRootsOf = (files: FileObject[]): Set<string> =>
  new Set(files.filter(f => f.key.endsWith(SYNC_MARKER)).map(f => f.key.slice(0, -SYNC_MARKER.length)))

// True when renaming/deleting path would touch a synced folder: the root
// itself, anything inside, or a parent of it. Mirrors the server's 409.
export const isSyncLocked = (path: string, roots: Set<string>): boolean =>
  [...roots].some(r => `${path}/`.startsWith(`${r}/`) || r.startsWith(`${path}/`))

export function buildTree(files: FileObject[]): TreeNode {
  const root: TreeNode = { name: '', path: '', isDir: true, size: 0, children: {} }
  for (const f of files) {
    const parts = f.key.split('/').filter(Boolean)
    let node = root
    for (let i = 0; i < parts.length; i++) {
      const leaf = i === parts.length - 1
      const name = parts[i]
      if (leaf && isMarker(f.key)) break
      node.children = node.children || {}
      if (!node.children[name]) {
        node.children[name] = {
          name,
          path: parts.slice(0, i + 1).join('/'),
          isDir: !leaf,
          size: 0,
          children: leaf ? undefined : {},
        }
      }
      node = node.children[name]
      if (leaf) {
        node.size = f.size
        node.lastModified = f.lastModified
      }
    }
  }
  const sum = (n: TreeNode): number => {
    if (!n.isDir) return n.size
    let s = 0
    for (const c of Object.values(n.children || {})) s += sum(c)
    n.size = s
    return s
  }
  sum(root)
  return root
}

export function sortedChildren(n: TreeNode): TreeNode[] {
  return Object.values(n.children || {}).sort((a, b) => {
    if (a.isDir !== b.isDir) return a.isDir ? -1 : 1
    return a.name.localeCompare(b.name)
  })
}
