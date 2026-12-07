import { describe, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import ProfilePage from '../ProfilePage.vue'
import { userApi } from '@/domains/user/infrastructure/userApi'
import { tokenService } from '@/shared/api/client'
import type { MastodonAccount, MastodonStatus } from '@/shared/types/mastodon'

vi.mock('vue-router', () => ({ useRoute: () => ({ params: { username: 'alice' }, fullPath: '/@alice' }) }))

const alice = {
  id: 'alice', username: 'alice', acct: 'alice', display_name: 'Alice',
  followers_count: 1, following_count: 1, statuses_count: 2, note: '',
} as MastodonAccount

describe('public profile for a signed-out visitor', () => {
  it('shows the profile and keeps public and unlisted posts', async () => {
    tokenService.clear()
    vi.spyOn(console, 'error').mockImplementation(() => {})
    vi.spyOn(userApi, 'lookupAccount').mockResolvedValue(alice)
    const posts = [
      { id: '2', visibility: 'unlisted', account: alice, content: '<p>quiet</p>' },
      { id: '1', visibility: 'public', account: alice, content: '<p>hello</p>' },
    ] as MastodonStatus[]
    vi.spyOn(userApi, 'getStatuses').mockResolvedValue(posts)
    vi.spyOn(userApi, 'getRelationships').mockRejectedValue(Object.assign(new Error('unauthorized'), { status: 401 }))
    const wrapper = shallowMount(ProfilePage, {
      global: {
        plugins: [createPinia()],
        stubs: {
          RouterLink: { template: '<a><slot /></a>' },
          EmojiText: { props: ['text'], template: '<span>{{ text }}</span>' },
        },
      },
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="profile-signin-required"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('Alice')
    const shown = wrapper.findComponent({ name: 'TimelineFeed' }).props('statuses') as MastodonStatus[]
    expect(shown.map(status => status.visibility)).toEqual(['unlisted', 'public'])
    expect(shown.map(status => status.id)).toEqual(['2', '1'])
    wrapper.unmount()
  })
})
