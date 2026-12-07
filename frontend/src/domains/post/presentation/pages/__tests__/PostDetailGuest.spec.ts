import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { reactive } from 'vue'
import PostDetailPage from '../PostDetailPage.vue'
import { postApi } from '../../../infrastructure/postApi'
import { tokenService } from '@/shared/api/client'
import type { MastodonStatus } from '@/shared/types/mastodon'

const route = reactive({
  params: { username: 'alice', statusId: '42' } as Record<string, string>,
  query: {} as Record<string, string>,
  fullPath: '/@alice/status/42',
})
const push = vi.fn(() => Promise.resolve())
const back = vi.fn()
vi.mock('vue-router', () => ({
  useRoute: () => route,
  useRouter: () => ({ push, back }),
}))
vi.mock('@/shared/composables/useUiChrome', () => ({ useUiChrome: () => ({ openQuote: vi.fn() }) }))

const row = (id: string) => ({
  id, visibility: 'unlisted', account: { id: 'alice', acct: 'alice', username: 'alice', display_name: 'Alice' },
  created_at: '2026-10-14T00:00:00Z', replies_count: 0, reblogs_count: 0, favourites_count: 0, content: '<p>quiet post</p>',
} as MastodonStatus)

function mountPage() {
  return shallowMount(PostDetailPage, {
    global: {
      plugins: [createPinia()],
      stubs: { RouterLink: { props: ['to'], template: '<a><slot /></a>' } },
    },
  })
}

describe('post permalink for a signed-out visitor', () => {
  afterEach(() => {
    tokenService.clear()
    push.mockReset()
    back.mockReset()
    window.history.replaceState({}, '')
  })

  it('shows an unlisted post and a sign-in link instead of the composer', async () => {
    tokenService.clear()
    vi.spyOn(postApi, 'getStatus').mockResolvedValue(row('42'))
    vi.spyOn(postApi, 'getContext').mockResolvedValue({ ancestors: [], descendants: [] })
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.find('.detail-main').exists()).toBe(true)
    expect(wrapper.find('[data-testid="post-signin-required"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="post-reply-signin"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="post-reply-signin"]').text()).toBe('登录')
    expect(wrapper.findComponent({ name: 'PostComposer' }).exists()).toBe(false)
    wrapper.unmount()
  })

  it('keeps a missing private post as a not-found state', async () => {
    vi.spyOn(console, 'error').mockImplementation(() => {})
    vi.spyOn(postApi, 'getStatus').mockRejectedValue({ response: { status: 404 } })
    vi.spyOn(postApi, 'getContext').mockRejectedValue({ response: { status: 404 } })
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.find('.detail-main').exists()).toBe(false)
    expect(wrapper.text()).toContain('这条帖子不存在或已被删除')
    expect(push).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('returns to the author profile when the visitor has no in-app history', async () => {
    vi.spyOn(postApi, 'getStatus').mockResolvedValue(row('42'))
    vi.spyOn(postApi, 'getContext').mockResolvedValue({ ancestors: [], descendants: [] })
    const wrapper = mountPage()
    await flushPromises()
    await wrapper.get('.page-header__back-btn').trigger('click')
    expect(back).not.toHaveBeenCalled()
    expect(push).toHaveBeenCalledWith({ name: 'profile', params: { username: 'alice' } })
    wrapper.unmount()
  })
})
