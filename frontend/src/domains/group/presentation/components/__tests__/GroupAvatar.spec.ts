import { mount, flushPromises } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import GroupAvatar from '../GroupAvatar.vue'
import GroupMessageView from '../GroupMessageView.vue'
import { groupApi } from '../../../infrastructure/groupApi'
import { resetGroupAvatarMedia } from '../../groupAvatarMedia'
import type { GroupMessage } from '../../../domain/group'

vi.mock('../../../infrastructure/groupApi', () => ({ groupApi: { media: vi.fn() } }))

const memberURL = '/api/v1/chat/groups/room/members/sender/avatar'
const groupURL = '/api/v1/chat/groups/room/avatar'
const png = () => new Blob(['png'], { type: 'image/png' })

let blobs = 0
const mountAvatar = (url?: string, name = 'Ada', size = 32) => mount(GroupAvatar, { props: { name, url, size } })
const message = (id: string, own = false): GroupMessage => ({
  id, sender: { id: 'sender', display_name: 'Ada', avatar_url: memberURL }, body: 'hello', kind: 'text', created_at: 1_700_000_000_000, own, redacted: false, edited: false, reactions: [],
})

beforeEach(() => {
  blobs = 0
  vi.mocked(groupApi.media).mockReset()
  vi.mocked(groupApi.media).mockResolvedValue(png())
  vi.spyOn(URL, 'createObjectURL').mockImplementation(() => `blob:group-avatar-${++blobs}`)
  vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
  resetGroupAvatarMedia()
})
afterEach(() => { resetGroupAvatarMedia() })

