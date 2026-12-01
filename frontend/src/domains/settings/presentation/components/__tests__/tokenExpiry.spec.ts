import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import AccessTokenSettings from '../AccessTokenSettings.vue'
import { connectionsApi } from '../../../infrastructure/connectionsApi'

beforeEach(() => { setActivePinia(createPinia()); window.matchMedia ??= ((query: string) => ({ matches: false, media: query, addEventListener() {}, removeEventListener() {} })) as unknown as typeof window.matchMedia })
afterEach(() => { vi.restoreAllMocks(); document.body.innerHTML = '' })

async function openCreate() {
  vi.spyOn(connectionsApi, 'tokens').mockResolvedValue([])
  const create = vi.spyOn(connectionsApi, 'createToken').mockResolvedValue({ token: 'shown-once', item: { id: 'token-1', name: 'Reader', scopes: ['read:accounts', 'read:statuses'], created_at: '', expires_at: null } })
  const wrapper = mount(AccessTokenSettings, { attachTo: document.body })
  await flushPromises()
  await wrapper.findAll('button').find(button => button.text() === '生成访问令牌')!.trigger('click')
  await flushPromises()
  return { wrapper, create, form: document.querySelector<HTMLFormElement>('#token-form')! }
}

it('lists every expiry choice in the create form and leaves never-expire selected', async () => {
  const { wrapper, form } = await openCreate()
  expect(form.querySelector('select')).toBeNull()
  const choices = [...form.querySelectorAll<HTMLLabelElement>('.token-expiry__choice')]
  expect(choices.map(choice => choice.textContent?.replace(/\s+/g, ' ').trim())).toEqual(['永不过期', '7 天', '30 天', '90 天', '365 天'])
  const checked = form.querySelector<HTMLInputElement>('input[type="radio"]:checked')!
  expect(checked.value).toBe('0')
  expect(getComputedStyle(checked).display).not.toBe('none')
  expect(getComputedStyle(checked).visibility).not.toBe('hidden')
  for (const choice of choices) expect(getComputedStyle(choice).display).not.toBe('none')
  expect(form.textContent).toContain('新令牌默认永不过期')
  wrapper.unmount()
})

it('does not send a 30-day lifetime unless that duration is selected', async () => {
  const untouched = await openCreate()
  const name = untouched.form.querySelector<HTMLInputElement>('input:not([type="checkbox"]):not([type="radio"])')!
  name.value = 'Reader'
  name.dispatchEvent(new Event('input'))
  await flushPromises()
  untouched.form.dispatchEvent(new Event('submit'))
  await flushPromises()
  expect(untouched.create).toHaveBeenCalledWith(expect.objectContaining({ name: 'Reader', scopes: ['read:accounts', 'read:statuses'], expires_in_days: 0 }))
  untouched.wrapper.unmount()

  const picked = await openCreate()
  const thirty = [...picked.form.querySelectorAll<HTMLLabelElement>('.token-expiry__choice')].find(choice => choice.textContent?.includes('30 天'))!
  thirty.querySelector('input')!.click()
  await flushPromises()
  const nameAgain = picked.form.querySelector<HTMLInputElement>('input:not([type="checkbox"]):not([type="radio"])')!
  nameAgain.value = 'Month'
  nameAgain.dispatchEvent(new Event('input'))
  await flushPromises()
  picked.form.dispatchEvent(new Event('submit'))
  await flushPromises()
  expect(picked.create).toHaveBeenLastCalledWith(expect.objectContaining({ name: 'Month', expires_in_days: 30 }))
  picked.wrapper.unmount()
})
