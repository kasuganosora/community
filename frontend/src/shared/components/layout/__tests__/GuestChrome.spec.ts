import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, describe, expect, it, vi } from 'vitest'
import LeftSidebar from '../LeftSidebar.vue'
import MobileTabBar from '../MobileTabBar.vue'
import RightSidebar from '../RightSidebar.vue'
import { useAuthStore } from '@/domains/auth/presentation/stores/authStore'
import { discoveryApi, type TagsPage } from '@/domains/discovery/infrastructure/discoveryApi'
import { suggestionApi } from '@/domains/user/infrastructure/suggestionApi'
import type { MastodonAccount } from '@/shared/types/mastodon'

vi.mock('@/shared/ui/feedback', () => ({ MessagePlugin: { error: vi.fn(), success: vi.fn() } }))

const stubs = { TIcon: true, TPopup: true, UserAvatar: true, BrandMark: true, EmojiText: true, AccountSwitchList: true }
const permalinks = ['/@alice', '/@alice/status/42', '/@alice/42']
const signedInNav = ['首页', '探索', '通知', '公告', '消息', '群组', '收藏', '浏览历史', '列表', '个人主页', '设置']
const viewer = { id: 'me', username: 'me', acct: 'me', display_name: 'Me' } as MastodonAccount
const recentTopics: TagsPage = {
  items: [{ name: '摄影', url: '', posts_count: 3, authors_count: 2, growth: null, growth_state: 'no_previous', new_entry: false }],
  next_cursor: null, as_of: '2026-10-14T12:00:00Z', checked_at: '2026-10-14T12:00:01Z',
  window: '24h', scope: 'federated', kind: 'recent', version: '1', coverage_complete: true,
}

afterEach(() => { vi.restoreAllMocks() })

async function routerAt(path: string): Promise<Router> {
  const page = { template: '<div />' }
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/', name: 'home', component: page },
      { path: '/@:username', name: 'profile', component: page },
      { path: '/@:username/status/:statusId', alias: '/@:username/:statusId(\\d+)', name: 'post-detail', component: page },
      { path: '/login', name: 'login', component: page },
      { path: '/search', name: 'search', component: page },
      { path: '/explore/topics', name: 'topics', component: page },
      { path: '/tags/:name', name: 'tag', component: page },
    ],
  })
  await router.push(path)
  await router.isReady()
  return router
}

function piniaFor(user?: MastodonAccount) {
  const pinia = createPinia()
  setActivePinia(pinia)
  if (user) useAuthStore().currentUser = user
  return pinia
}

describe('signed-out app chrome', () => {
  it('offers a sign-in link on the sidebar and the mobile tab bar', async () => {
    const page = { template: '<div />' }
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        { path: '/', name: 'home', component: page },
        { path: '/@:username', name: 'profile', component: page },
        { path: '/login', name: 'login', component: page },
      ],
    })
    await router.push('/@alice')
    await router.isReady()
    const pinia = createPinia()
    const sidebar = mount(LeftSidebar, { global: { plugins: [router, pinia], stubs } })
    const link = sidebar.get('[data-testid="sidebar-sign-in"]')
    expect(link.text()).toContain('登录')
    await link.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.name).toBe('login')
    expect(router.currentRoute.value.query.redirect).toBe('/@alice')
    sidebar.unmount()

    await router.push('/@alice')
    const tabs = mount(MobileTabBar, { global: { plugins: [router, pinia], stubs } })
    await tabs.get('[data-testid="tabbar-sign-in"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.name).toBe('login')
    expect(router.currentRoute.value.query.redirect).toBe('/@alice')
    tabs.unmount()
  })

  it.each(permalinks)('hides login-only navigation and compose on %s, and keeps home and sign in', async (path) => {
    const router = await routerAt(path)
    const pinia = piniaFor()
    const sidebar = mount(LeftSidebar, { global: { plugins: [router, pinia], stubs } })
    expect(sidebar.findAll('.nav-item__label').map(item => item.text())).toEqual(['首页', '登录'])
    expect(sidebar.find('[data-shot="compose"]').exists()).toBe(false)
    expect(sidebar.get('[data-testid="sidebar-sign-in"]').text()).toContain('登录')
    sidebar.unmount()

    const tabs = mount(MobileTabBar, { global: { plugins: [router, pinia], stubs } })
    expect(tabs.findAll('.tabbar__label').map(item => item.text())).toEqual(['首页', '登录'])
    expect(tabs.find('[data-testid="tabbar-sign-in"]').exists()).toBe(true)
    tabs.unmount()
  })

  it.each(permalinks)('hides suggested follows on %s and keeps search and recent topics', async (path) => {
    vi.spyOn(console, 'error').mockImplementation(() => {})
    vi.spyOn(discoveryApi, 'tags').mockResolvedValue(recentTopics)
    const suggestions = vi.spyOn(suggestionApi, 'list').mockRejectedValue(new Error('请先登录'))
    const router = await routerAt(path)
    const rail = mount(RightSidebar, {
      global: { plugins: [router, piniaFor()], stubs: { ...stubs, AdvertisementCard: true } },
    })
    await flushPromises()
    expect(rail.text()).not.toContain('推荐关注')
    expect(rail.text()).not.toContain('重试')
    expect(suggestions).not.toHaveBeenCalled()
    expect(rail.get('input[type="search"]').attributes('aria-label')).toBe('搜索')
    expect(rail.text()).toContain('近期话题')
    rail.unmount()
  })

  it('keeps the full navigation, compose, and suggested follows for a signed-in visitor', async () => {
    vi.spyOn(discoveryApi, 'tags').mockResolvedValue(recentTopics)
    vi.spyOn(suggestionApi, 'list').mockImplementation(() => new Promise(() => {}))
    const router = await routerAt('/@alice/status/42')
    const pinia = piniaFor(viewer)
    const sidebar = mount(LeftSidebar, { global: { plugins: [router, pinia], stubs } })
    expect(sidebar.findAll('.nav-item__label').map(item => item.text())).toEqual(signedInNav)
    expect(sidebar.get('[data-shot="compose"]').text()).toContain('发布')
    expect(sidebar.find('[data-testid="sidebar-sign-in"]').exists()).toBe(false)
    sidebar.unmount()

    const tabs = mount(MobileTabBar, { global: { plugins: [router, pinia], stubs } })
    expect(tabs.findAll('.tabbar__label').map(item => item.text())).toEqual(['首页', '探索', '通知', '消息', '我'])
    expect(tabs.find('[data-testid="tabbar-sign-in"]').exists()).toBe(false)
    tabs.unmount()

    const rail = mount(RightSidebar, {
      global: { plugins: [router, pinia], stubs: { ...stubs, AdvertisementCard: true } },
    })
    await flushPromises()
    expect(rail.text()).toContain('推荐关注')
    expect(rail.text()).toContain('近期话题')
    rail.unmount()
  })
})
