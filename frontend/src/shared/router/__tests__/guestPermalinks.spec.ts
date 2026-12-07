import { beforeEach, describe, expect, it } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import router from '../index'
import { tokenService } from '@/shared/api/client'
import { RouteNames } from '../routes'

async function visit(path: string) {
  try {
    await router.push(path)
  } catch {
    // A redirect resolves as a navigation result; a thrown failure still lands
    // on the route the guard chose.
  }
  return router.currentRoute.value
}

describe('signed-out permalinks', () => {
  beforeEach(async () => {
    setActivePinia(createPinia())
    tokenService.clear()
    await visit('/about')
  })

  it('opens a public profile and both post permalink shapes without the landing page', async () => {
    const profile = await visit('/@alice')
    expect(profile.name).toBe(RouteNames.PROFILE)
    expect(profile.fullPath).toBe('/@alice')
    expect(profile.meta.requiresAuth).toBe(false)

    await visit('/about')
    const canonical = await visit('/@alice/status/42')
    expect(canonical.name).toBe(RouteNames.POST_DETAIL)
    expect(canonical.params).toMatchObject({ username: 'alice', statusId: '42' })
    expect(canonical.fullPath).toBe('/@alice/status/42')
    expect(canonical.meta.requiresAuth).toBe(false)

    await visit('/about')
    const alias = await visit('/@alice/42')
    expect(alias.name).toBe(RouteNames.POST_DETAIL)
    expect(alias.params).toMatchObject({ username: 'alice', statusId: '42' })
    expect(alias.fullPath).toBe('/@alice/42')
    expect(alias.meta.requiresAuth).toBe(false)
  })

  it('keeps the rest of the app behind the landing page', async () => {
    for (const path of ['/explore', '/notifications', '/settings', '/groups', '/messages', '/bookmarks', '/history', '/@alice/followers', '/@alice/following']) {
      const landed = await visit(path)
      expect(landed.name, path).toBe(RouteNames.LANDING)
      expect(landed.query.redirect, path).toBe(path)
    }
    const root = await visit('/')
    expect(root.name).toBe(RouteNames.LANDING)
    expect(root.query.redirect).toBeUndefined()
  })

  it('still lets a signed-in visitor open the home feed and these permalinks', async () => {
    tokenService.set('session')
    const home = await visit('/')
    expect(home.name).toBe(RouteNames.HOME)
    const profile = await visit('/@alice/status/7')
    expect(profile.name).toBe(RouteNames.POST_DETAIL)
    expect(profile.fullPath).toBe('/@alice/status/7')
  })
})
