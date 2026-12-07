import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createPinia, setActivePinia } from 'pinia'
import { describe, expect, it, vi } from 'vitest'
import AppLayout from '../AppLayout.vue'
import { useAuthStore } from '@/domains/auth/presentation/stores/authStore'
import type { MastodonAccount } from '@/shared/types/mastodon'
const { openCompose } = vi.hoisted(() => ({ openCompose: vi.fn() }))
vi.mock('@/shared/composables/useUiChrome', () => ({ useUiChrome: () => ({ openCompose }) }))
vi.mock('@/shared/composables/useScrollEdge', () => ({ useScrollEdge: vi.fn() }))
const viewer = { id: 'me', username: 'me', acct: 'me' } as MastodonAccount
async function setup(user?: MastodonAccount) {
  const page = { template: '<div />' }
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { path: '/', name: 'home', component: page },
    { path: '/messages', name: 'messages', component: page },
    { path: '/messages/:conversationId', name: 'chat-conversation', component: page },
    { path: '/groups', name: 'groups', component: page },
    { path: '/groups/:groupId', name: 'group', component: page },
    { path: '/settings', name: 'settings', component: page },
    { path: '/search', name: 'search', component: page },
    { path: '/login', name: 'login', component: page },
    { path: '/@:username', name: 'profile', component: page },
    { path: '/@:username/status/:statusId', name: 'post-permalink', component: page },
    { path: '/@:username/:statusId(\\d+)', name: 'post-detail', component: page },
  ] })
  await router.push('/'); await router.isReady()
  const pinia = createPinia()
  setActivePinia(pinia)
  if (user) useAuthStore().currentUser = user
  const wrapper = mount(AppLayout, { global: { plugins: [router, pinia], stubs: { LeftSidebar: true, RightSidebar: true, MobileTabBar: true, ComposeSheet: true, AccountSheet: true, AccountsManagerDialog: true, NotificationWatcher: true, RouterView: true, TIcon: true } } })
  return { wrapper, router }
}
describe('message composer mobile controls', () => {
  it('keeps the global post button out of private and group chat controls and keyboard navigation', async () => {
    const { wrapper, router } = await setup(viewer)
    expect(wrapper.get('.app-fab').attributes('aria-hidden')).toBeUndefined()
    for (const path of ['/messages', '/messages/conversation', '/groups', '/groups/room', '/@alice/123']) {
      await router.push(path); await nextTick()
      expect(wrapper.get('.app-fab').classes()).toContain('app-fab--hidden')
      expect(wrapper.get('.app-fab').attributes('tabindex')).toBe('-1')
      expect(wrapper.get('.app-fab').attributes('aria-hidden')).toBe('true')
    }
    await router.push('/'); await nextTick()
    expect(wrapper.get('.app-fab').classes()).not.toContain('app-fab--hidden')
    expect(wrapper.get('.app-fab').attributes('tabindex')).toBeUndefined()
    wrapper.unmount()
  })
  it('hides the post button for group search while retaining it for post search', async () => {
    const { wrapper, router } = await setup(viewer)
    await router.push('/search?type=groups&q=design'); await nextTick()
    expect(wrapper.get('.app-fab').attributes('aria-hidden')).toBe('true')
    await router.push('/search?type=statuses&q=design'); await nextTick()
    expect(wrapper.get('.app-fab').attributes('aria-hidden')).toBeUndefined()
    expect(wrapper.get('.app-fab').attributes('tabindex')).toBeUndefined()
    wrapper.unmount()
  })
  it('keeps the same column layout on groups, settings and the home feed', async () => {
    const { wrapper, router } = await setup(viewer)
    expect(wrapper.find('.app-layout__right').exists()).toBe(true)
    for (const path of ['/groups', '/groups/room', '/settings']) {
      await router.push(path); await nextTick()
      expect(wrapper.find('.app-layout__right').exists()).toBe(true)
    }
    await router.push('/'); await nextTick()
    expect(wrapper.find('.app-layout__right').exists()).toBe(true)
    wrapper.unmount()
  })
  it('leaves the post button off public permalinks until the visitor signs in', async () => {
    openCompose.mockClear()
    const { wrapper, router } = await setup()
    for (const path of ['/@alice', '/@alice/status/42', '/@alice/42']) {
      await router.push(path); await nextTick()
      expect(wrapper.find('.app-fab').exists(), path).toBe(false)
    }
    useAuthStore().currentUser = viewer
    await router.push('/'); await nextTick()
    await wrapper.get('.app-fab').trigger('click')
    expect(openCompose).toHaveBeenCalledOnce()
    expect(router.currentRoute.value.name).toBe('home')
    wrapper.unmount()
  })
})
