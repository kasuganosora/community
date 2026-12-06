import { safeGroupURL } from '../domain/group'
import { groupApi } from '../infrastructure/groupApi'

// Authenticated group avatars and group icons share one media path across many
// mounted instances (every message row, plus the list and header). The server
// marks those responses private and uncacheable, so the browser will not reuse
// them. Keep one in-flight request and one object URL per normalized path while
// any consumer is mounted, and revoke the blob when the last one releases it.

const raster = /^(image\/(png|jpeg|gif|webp))$/

interface CacheEntry {
  refs: number
  objectURL: string
  ready: Promise<string>
  resolve: (objectURL: string) => void
  settled: boolean
  controller: AbortController
}

const entries = new Map<string, CacheEntry>()

/** Path and query for same-origin authenticated group media, otherwise ''. */
export function groupAvatarMediaKey(raw?: string): string {
  const href = safeGroupURL(raw)
  if (!href) return ''
  const parsed = new URL(href)
  if (parsed.origin !== window.location.origin || !parsed.pathname.startsWith('/api/v1/chat/groups/')) return ''
  return parsed.pathname + parsed.search
}

export interface GroupAvatarMediaLease {
  /** Already-resolved object URL, or '' while pending, failed, or not an image. */
  objectURL: string
  ready: Promise<string>
  release: () => void
}

const unused: GroupAvatarMediaLease = {
  objectURL: '',
  ready: Promise.resolve(''),
  release() { /* This URL is not authenticated group media. */ },
}

function settle(entry: CacheEntry, objectURL: string) {
  if (entry.settled) return
  entry.settled = true
  entry.resolve(objectURL)
}

function revoke(objectURL: string) {
  if (!objectURL) return
  URL.revokeObjectURL(objectURL)
}

function drop(key: string, entry: CacheEntry) {
  if (entries.get(key) !== entry) return
  entries.delete(key)
  entry.controller.abort()
  const objectURL = entry.objectURL
  entry.objectURL = ''
  settle(entry, '')
  revoke(objectURL)
}

function live(key: string, entry: CacheEntry): boolean {
  return entries.get(key) === entry && entry.refs > 0 && !entry.controller.signal.aborted
}

async function load(key: string, entry: CacheEntry) {
  try {
    const blob = await groupApi.media(key, entry.controller.signal)
    if (!live(key, entry)) return
    if (!raster.test(blob.type)) {
      settle(entry, '')
      return
    }
    const objectURL = URL.createObjectURL(blob)
    if (!live(key, entry)) {
      revoke(objectURL)
      return
    }
    entry.objectURL = objectURL
    settle(entry, objectURL)
  } catch {
    if (!live(key, entry)) return
    settle(entry, '')
  }
}

/** Share the fetch and object URL for this media path. `release` drops one consumer. */
export function retainGroupAvatarMedia(raw?: string): GroupAvatarMediaLease {
  const key = groupAvatarMediaKey(raw)
  if (!key) return unused
  let entry = entries.get(key)
  if (!entry) {
    let resolve!: CacheEntry['resolve']
    const ready = new Promise<string>(done => { resolve = done })
    entry = { refs: 0, objectURL: '', ready, resolve, settled: false, controller: new AbortController() }
    entries.set(key, entry)
    void load(key, entry)
  }
  entry.refs += 1
  const held = entry
  let released = false
  return {
    objectURL: held.objectURL,
    ready: held.ready,
    release() {
      if (released) return
      released = true
      if (entries.get(key) !== held) return
      held.refs -= 1
      if (held.refs === 0) drop(key, held)
    },
  }
}

/** Drop every cached blob. Tests use this so cases do not share page state. */
export function resetGroupAvatarMedia(): void {
  for (const [key, entry] of [...entries]) drop(key, entry)
}