describe('shared authenticated group avatar media', () => {
  it('fetches one object URL for the same normalized member avatar across mounts', async () => {
    const relative = mountAvatar(memberURL, 'Ada', 32)
    await flushPromises()
    const absolute = mountAvatar(`${location.origin}${memberURL}#ignored`, 'Ada', 32)
    const third = mountAvatar(memberURL, 'Ada', 32)
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(1)
    expect(groupApi.media).toHaveBeenCalledWith(memberURL, expect.any(AbortSignal))
    expect(URL.createObjectURL).toHaveBeenCalledTimes(1)
    const src = relative.get('img').attributes('src')
    expect(src).toBe('blob:group-avatar-1')
    expect(absolute.get('img').attributes('src')).toBe(src)
    expect(third.get('img').attributes('src')).toBe(src)
    expect(URL.revokeObjectURL).not.toHaveBeenCalled()
    relative.unmount(); absolute.unmount(); third.unmount()
  })

  it('shares group icons across list and header sizes, separate from member avatars', async () => {
    const list = mountAvatar(groupURL, 'Room', 42)
    const header = mountAvatar(`${location.origin}${groupURL}`, 'Room', 36)
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(1)
    expect(groupApi.media).toHaveBeenCalledWith(groupURL, expect.any(AbortSignal))
    expect(header.get('img').attributes('src')).toBe(list.get('img').attributes('src'))
    const member = mountAvatar(memberURL, 'Ada', 32)
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(2)
    expect(member.get('img').attributes('src')).not.toBe(list.get('img').attributes('src'))
    expect(URL.createObjectURL).toHaveBeenCalledTimes(2)
    list.unmount(); header.unmount(); member.unmount()
  })

  it('reuses the sender blob for every message row that shows that member', async () => {
    const other = mount(GroupMessageView, { props: { message: message('m1'), canSend: true, canRedact: false } })
    const own = mount(GroupMessageView, { props: { message: message('m2', true), canSend: true, canRedact: false } })
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(1)
    expect(own.get('.group-avatar img').attributes('src')).toBe(other.get('.group-avatar img').attributes('src'))
    expect(URL.createObjectURL).toHaveBeenCalledTimes(1)
    other.unmount(); own.unmount()
  })

  it('coalesces in-flight fetches and still publishes one blob to every waiter', async () => {
    let resolveMedia!: (blob: Blob) => void
    vi.mocked(groupApi.media).mockReturnValue(new Promise(resolve => { resolveMedia = resolve }))
    const first = mountAvatar(memberURL)
    const second = mountAvatar(`${location.origin}${memberURL}`)
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(1)
    expect(first.find('img').exists()).toBe(false)
    expect(second.find('img').exists()).toBe(false)
    const signal = vi.mocked(groupApi.media).mock.calls[0]![1] as AbortSignal
    first.unmount()
    expect(signal.aborted).toBe(false)
    resolveMedia(png())
    await flushPromises()
    expect(URL.createObjectURL).toHaveBeenCalledTimes(1)
    expect(second.get('img').attributes('src')).toBe('blob:group-avatar-1')
    second.unmount()
  })

  it('revokes only when the last consumer unmounts, then lets a later mount fetch again', async () => {
    const first = mountAvatar(memberURL)
    const second = mountAvatar(memberURL)
    await flushPromises()
    const src = first.get('img').attributes('src')
    first.unmount()
    expect(URL.revokeObjectURL).not.toHaveBeenCalled()
    expect(second.get('img').attributes('src')).toBe(src)
    second.unmount()
    expect(URL.revokeObjectURL).toHaveBeenCalledTimes(1)
    expect(URL.revokeObjectURL).toHaveBeenCalledWith(src)
    const third = mountAvatar(memberURL)
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(2)
    expect(URL.createObjectURL).toHaveBeenCalledTimes(2)
    expect(third.get('img').attributes('src')).toBe('blob:group-avatar-2')
    third.unmount()
    expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:group-avatar-2')
  })

  it('aborts a fetch nobody is waiting on and does not mint a blob from the late response', async () => {
    let resolveMedia!: (blob: Blob) => void
    vi.mocked(groupApi.media).mockReturnValue(new Promise(resolve => { resolveMedia = resolve }))
    const avatar = mountAvatar(groupURL, 'Room', 36)
    await flushPromises()
    const signal = vi.mocked(groupApi.media).mock.calls[0]![1] as AbortSignal
    avatar.unmount()
    expect(signal.aborted).toBe(true)
    resolveMedia(png())
    await flushPromises()
    expect(URL.createObjectURL).not.toHaveBeenCalled()
    vi.mocked(groupApi.media).mockResolvedValue(png())
    const again = mountAvatar(groupURL, 'Room', 42)
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(2)
    expect(again.get('img').attributes('src')).toBe('blob:group-avatar-1')
    again.unmount()
  })

  it('keeps a shared blob when one instance switches to a different group icon', async () => {
    const staying = mountAvatar(memberURL, 'Ada', 32)
    const moving = mountAvatar(memberURL, 'Ada', 32)
    await flushPromises()
    const memberSrc = staying.get('img').attributes('src')
    await moving.setProps({ url: groupURL, name: 'Room', size: 36 })
    await flushPromises()
    const groupSrc = moving.get('img').attributes('src')
    expect(groupApi.media).toHaveBeenCalledTimes(2)
    expect(groupSrc).not.toBe(memberSrc)
    expect(staying.get('img').attributes('src')).toBe(memberSrc)
    expect(URL.revokeObjectURL).not.toHaveBeenCalled()
    moving.unmount()
    expect(URL.revokeObjectURL).toHaveBeenCalledTimes(1)
    expect(URL.revokeObjectURL).toHaveBeenCalledWith(groupSrc)
    expect(staying.get('img').attributes('src')).toBe(memberSrc)
    staying.unmount()
    expect(URL.revokeObjectURL).toHaveBeenCalledWith(memberSrc)
  })

  it('does not refetch when the same media path is rewritten as an absolute URL', async () => {
    const avatar = mountAvatar(groupURL, 'Room', 42)
    await flushPromises()
    await avatar.setProps({ url: `${location.origin}${groupURL}`, size: 36 })
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(1)
    expect(URL.createObjectURL).toHaveBeenCalledTimes(1)
    expect(URL.revokeObjectURL).not.toHaveBeenCalled()
    expect(avatar.get('img').attributes('src')).toBe('blob:group-avatar-1')
    avatar.unmount()
  })

  it('keeps distinct queries as distinct group icons', async () => {
    const one = mountAvatar('/api/v1/chat/groups/directory-avatar?ref=one', 'One', 48)
    const two = mountAvatar('/api/v1/chat/groups/directory-avatar?ref=two', 'Two', 48)
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(2)
    expect(groupApi.media).toHaveBeenCalledWith('/api/v1/chat/groups/directory-avatar?ref=one', expect.any(AbortSignal))
    expect(groupApi.media).toHaveBeenCalledWith('/api/v1/chat/groups/directory-avatar?ref=two', expect.any(AbortSignal))
    expect(one.get('img').attributes('src')).not.toBe(two.get('img').attributes('src'))
    one.unmount(); two.unmount()
  })

  it('shows the letter fallback for rejected, empty, and non-image media without a blob', async () => {
    vi.mocked(groupApi.media).mockRejectedValue(new Error('denied'))
    const denied = mountAvatar(memberURL, 'Ada')
    const deniedAgain = mountAvatar(memberURL, 'Ada')
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(1)
    expect(denied.find('img').exists()).toBe(false)
    expect(denied.text()).toContain('A')
    expect(deniedAgain.find('img').exists()).toBe(false)
    expect(URL.createObjectURL).not.toHaveBeenCalled()
    denied.unmount(); deniedAgain.unmount()
    const retry = mountAvatar(memberURL, 'Ada')
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(2)
    retry.unmount()

    vi.mocked(groupApi.media).mockResolvedValue(new Blob(['<svg></svg>'], { type: 'image/svg+xml' }))
    const svg = mountAvatar(groupURL, 'Room')
    await flushPromises()
    expect(svg.find('img').exists()).toBe(false)
    expect(svg.text()).toContain('R')
    expect(URL.createObjectURL).not.toHaveBeenCalled()
    svg.unmount()

    const empty = mountAvatar('', 'Bea')
    const missing = mountAvatar(undefined, 'Cy')
    const unsafe = mountAvatar('javascript:alert(1)', 'Dee')
    await flushPromises()
    expect(groupApi.media).toHaveBeenCalledTimes(3)
    expect(empty.find('img').exists()).toBe(false)
    expect(empty.text()).toContain('B')
    expect(missing.text()).toContain('C')
    expect(unsafe.find('img').exists()).toBe(false)
    expect(unsafe.text()).toContain('D')
    empty.unmount(); missing.unmount(); unsafe.unmount()
  })

  it('leaves ordinary remote images on their own URL instead of the group media cache', async () => {
    const remote = mountAvatar('https://cdn.example/avatar.png', 'Eve')
    const copy = mountAvatar('https://cdn.example/avatar.png', 'Eve')
    await flushPromises()
    expect(groupApi.media).not.toHaveBeenCalled()
    expect(URL.createObjectURL).not.toHaveBeenCalled()
    expect(remote.get('img').attributes('src')).toBe('https://cdn.example/avatar.png')
    expect(copy.get('img').attributes('src')).toBe('https://cdn.example/avatar.png')
    remote.unmount(); copy.unmount()
    expect(URL.revokeObjectURL).not.toHaveBeenCalled()
  })
})
