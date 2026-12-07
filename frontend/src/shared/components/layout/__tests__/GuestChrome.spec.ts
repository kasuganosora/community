import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createPinia } from 'pinia'
import { describe, expect, it, vi } from 'vitest'
import LeftSidebar from '../LeftSidebar.vue'
import MobileTabBar from '../MobileTabBar.vue'

vi.mock('@/shared/ui/feedback', () => ({ MessagePlugin: { error: vi.fn() } }))

const stubs = { TIcon: true, TPopup: true, UserAvatar: true, BrandMark: true, EmojiText: true, AccountSwitchList: true }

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
})
