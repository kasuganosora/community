import { mount } from '@vue/test-utils'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { MastodonAccount } from '@/shared/types/mastodon'
import UserAvatar from '../UserAvatar.vue'

const account = { id: 'a', username: 'alice', display_name: 'Alice', avatar: '/avatar-a.png' } as MastodonAccount

describe('fixed-size account avatars', () => {
  afterEach(() => { vi.unstubAllGlobals() })
  it('uses smaller avatars on slow connections and avoids animated hover downloads', async () => {
    vi.stubGlobal('navigator', { connection: { effectiveType: '3g' } })
    const probe = vi.fn()
    vi.stubGlobal('Image', probe)
    const dpr = window.devicePixelRatio
    Object.defineProperty(window, 'devicePixelRatio', { value: 2, configurable: true })
    const wrapper = mount(UserAvatar, { props: { account: { ...account, avatar: '/proxy/media/animated', avatar_static: '/proxy/media/still', avatar_decoration_url: '/api/v1/avatar_decorations/1/image' }, size: 40 } })
    expect(wrapper.get('.user-avatar__image').attributes('src')).toBe('/proxy/media/still?size=48')
    expect(wrapper.findAll('img').every(image => image.attributes('loading') === 'lazy')).toBe(true)
    await wrapper.trigger('pointerenter', { pointerType: 'mouse' })
    expect(probe).not.toHaveBeenCalled()
    wrapper.unmount()
    Object.defineProperty(window, 'devicePixelRatio', { value: dpr, configurable: true })
  })
  it('asks the avatar cache for a size bucket matching the rendered size and pixel ratio', () => {
    const dpr = window.devicePixelRatio
    Object.defineProperty(window, 'devicePixelRatio', { value: 3, configurable: true })
    const wrapper = mount(UserAvatar, { props: { account: { ...account, avatar: '/proxy/media/tok' }, size: 40 } })
    expect(wrapper.get('img').attributes('src')).toBe('/proxy/media/tok?size=96')
    wrapper.unmount()
    Object.defineProperty(window, 'devicePixelRatio', { value: dpr, configurable: true })
  })
  const defaultUrl = '/api/v1/avatars/default/' + 'ab'.repeat(32) + '.png'
  it('keeps the accessible name, size and media URL policy without automatic character measurement', () => {
    const wrapper = mount(UserAvatar, { props: { account: { ...account, avatar: 'https://canonical.test/media/4/a.png' }, size: 48 } })
    expect(wrapper.get('[role="img"]').attributes('aria-label')).toBe("Alice's avatar")
    expect(wrapper.get('.avatar-frame').attributes('style')).toContain('width: 48px')
    expect(wrapper.get('.user-avatar').attributes('style')).toContain('font-size: 24px')
    expect(wrapper.get('img').attributes('src')).toBe('/media/4/a.png?size=48')
    wrapper.unmount()
  })
  it('falls back on image failure and loads a replacement URL without retaining the old error', async () => {
    const wrapper = mount(UserAvatar, { props: { account } })
    await wrapper.get('img').trigger('error')
    expect(wrapper.find('.user-avatar__image').exists()).toBe(false)
    expect(wrapper.find('.user-avatar__identicon').exists()).toBe(true)
    expect(wrapper.get('.user-avatar').text()).toBe('')
    await wrapper.setProps({ account: { ...account, avatar: '/avatar-b.png' } })
    expect(wrapper.get('.user-avatar__image').attributes('src')).toBe('/avatar-b.png')
    wrapper.unmount()
  })
  it('keeps decoration failures independent and rejects unsupported decoration URLs', async () => {
    const wrapper = mount(UserAvatar, { props: { account: { ...account, avatar_decoration_url: '/api/v1/avatar_decorations/7/image' } } })
    await wrapper.get('.avatar-decoration').trigger('error')
    expect(wrapper.get('.avatar-decoration').attributes('style')).toContain('visibility: hidden')
    expect(wrapper.find('.user-avatar__image').exists()).toBe(true)
    await wrapper.setProps({ account: { ...account, avatar: '', avatar_decoration_url: 'https://remote.test/decor.png' } })
    expect(wrapper.find('.avatar-decoration').exists()).toBe(false)
    expect(wrapper.find('.user-avatar__identicon').exists()).toBe(true)
    expect(wrapper.get('.user-avatar').text()).toBe('')
    wrapper.unmount()
  })
  it('prefers real photos and falls back to the same generated identity if both image requests fail', async () => {
    const wrapper = mount(UserAvatar, { props: { account: { ...account, avatar_default: 'https://canonical.test' + defaultUrl } } })
    expect(wrapper.get('.user-avatar__image').attributes('src')).toBe('/avatar-a.png')
    await wrapper.get('.user-avatar__image').trigger('error')
    expect(wrapper.get('.user-avatar__image').attributes('src')).toBe(defaultUrl)
    await wrapper.get('.user-avatar__image').trigger('error')
    expect(wrapper.find('.user-avatar__identicon').exists()).toBe(true)
    expect(wrapper.findAll('.user-avatar__identicon rect').length).toBeGreaterThan(1)
    expect(wrapper.get('.user-avatar').text()).toBe('')
    await wrapper.setProps({ account: { ...account, avatar: '/new-photo.png', avatar_default: defaultUrl } })
    expect(wrapper.get('.user-avatar__image').attributes('src')).toBe('/new-photo.png')
    wrapper.unmount()
  })
  it('does not use the shared brand logo from legacy responses and keeps identity across display-name changes', async () => {
    const legacy = { ...account, avatar: '/default-assets/avatar.png', acct: 'alice@remote.test' }
    const wrapper = mount(UserAvatar, { props: { account: legacy } })
    const initial = wrapper.get('svg').html()
    expect(wrapper.find('.user-avatar__image').exists()).toBe(false)
    await wrapper.setProps({ account: { ...legacy, display_name: 'New display name' } })
    expect(wrapper.get('svg').html()).toBe(initial)
    await wrapper.setProps({ account: { ...legacy, acct: 'alice@another.test' } })
    expect(wrapper.get('svg').html()).not.toBe(initial)
    wrapper.unmount()
  })

  it('renders Misskey-style decorations at 200% with angle, flip and offsets', () => {
    const wrapper = mount(UserAvatar, { props: { account: { ...account, avatar_decorations: [
      { id: '1', url: '/api/v1/avatar_decorations/1/image', angle: 0.25, flip_h: true, offset_x: 0.1, offset_y: -0.05 },
      { id: 'r', url: 'https://c.test/proxy/media/AbC_-9' },
      { id: 'evil', url: 'https://remote.test/deco.png' },
    ] } } })
    const imgs = wrapper.findAll('.avatar-decoration')
    expect(imgs.length).toBe(2)
    const style = imgs[0].attributes('style') || ''
    expect(style).toContain('rotate: 90deg')
    expect(style).toContain('scale: -1 1')
    expect(style).toContain('translate: 10% -5%')
    expect(imgs[1].attributes('src')).toBe('/proxy/media/AbC_-9')
    expect(imgs[1].attributes('style') || '').not.toContain('rotate')
    wrapper.unmount()
  })
  it('lets a preview override the account decorations', () => {
    const wrapper = mount(UserAvatar, { props: { account: { ...account, avatar_decoration_url: '/api/v1/avatar_decorations/7/image' }, decorations: [] } })
    expect(wrapper.find('.avatar-decoration').exists()).toBe(false)
    wrapper.unmount()
  })

  it('places a light underlay beneath shown decorations only', async () => {
    const plain = mount(UserAvatar, { props: { account } })
    expect(plain.find('.avatar-decoration-underlay').exists()).toBe(false)
    expect(plain.get('.avatar-frame').classes()).not.toContain('avatar-frame--decorated')
    expect(plain.get('.user-avatar').element.parentElement).toBe(plain.get('.avatar-frame').element)
    plain.unmount()

    const decorated = mount(UserAvatar, { props: { account: { ...account, avatar_decorations: [
      { id: '1', url: '/api/v1/avatar_decorations/1/image' },
      { id: '2', url: '/api/v1/avatar_decorations/2/image' },
    ] } } })
    const frame = decorated.get('.avatar-frame')
    expect(frame.classes()).toContain('avatar-frame--decorated')
    const children = [...frame.element.children]
    const underlayAt = children.findIndex(el => el.classList.contains('avatar-decoration-underlay'))
    const avatarAt = children.findIndex(el => el.classList.contains('user-avatar'))
    const decorationAt = children.findIndex(el => el.classList.contains('avatar-decoration'))
    expect(underlayAt).toBeGreaterThanOrEqual(0)
    expect(underlayAt).toBeLessThan(avatarAt)
    expect(decorationAt).toBeGreaterThan(avatarAt)
    expect(decorated.get('.avatar-decoration-underlay').attributes('aria-hidden')).toBe('true')
    expect(decorated.get('.user-avatar').classes()).toContain('user-avatar')
    const decoration = decorated.get('.avatar-decoration')
    expect(decoration.attributes('style') || '').not.toContain('width')
    expect(frame.attributes('style') || '').not.toContain('overflow')

    await decoration.trigger('error')
    expect(decorated.find('.avatar-decoration-underlay').exists()).toBe(true)
    expect(decorated.get('.avatar-frame').classes()).toContain('avatar-frame--decorated')
    await decorated.findAll('.avatar-decoration')[1].trigger('error')
    expect(decorated.find('.avatar-decoration-underlay').exists()).toBe(false)
    expect(decorated.get('.avatar-frame').classes()).not.toContain('avatar-frame--decorated')
    expect(decorated.find('.avatar-decoration').exists()).toBe(true)
    decorated.unmount()

    const hidden = mount(UserAvatar, { props: { account: { ...account, avatar_decoration_url: '/api/v1/avatar_decorations/7/image' }, decorations: [] } })
    expect(hidden.find('.avatar-decoration-underlay').exists()).toBe(false)
    hidden.unmount()

    const rejected = mount(UserAvatar, { props: { account: { ...account, avatar_decoration_url: 'https://remote.test/decor.png' } } })
    expect(rejected.find('.avatar-decoration-underlay').exists()).toBe(false)
    expect(rejected.find('.avatar-decoration').exists()).toBe(false)
    rejected.unmount()
  })
})
